package autowork

import (
	"context"
	"errors"
	"io"
	"syscall"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
)

// BotGuest launches the trusted sandbox companion, not Codex on the host.
// Only its private stdio sideband is connected to the turn driver.
func (s *Service) BotGuest(conversationID string) botdriver.Guest {
	return botGuest{service: s, isolationKey: conversationID}
}

type botGuest struct {
	service      *Service
	isolationKey string
}

func (g botGuest) Run(ctx context.Context, use func(io.ReadWriter) error) error {
	args, err := g.service.wsArgs(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 7*time.Minute)
	defer cancel()
	cmd := g.service.command(ctx, append([]string{"bot-guest", "--isolation-key", g.isolationKey}, args...)...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	// Signal also reaches boot, before the VM is listening for stdin EOF.
	// Wait for destruction, with bounded escalation if the runner is stuck.
	cmd.Cancel = func() error {
		err := cmd.Process.Signal(syscall.SIGTERM)
		_ = in.Close()
		return err
	}
	cmd.WaitDelay = 40 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	wireErr := use(struct {
		io.Reader
		io.Writer
	}{out, in})
	_ = in.Close()
	// Drain without retaining Guest bytes, so cleanup cannot block on stdout.
	_, drainErr := io.Copy(io.Discard, out)
	return errors.Join(wireErr, drainErr, cmd.Wait())
}
