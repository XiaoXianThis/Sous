//go:build cgo && darwin && arm64

package localrun

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type guestQuotaKernel struct {
	s                      *Session
	user, cwd, boot, nonce string
	mode                   AgentCopyMode
}

func (k guestQuotaKernel) args(action, arg string) []string {
	scoped := k.s != nil && k.s.scoped != (scopedGuestBinding{})
	return []string{"-I", "-c", quotaKernelScript, action, k.user, k.cwd, string(k.mode), wsDriver, k.boot, k.nonce, arg, strconv.FormatBool(scoped)}
}

const quotaPython = "/usr/bin/python3"

func (k guestQuotaKernel) run(ctx context.Context, action, arg string) (string, error) {
	var out bytes.Buffer
	code, err := k.s.Stream(ctx, "root", "/", nil, append([]string{quotaPython}, k.args(action, arg)...), nil, &out, 15*time.Second)
	if err != nil || code != 0 {
		return "", fmt.Errorf("quota_unproven: %s (%d): %v %s", action, code, err, clip(out.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (k guestQuotaKernel) freeze(ctx context.Context, pid uint32) (string, error) {
	return k.run(ctx, "freeze", strconv.FormatUint(uint64(pid), 10))
}

func (k guestQuotaKernel) thaw(ctx context.Context, keep string) error {
	_, err := k.run(ctx, "thaw", keep)
	return err
}

// The kernel owns both sets of tasks. A cgroup move occurs only between two
// frozen groups, and cgroup.kill catches even double-forked/reparented tools.
// Keepers are the SDK-started driver and its one direct ACP child, not pgrep
// names or PIDs supplied in Guest messages. Do not thaw on an uncertain result.
const quotaKernelScript = `
import fcntl, os, pwd, re, subprocess, sys, time
from pathlib import Path

act, user, copy, mode, driver, boot, nonce, arg, scoped = sys.argv[1:]
scoped_write_mount = scoped == "true" and mode != "shared_ro"
if act == "verify" and mode != "verify_only":
    raise RuntimeError("not a verification copy")
if Path("/proc/sys/kernel/random/boot_id").read_text().strip() != boot:
    raise RuntimeError("original Guest boot changed")
if not re.fullmatch(r"sousa[0-9a-f]{24}", user):
    raise RuntimeError("bad quota owner")
uid = pwd.getpwnam(user).pw_uid
if uid < 1000:
    raise RuntimeError("not a private UID")
marker = Path("/run/sous-quota") / user
scope = Path("/sys/fs/cgroup/microsandbox-workload") / ("sous-quota-" + user)
work, keep = scope / "work", scope / "keep"
readonly = mode == "shared_ro"
if not re.fullmatch(r"[A-Z2-7]{26}", nonce):
    raise RuntimeError("bad quota scope pin")
lockdir = Path("/run/sous-quota-locks") / user
lockdir.mkdir(mode=0o700, parents=True, exist_ok=True)
lock = (lockdir / "activity").open("a")
fcntl.flock(lock, fcntl.LOCK_EX)
sealed = lockdir / ("sealed-" + nonce)
if act == "seal":
    sealed.touch()
elif act == "clean":
    if not sealed.exists():
        raise RuntimeError("quota scope not sealed")
elif sealed.exists():
    raise RuntimeError("quota scope already sealed")
if marker.exists() and (marker / "nonce").read_text().strip() != nonce:
    raise RuntimeError("quota scope generation changed")
if act in {"spawn", "verify", "freeze", "thaw"} and not marker.is_dir():
    raise RuntimeError("quota scope lost its admission")

def put(g, file, value):
    (g / file).write_text(str(value))

def pids(g):
    return set(int(n) for n in (g / "cgroup.procs").read_text().split())

def event(g, name, value):
    return name + " " + str(value) in (g / "cgroup.events").read_text().splitlines()

def wait(check):
    end = time.monotonic() + 4
    while not check():
        if time.monotonic() >= end:
            raise RuntimeError("kernel did not settle")
        time.sleep(.02)

def sync():
    subprocess.run(["/usr/bin/sync", "-f", copy], check=True)

def mountinfo():
    matches = [r.split()[:6] for r in Path("/proc/self/mountinfo").read_text().splitlines() if r.split()[4] == copy]
    if len(matches) != 1:
        raise RuntimeError("not one private mount")
    return matches[0]

def mode_to(wanted):
    m = mountinfo()
    if m[0] != (marker / "mount").read_text().strip():
        raise RuntimeError("private mount changed")
    flags = {wanted, "nosuid", "nodev"} if scoped_write_mount else {wanted}
    if not flags <= set(m[5].split(",")):
        options = "remount,bind," + wanted + (",nosuid,nodev" if scoped_write_mount else "")
        subprocess.run(["/usr/bin/mount", "-o", options, copy], check=True)
    live = mountinfo()
    if live[0] != m[0] or not flags <= set(live[5].split(",")):
        raise RuntimeError("permission transition not proven")

def stat(pid):
    fields = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
    return fields[0], int(fields[1]), int(fields[19])

def uid_is_private(pid):
    for row in Path(f"/proc/{pid}/status").read_text().splitlines():
        if row.startswith("Uid:"):
            return all(int(n) == uid for n in row.split()[1:])
    return False

def uid_pids():
    out = set()
    for f in Path("/proc").glob("[0-9]*/status"):
        try:
            fields = dict(s.split(":", 1) for s in f.read_text().splitlines() if ":" in s)
            if int(fields["Uid"].split()[0]) == uid and fields["State"].split()[0] != "Z":
                out.add(int(f.parent.name))
        except (FileNotFoundError, ProcessLookupError):
            pass
    return out

def frozen(g):
    return event(g, "frozen", 1)

def keepers(group, parent, child):
    if not frozen(group) or not {parent, child} <= pids(group):
        raise RuntimeError("keeper cgroup not frozen")
    p, c = stat(parent), stat(child)
    if p[0] == "Z" or c[0] == "Z" or c[1] != parent or not os.path.samefile(f"/proc/{parent}/exe", driver):
        raise RuntimeError("session process identity lost")
    return f"{parent}:{p[2]}:{child}:{c[2]}"

if act == "prepare":
    if scope.exists() or marker.exists():
        raise RuntimeError("prior quota state remains")
    if scoped_write_mount:
        if not {"rw", "nosuid", "nodev"} <= set(mountinfo()[5].split(",")):
            raise RuntimeError("unexpected dedicated project mount flags")
    elif not readonly and any(r.split()[4] == copy for r in Path("/proc/self/mountinfo").read_text().splitlines()):
        raise RuntimeError("unexpected project mount")
    marker.mkdir(mode=0o700, parents=True)
    (marker / "nonce").write_text(nonce)
    scope.mkdir()
    work.mkdir()
    keep.mkdir()
    if not (work / "cgroup.kill").exists() or not (keep / "cgroup.freeze").exists():
        raise RuntimeError("quota kernel unavailable")
    if not readonly and not scoped_write_mount:
        subprocess.run(["/usr/bin/mount", "--bind", copy, copy], check=True)
    (marker / "mount").write_text(mountinfo()[0])
    mode_to("ro" if readonly else "rw")
elif act in {"spawn", "verify"}:
    # Keep the SDK PID and join before executing any unprivileged code.
    # The root lock fd is non-inheritable. Terminal seal covers a late
    # setpriv exec, by killing the whole sealed workload, not just its UID.
    if pids(work) or pids(keep) or frozen(work):
        raise RuntimeError("quota workload is already occupied")
    put(work, "cgroup.procs", os.getpid())
    drop = ["setpriv", "--reuid", str(uid), "--regid", str(uid), "--init-groups", "--no-new-privs", "--"]
    if act == "spawn":
        os.execv("/usr/bin/setpriv", drop + [driver, "--session"])
    # The root observer is already inside the sealed group. It releases the
    # gate before forking, so a concurrent seal can kill the whole workload.
    fcntl.flock(lock, fcntl.LOCK_UN)
    child = subprocess.run(["/usr/bin/setpriv"] + drop[1:] + ["/bin/sh", "-c",
        'printf "ready\\n"; exec "$0" -c "$1" >/dev/null 2>&1', "/bin/sh", arg],
        stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    if child.stdout != b"ready\n" or not 0 <= child.returncode <= 255:
        raise RuntimeError("verification process exit was not observed")
    print(child.returncode)
elif act == "freeze":
    parent = int(arg)
    if pids(keep):
        raise RuntimeError("previous keepers remain")
    put(work, "cgroup.freeze", 1)
    wait(lambda: frozen(work))
    gp = pids(work)
    uids = uid_pids()
    if parent not in gp or parent not in uids or not uids <= gp:
        raise RuntimeError("private UID escaped workload scope")
    if not all(uid_is_private(p) for p in gp):
        raise RuntimeError("foreign UID in private workload scope")
    children = [p for p in uids if stat(p)[1] == parent and stat(p)[0] != "Z"]
    if len(children) != 1:
        raise RuntimeError("cannot identify exact ACP child")
    child = children[0]
    anchor = keepers(work, parent, child)
    put(keep, "cgroup.freeze", 1)
    wait(lambda: frozen(keep))
    for p in (parent, child):
        put(keep, "cgroup.procs", p)
    wait(lambda: frozen(keep))
    if keepers(keep, parent, child) != anchor or pids(keep) != {parent, child}:
        raise RuntimeError("keeper identity drifted")
    put(work, "cgroup.kill", 1)
    wait(lambda: event(work, "populated", 0))
    if uid_pids() != {parent, child}:
        raise RuntimeError("private UID still has tools")
    sync()
    mode_to("ro")
    print(anchor)
elif act == "thaw":
    parent, _, child, _ = map(int, arg.split(":"))
    if keepers(keep, parent, child) != arg or pids(keep) != {parent, child} or uid_pids() != {parent, child}:
        raise RuntimeError("original keepers were lost")
    if not frozen(work) or not event(work, "populated", 0):
        raise RuntimeError("tool scope not proven empty")
    mode_to("ro" if readonly else "rw")
    for p in (parent, child):
        put(work, "cgroup.procs", p)
    wait(lambda: frozen(work))
    if keepers(work, parent, child) != arg or pids(work) != {parent, child} or pids(keep):
        raise RuntimeError("keeper identity drifted")
    put(work, "cgroup.freeze", 0)
    wait(lambda: not frozen(work))
elif act == "seal":
    if scope.exists():
        if not marker.exists():
            raise RuntimeError("quota workload lacks a generation pin")
        put(scope, "cgroup.kill", 1)
        wait(lambda: event(scope, "populated", 0))
elif act == "clean":
    if uid_pids():
        raise RuntimeError("quota UID not drained")
    if not marker.exists():
        if scope.exists():
            raise RuntimeError("quota workload lacks a generation pin")
        sys.exit(0)
    path = marker / "mount"
    if scoped_write_mount:
        mode_to("rw") # the dedicated backing mount remains for a fenced resume
    elif not readonly and any(r.split()[4] == copy for r in Path("/proc/self/mountinfo").read_text().splitlines()):
        if mountinfo()[0] != path.read_text().strip():
            raise RuntimeError("cannot prove private mount before unmount")
        subprocess.run(["/usr/bin/umount", "--", copy], check=True)
    for g in (work, keep, scope):
        if g.exists():
            g.rmdir()
    retired = lockdir / ("retired-" + nonce)
    marker.rename(retired)
    (retired / "mount").unlink(missing_ok=True)
    (retired / "nonce").unlink()
    retired.rmdir()
else:
    raise RuntimeError("unknown quota operation")
`

func (s *Session) fenceAgentQuota(ctx context.Context, user string, a AgentCopy, r agentFenceRecord, action string) error {
	cwd := "/var/lib/sous/readonly-agents/" + user + "/project"
	if a.spec.Mode != AgentCopyReadOnly {
		cwd = a.writableGuestPath()
	}
	k := guestQuotaKernel{s: s, user: user, cwd: cwd, mode: a.spec.Mode, boot: r.BootID, nonce: r.QuotaNonce}
	_, err := k.run(ctx, action, "")
	return err
}
