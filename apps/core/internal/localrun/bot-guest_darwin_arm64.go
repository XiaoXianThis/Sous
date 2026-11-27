//go:build darwin && arm64 && cgo

package localrun

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

// BotGuest is separate from the shared workstation: it has no host mount
// and no network access outside its loopback. The OCI base and execution binary come from the local Sous
// runtime configuration, not the model, project or client HTTP request.
type BotGuest struct {
	Workstation Workstation
	BotID       string
}

func (g BotGuest) Run(ctx context.Context, withWire func(io.ReadWriter) error) (err error) {
	w := g.Workstation
	if g.BotID == "" || withWire == nil || !filepath.IsAbs(w.Driver) {
		return errors.New("missing trusted bot Guest configuration")
	}
	if err := w.runtimeEnv(); err != nil {
		return err
	}
	key := sha256.Sum256([]byte(g.BotID))
	home := filepath.Join(w.Home, fmt.Sprintf("bot-%x", key[:16]))
	if err := prepareBotRuntimeDir(home); err != nil {
		return err
	}
	lease, err := lockFile(home, "lease.lock")
	if err != nil {
		return err
	}
	defer lease.Close()
	if err := flockWait(ctx, lease, unix.LOCK_EX); err != nil {
		return err
	}
	if err := recoverGuest(ctx, home); err != nil {
		return errors.Join(ErrCleanupUnconfirmed, err)
	}
	if err := importHelperImage(ctx, w.Home, w.ImageArchive); err != nil {
		return err
	}
	name := namePrefix + strings.ToLower(rand.Text()[:10])
	if err := recordGuest(home, name); err != nil {
		return errors.Join(ErrCleanupUnconfirmed, err)
	}
	defer func() {
		if destroyErr := reclaim(ctx, home, name); destroyErr != nil {
			err = errors.Join(err, ErrCleanupUnconfirmed, destroyErr)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	box, err := msb.CreateSandbox(ctx, name, msb.WithImage(helperImage), msb.WithPullPolicy(msb.PullPolicyNever),
		msb.WithRegistryAnonymous(), msb.WithNetwork(msb.NetworkPolicy.None()), msb.WithCPUs(2), msb.WithMemory(2048),
		msb.WithMaxDuration(6*time.Minute))
	if err != nil {
		return err
	}
	defer box.Close()
	s := &Session{Box: box}
	if exit, _, err := s.Run(ctx, "root", "/", nil, "mkdir -p /opt/sous/driver", nil); err != nil || exit != 0 {
		return errors.New("cannot prepare bot Guest")
	}
	if exit, _, err := s.Run(ctx, "helper", "/", nil,
		"test ! -e "+guestwork.ProjectRoot+" && test ! -e "+guestReadOnlyRoot+" && test ! -e "+guestwork.AccountRoot, nil); err != nil || exit != 0 {
		return errors.New("bot Guest exposes a project or account directory")
	}
	if err := s.installDriver(ctx, w.Driver); err != nil {
		return err
	}
	return runBotGuestWire(ctx, box, withWire)
}

func prepareBotRuntimeDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil || int(st.Uid) != os.Getuid() || st.Mode&0o077 != 0 || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("bot Guest runtime must be an owned private directory")
	}
	return nil
}

func runBotGuestWire(ctx context.Context, box *msb.Sandbox, withWire func(io.ReadWriter) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	h, err := box.ExecStream(ctx, wsDriver, []string{"--bot-driver"}, msb.WithExecCwd("/"), msb.WithExecStdinPipe(), msb.WithExecUser("helper"),
		msb.WithExecEnv(map[string]string{"HOME": "/home/helper", "PATH": "/usr/local/bin:/usr/bin:/bin"}))
	if err != nil {
		return err
	}
	defer h.Close()
	in := h.TakeStdin()
	if in == nil {
		return errors.New("bot Guest has no stdin channel")
	}
	defer in.Close()
	read, write := io.Pipe()
	defer read.Close()
	pump := make(chan struct{})
	go func() {
		defer close(pump)
		for {
			ev, err := h.Recv(ctx)
			if err != nil {
				_ = write.CloseWithError(err)
				return
			}
			if ev == nil || ev.Kind == msb.ExecEventDone || ev.Kind == msb.ExecEventExited || ev.Kind == msb.ExecEventFailed || ev.Kind == msb.ExecEventStdinError {
				_ = write.CloseWithError(io.ErrUnexpectedEOF)
				return
			}
			if ev.Kind == msb.ExecEventStdout {
				if _, err := write.Write(ev.Data); err != nil {
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		_ = read.Close()
		<-pump
	}()
	wire := botWire{Reader: read, write: func(p []byte) (int, error) {
		wctx, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		n, err := in.WriteCtx(wctx, p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		return n, err
	}}
	return withWire(wire)
}

type botWire struct {
	io.Reader
	write func([]byte) (int, error)
}

func (w botWire) Write(p []byte) (int, error) { return w.write(p) }
