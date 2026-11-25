// This Guest driver fakes only ACP, without credentials or a model provider.
package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--test-acp" {
		child()
		return
	}
	if err := driver(); err != nil {
		log.Fatal(err)
	}
}

func child() {
	in := bufio.NewScanner(os.Stdin)
	for turn := 1; in.Scan(); turn++ {
		if err := os.WriteFile("quota-progress", []byte(fmt.Sprint(turn)), 0o600); err != nil {
			log.Fatal(err)
		}
		out, err := exec.Command("/bin/sh", "-c", `sleep 600 </dev/null >/dev/null 2>&1 & printf '%s' "$!"`).Output()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%d %d %s\n", os.Getpid(), turn, out)
	}
}

func driver() error {
	cmd := exec.Command(os.Args[0], "--test-acp")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	read := bufio.NewReader(out)
	ctx := context.Background()
	peer := guestwork.NewSessionPeer(guestwork.GuestSide, os.Stdin, os.Stdout, func() { _ = os.Stdin.Close() })
	defer peer.Close()
	f, err := peer.Receive(ctx)
	if err != nil {
		return err
	}
	if f.Type != guestwork.SessionStart {
		return fmt.Errorf("expected start, got %q", f.Type)
	}
	if err := peer.Reply(f.ID, guestwork.SessionReady, guestwork.ReadySession{SessionID: "fixture-quota-session"}); err != nil {
		return err
	}
	for {
		f, err = peer.Receive(ctx)
		if err != nil {
			return err
		}
		switch f.Type {
		case guestwork.Prompt:
			if _, err := fmt.Fprintln(in, "run"); err != nil {
				return err
			}
			out, err := read.ReadString('\n')
			if err != nil {
				return err
			}
			if err := peer.Reply(f.ID, guestwork.TurnEnd, guestwork.TurnOutput{Outcome: guestwork.TurnNormalEnd,
				Evidence: "acp_response", StopReason: "end_turn", Summary: strings.TrimSpace(out)}); err != nil {
				return err
			}
		case guestwork.Control:
			return peer.Reply(f.ID, guestwork.ControlResult, guestwork.ControlOutput{Drained: true})
		default:
			return fmt.Errorf("unexpected probe frame %s", f.Type)
		}
	}
}
