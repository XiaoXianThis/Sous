package guestlife

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func stopRunner(p *os.Process) error { return p.Signal(unix.SIGTERM) }

type machineInventory struct {
	home  string
	paths map[string]bool
}

func reclaim(ctx context.Context, home string, paths []string) (int, error) {
	if home == "" {
		return 0, nil
	}
	var st unix.Stat_t
	if err := unix.Lstat(home, &st); errors.Is(err, unix.ENOENT) {
		return 0, nil
	} else if err != nil {
		return 0, errors.New("cannot inspect local Guest runtime")
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil || resolved != home || st.Uid != uint32(os.Getuid()) || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0o077 != 0 {
		return 0, errors.New("unsafe local Guest runtime directory")
	}
	m := filepath.Join(home, ".sous-runtime-v1")
	info, err := os.Lstat(m)
	if errors.Is(err, os.ErrNotExist) { // A fresh, never-initialized runtime has no machines.
		entries, e := os.ReadDir(home)
		if e == nil && len(entries) == 0 {
			return 0, nil
		}
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len("sous-workstation:1\n")) {
		return 0, errors.New("unrecognized local Guest runtime directory")
	}
	marker, err := os.ReadFile(m)
	if err != nil || string(marker) != "sous-workstation:1\n" {
		return 0, errors.New("unrecognized local Guest runtime directory")
	}
	inv := machineInventory{home: home, paths: map[string]bool{}}
	for _, p := range paths {
		if filepath.IsAbs(p) {
			inv.paths[filepath.Clean(p)] = true
			if real, e := filepath.EvalSymlinks(p); e == nil {
				inv.paths[real] = true
			}
		}
	}
	return sweep(ctx, inv, 8*time.Second, 100*time.Millisecond)
}

func processID(p unix.KinfoProc) identity {
	// A zombie has exited even if launchd has not reaped it yet.
	if p.Proc.P_pid <= 1 || p.Proc.P_stat == 5 || p.Proc.P_starttime.Sec == 0 || p.Eproc.Ucred.Uid != uint32(os.Getuid()) || p.Eproc.Pcred.P_ruid != uint32(os.Getuid()) {
		return identity{}
	}
	return identity{int(p.Proc.P_pid), p.Proc.P_starttime.Sec, int64(p.Proc.P_starttime.Usec)}
}

func currentID(pid int) (identity, error) {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return identity{}, errors.New("cannot verify local Guest PID")
	}
	if len(ps) != 1 {
		return identity{}, nil
	}
	return processID(ps[0]), nil
}

func (i machineInventory) scan(ctx context.Context) ([]identity, error) {
	ps, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil, errors.New("cannot enumerate local Guest processes")
	}
	var candidates []string
	ids := map[int]identity{}
	for _, p := range ps {
		if unix.ByteSliceToString(p.Proc.P_comm[:]) != "msb" {
			continue
		} // discovery only
		if id := processID(p); id.pid > 0 {
			ids[id.pid] = id
			candidates = append(candidates, strconv.Itoa(id.pid))
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-w", "-p", strings.Join(candidates, ","), "-F0pfn")
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C"}
	cmd.WaitDelay = 100 * time.Millisecond
	data, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(exit.Stderr) != 0 || ctx.Err() != nil {
			return nil, errors.New("cannot inspect local Guest open files")
		}
	}
	var live []identity
	for pid, path := range i.owned(data) {
		before := ids[pid]
		if before.pid == 0 {
			continue
		}
		// ps queries argv only (never the process environment). Require the
		// machine subcommand, not an msb client touching this runtime.
		args := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "args=")
		args.WaitDelay = 100 * time.Millisecond
		raw, err := args.Output()
		after, e := currentID(pid)
		if e != nil {
			return nil, e
		}
		if before != after {
			continue
		}
		if err != nil {
			return nil, errors.New("cannot verify local Guest command")
		}
		argv := strings.TrimSpace(string(raw))
		if isMachine(argv, path) {
			live = append(live, before)
		}
	}
	return live, nil
}

func isMachine(args, path string) bool {
	for _, exe := range []string{path, filepath.Base(path)} {
		if rest, ok := strings.CutPrefix(args, exe+" machine"); ok && (rest == "" || strings.HasPrefix(rest, " ")) {
			return true
		}
	}
	return false
}

// A text mapping must match a configured executable and a numeric FD must
// refer inside this exact runtime. cwd, argv text, and the name alone are
// deliberately insufficient. NUL framing handles spaces and newlines.
func (i machineInventory) owned(data []byte) map[int]string {
	found := map[int]string{}
	var pid int
	var fd, exe string
	var scoped bool
	flush := func() {
		if pid > 1 && exe != "" && scoped {
			found[pid] = exe
		}
	}
	for _, field := range bytes.Split(data, []byte{0}) {
		field = bytes.TrimPrefix(field, []byte{'\n'})
		if len(field) < 2 {
			continue
		}
		value := string(field[1:])
		switch field[0] {
		case 'p':
			flush()
			pid, _ = strconv.Atoi(value)
			fd, exe, scoped = "", "", false
		case 'f':
			fd = value
		case 'n':
			if fd == "txt" && i.paths[value] {
				exe = value
			}
			if _, err := strconv.ParseUint(fd, 10, 32); err == nil && (strings.HasPrefix(value, i.home+"/sandboxes/") || strings.HasPrefix(value, i.home+"/run/") || strings.HasPrefix(value, i.home+"/db/")) && filepath.Clean(value) == value {
				scoped = true
			}
		}
	}
	flush()
	return found
}

func (machineInventory) alive(want identity) (bool, error) {
	got, err := currentID(want.pid)
	return got == want, err
}

func (machineInventory) signal(want identity, force bool) error {
	got, err := currentID(want.pid)
	if err != nil || got != want {
		return err
	}
	sig := unix.SIGTERM
	if force {
		sig = unix.SIGKILL
	}
	if err := unix.Kill(want.pid, sig); err != nil && !errors.Is(err, unix.ESRCH) {
		return errors.New("cannot stop verified local Guest process")
	}
	return nil
}
