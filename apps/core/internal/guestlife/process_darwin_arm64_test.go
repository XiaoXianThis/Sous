package guestlife

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == "machine" {
		stop := make(chan os.Signal, 1)
		if len(os.Args) == 4 && os.Args[3] == "stubborn" {
			signal.Ignore(unix.SIGTERM)
		} else {
			signal.Notify(stop, unix.SIGTERM)
		}
		f, err := os.Open(os.Args[2])
		if err != nil {
			os.Exit(2)
		}
		_, _ = os.Stdout.Write([]byte{1})
		// Keep a timer alive when ignoring SIGTERM; otherwise the fake's
		// only channel receive can trip the Go runtime deadlock detector.
		for {
			select {
			case <-stop:
				_ = f.Close()
				os.Exit(0)
			case <-time.After(time.Second):
				runtime.KeepAlive(f)
			}
		}
	}
	os.Exit(m.Run())
}

func TestReclaimOnlyExactRuntime(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "msb")
	// Copy the test executable. lsof reports its actual text mapping, not argv[0].
	src, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(exe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	launch := func(home string, extra ...string) (int, <-chan error) {
		t.Helper()
		if err := os.Mkdir(home, 0700); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(home, "sandboxes", "machine.lock")
		if err := os.Mkdir(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{p: "", filepath.Join(home, ".sous-runtime-v1"): "sous-workstation:1\n"} {
			if err := os.WriteFile(name, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		c := exec.CommandContext(t.Context(), exe, append([]string{"machine", p}, extra...)...)
		out, err := c.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Process.Kill() })
		if _, err := io.ReadFull(out, make([]byte, 1)); err != nil {
			_ = c.Wait()
			t.Fatal(err)
		}
		waited := make(chan error, 1)
		go func() { waited <- c.Wait(); close(waited) }()
		return c.Process.Pid, waited
	}
	here, foreign := filepath.Join(dir, "home"), filepath.Join(dir, "home-other")
	pid, stopped := launch(here)
	foreignPID, other := launch(foreign)
	id, err := currentID(pid)
	if err != nil || id.pid != pid {
		t.Fatalf("identity: %v %v", id, err)
	}
	inv := machineInventory{home: here, paths: map[string]bool{exe: true}}
	stale := id
	stale.micros++
	if err := inv.signal(stale, true); err != nil {
		t.Fatal(err)
	}
	if alive, err := inv.alive(id); err != nil || !alive {
		t.Fatal("reused PID was targeted")
	}
	count, err := Reclaim(here, []string{exe})
	if err != nil || count != 1 {
		t.Fatalf("reclaim: %d %v", count, err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("owned machine not reaped")
	}
	select {
	case <-other:
		t.Fatal("foreign machine was stopped")
	default:
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	foreignID, err := currentID(foreignPID)
	if err != nil || foreignID.pid != foreignPID {
		t.Fatal("foreign machine identity missing")
	}
	live, err := inv.scan(ctx)
	if err != nil || len(live) != 0 {
		t.Fatalf("unexpected final inventory: %v %v", live, err)
	}
	// Exercise the real kernel escalation against a fake machine, rather
	// than waiting eight seconds or launching a VM in this offline test.
	forcedPID, forced := launch(filepath.Join(dir, "stubborn"), "stubborn")
	inv.home = filepath.Join(dir, "stubborn")
	count, err = sweep(ctx, inv, 100*time.Millisecond, 25*time.Millisecond)
	if err != nil || count != 1 {
		raw, _ := exec.Command("/usr/sbin/lsof", "-nP", "-w", "-p", fmt.Sprint(forcedPID), "-F0pfn").Output()
		args, _ := exec.Command("/bin/ps", "-ww", "-p", fmt.Sprint(forcedPID), "-o", "args=").Output()
		t.Fatalf("forced sweep: %d %v, identity=%v owned=%v args=%q", count, err, forcedPID, inv.owned(raw), args)
	}
	select {
	case err := <-forced:
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != unix.SIGKILL {
			t.Fatalf("expected SIGKILL: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("stubborn machine did not exit")
	}
}
