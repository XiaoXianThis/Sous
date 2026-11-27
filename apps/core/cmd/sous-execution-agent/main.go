// sous-execution-agent is a Linux ARM64 guest program, not a host executable.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

func main() {
	if runtime.GOOS != "linux" || runtime.GOARCH != "arm64" {
		os.Exit(2)
	}
	var err error
	switch {
	case len(os.Args) == 1:
		err = loop(guestwork.Scanner(os.Stdin), os.Stdout)
	case len(os.Args) == 2 && os.Args[1] == "--session":
		peer := guestwork.NewSessionPeer(guestwork.GuestSide, os.Stdin, os.Stdout, func() {
			_ = os.Stdin.Close()
			_ = os.Stdout.Close()
		})
		err = serveSession(context.Background(), peer)
	case len(os.Args) == 2 && os.Args[1] == "--guest-mcp":
		err = runGuestMCP(context.Background())
	case len(os.Args) == 2 && os.Args[1] == "--bot-driver":
		err = serveBotDriver(os.Stdin, os.Stdout)
	case len(os.Args) == 2 && os.Args[1] == "--bot-mcp":
		err = runBotMCP(context.Background(), os.Stdin, os.Stdout)
	default:
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "isolated agent: no valid completion")
		os.Exit(1)
	}
}

func next(s *bufio.Scanner) (r guestwork.Reply, err error) {
	if !s.Scan() {
		return r, io.ErrUnexpectedEOF
	}
	err = guestwork.Decode(s.Bytes(), &r)
	return
}

func loop(in *bufio.Scanner, out io.Writer) error {
	initial, err := next(in)
	if err != nil || initial.Goal == "" || initial.Message != nil {
		return errors.New("missing guest goal")
	}
	if initial.Helper != guestwork.HelperLite {
		return runAgent(in, out, initial)
	}
	cwd := guestwork.Workspace
	if initial.Agent != nil {
		c := filepath.Clean(initial.Agent.Cwd)
		if c != initial.Agent.Cwd || !strings.HasPrefix(c, guestwork.ProjectRoot+"/") {
			return errors.New("invalid project directory")
		}
		cwd = c
	}
	history := []provider.Message{}
	for turn := 1; turn <= guestwork.MaxTurns; turn++ {
		if err := guestwork.Encode(out, guestwork.Request{Kind: "model", Messages: history}); err != nil {
			return err
		}
		reply, err := next(in)
		if err != nil || reply.Message == nil || reply.Goal != "" || reply.Message.Role != provider.RoleAssistant {
			return errors.New("invalid model reply")
		}
		m := *reply.Message
		calls := m.ToolCalls()
		if len(calls) == 0 {
			text := strings.TrimSpace(m.PlainText())
			if text == "" {
				return errors.New("missing result")
			}
			if len(text) > 4096 {
				text = string([]rune(text)[:min(len([]rune(text)), 1000)])
			}
			return guestwork.Encode(out, guestwork.Request{Kind: "done", Summary: text})
		}
		if len(calls) > 4 {
			return errors.New("too many tools")
		}
		results := provider.Message{Role: provider.RoleTool}
		for _, c := range calls {
			var a struct {
				Command string `json:"command"`
			}
			res := provider.ToolResult{CallID: c.ID}
			if c.Name != "run" || guestwork.Decode(c.Args, &a) != nil || !guestwork.Command(a.Command) {
				res.Content = "Invalid isolated command"
				res.IsError = true
			} else {
				res.Content, res.IsError = run(cwd, a.Command)
			}
			results.Parts = append(results.Parts, provider.Part{ToolResult: &res})
		}
		history = append(history, m, results)
	}
	return errors.New("tool budget exhausted")
}

type limited struct{ bytes.Buffer }

func (b *limited) Write(p []byte) (int, error) {
	n := len(p)
	_, _ = b.Buffer.Write(p[:min(n, 7800-b.Len())])
	return n, nil
}

func run(cwd, command string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = cwd
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + os.Getenv("HOME"), "LANG=C.UTF-8"}
	cmd.WaitDelay = time.Second
	var out limited
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err != nil {
		return fmt.Sprintf("%v\n%s", err, strings.ToValidUTF8(out.String(), "?")), true
	}
	return "exit 0\n" + strings.ToValidUTF8(out.String(), "?"), false
}
