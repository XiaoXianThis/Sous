//go:build cgo

package localrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"
)

const guestReadOnlyRoot = "/sous/readonly"

func lockWorkspacePhysical(ctx context.Context, home, key string, how int) (*os.File, error) {
	if len(key) != 64 || !gitOIDPattern.MatchString(key) {
		return nil, errors.New("invalid physical project key")
	}
	f, err := lockFile(home, ".ws-physical-"+key+".lock")
	if err != nil {
		return nil, err
	}
	if err = flockWait(ctx, f, how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// LockWorkstationDelivery serializes host delivery for a physical project.
// Git writers use private copies, so their execution does not take this
// merge lock. Plain delivery shares the execution lock and process fence.
func LockWorkstationDelivery(ctx context.Context, runtimeHome, physicalKey string, plain bool) (func(), error) {
	var f *os.File
	var err error
	if plain {
		f, err = lockWorkspacePhysical(ctx, runtimeHome, physicalKey, unix.LOCK_EX)
		if err == nil {
			if _, active := os.Lstat(activeWriterMarker(runtimeHome, physicalKey)); !errors.Is(active, os.ErrNotExist) {
				f.Close()
				return nil, errors.New("plain directory writer has not drained")
			}
		}
	} else {
		if len(physicalKey) != 64 || !gitOIDPattern.MatchString(physicalKey) {
			return nil, errors.New("invalid physical project key")
		}
		f, err = lockFile(runtimeHome, ".ws-delivery-"+physicalKey+".lock")
		if err == nil {
			if err = flockWait(ctx, f, unix.LOCK_EX); err != nil {
				f.Close()
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func agentGuestUser(project, agent string) string {
	h := sha256.Sum256([]byte(project + "/" + agent))
	return "sousa" + hex.EncodeToString(h[:12])
}

// AgentWorkspace owns one isolated UID and copy. Draining is a distinct
// operation from dropping its host handles; if the host dies, the marker
// remains and a fresh runner cannot silently reuse the copy or plain writer.
// Use from one session owner, not concurrent calls to Drain and Drive.
type AgentWorkspace struct {
	Copy                   AgentCopy
	s                      *Session
	home, user, cwd, mount string
	copyLock, physical     *os.File
	marker                 string
	closed, drained        bool
	started                bool
	quota                  *agentQuotaState
}

func activeWriterMarker(home, key string) string { return filepath.Join(home, ".ws-writer-"+key) }

func newProcessMarker(file, user string) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("project writer is active or not yet fenced: %w", err)
	}
	_, err = io.WriteString(f, user+"\n")
	return errors.Join(err, f.Sync(), f.Close())
}

// OpenAgentWorkspace uses only durable parent-created specs. expected is nil
// at first launch, or the original verified receipt when resuming. The
// previous process must already be fenced for resume.
func (w Workstation) OpenAgentWorkspace(ctx context.Context, spec AgentCopySpec, expected *AgentCopyBaseline) (*AgentWorkspace, error) {
	if spec.Mode == agentCopyVerify {
		return nil, ErrAgentVerifyUnproven
	}
	return w.openAgentWorkspace(ctx, spec, expected, "")
}

func (w Workstation) openAgentWorkspace(ctx context.Context, spec AgentCopySpec, expected *AgentCopyBaseline, verifyTree string) (_ *AgentWorkspace, err error) {
	if spec.TargetRef == AgentCopyDetachedTarget || expected != nil && expected.TargetRef == AgentCopyDetachedTarget {
		return nil, ErrAgentDetachedHead
	}
	a, err := agentCopyLayout(spec)
	if err != nil {
		return nil, err
	}
	if w.Projects != filepath.Join(spec.Home, "projects") || verifyTree == "" && w.Driver == "" {
		return nil, errors.New("private runner requires the pinned workstation driver and copy mount")
	}
	key, git, err := ProjectPhysicalKey(ctx, spec.Source, spec.SourceIdentity)
	if err != nil {
		if spec.PhysicalKey != "" || expected != nil {
			err = fmt.Errorf("%w: cannot verify the pinned project: %v", ErrAgentCopyPinDrift, err)
		}
		return nil, err
	}
	if spec.PhysicalKey != "" && spec.PhysicalKey != key {
		return nil, fmt.Errorf("%w: physical project changed before workspace admission", ErrAgentCopyPinDrift)
	}
	spec.PhysicalKey = key // PrepareAgentCopy rechecks the pin under the locks below.
	if verifyTree != "" {
		if expected != nil || !git || spec.Mode != agentCopyVerify || spec.TargetRef != "" || spec.BaseOID != "" {
			return nil, ErrAgentVerifyUnproven
		}
	} else if expected == nil {
		pin, err := ResolveAgentCopyPin(ctx, spec)
		if err != nil {
			return nil, err
		}
		spec.BaseOID = pin.BaseOID
	} else if expected.PhysicalKey != key || expected.TargetRef != spec.TargetRef || expected.BaseOID != spec.BaseOID {
		return nil, fmt.Errorf("%w: resumed copy does not match original grant", ErrAgentCopyPinDrift)
	}
	if git && (expected != nil || verifyTree != "") {
		if _, err := checkedOutCopyRef(ctx, spec.Source); err != nil {
			return nil, err
		}
	}
	if err := w.runtimeEnv(); err != nil {
		return nil, err
	}
	x := &AgentWorkspace{Copy: a, user: agentGuestUser(spec.Project, spec.Agent)}
	defer func() {
		if err != nil {
			x.Release()
		}
	}()
	how := unix.LOCK_SH
	if !git && spec.Mode == AgentCopyPlainWrite {
		how = unix.LOCK_EX
	}
	x.physical, err = lockWorkspacePhysical(ctx, w.Home, key, how)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(activeWriterMarker(w.Home, key)); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("legacy or plain project writer has not drained")
	}
	x.copyLock, err = lockFile(w.Home, ".ws-agent-"+x.user+".lock")
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(x.copyLock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, errors.New("copy already has a running session")
	}
	x.marker = filepath.Join(w.Home, ".ws-session-"+x.user)
	if verifyTree != "" {
		x.marker = filepath.Join(w.Home, AgentVerifyFencePrefix+x.user)
	}
	prior, priorErr := readAgentFence(x.marker)
	if expected == nil && !errors.Is(priorErr, os.ErrNotExist) || expected != nil && (priorErr != nil || prior.Phase != "drained") {
		return nil, agentFenceUnproven("previous copy process must be fenced", priorErr)
	}
	if verifyTree != "" {
		a, err = prepareAgentVerifyCopy(ctx, spec, verifyTree)
	} else if expected != nil {
		a, err = OpenAgentCopy(spec, *expected)
	} else {
		base, lockErr := lockFile(w.Home, ".ws-base-"+key+".lock")
		if lockErr != nil {
			return nil, lockErr
		}
		if err = flockWait(ctx, base, unix.LOCK_EX); err == nil {
			a, err = PrepareAgentCopy(ctx, spec)
		}
		_ = base.Close()
	}
	if err != nil {
		return nil, errors.Join(guestwork.ExecutionFailure(guestwork.FailureCopy), err)
	}
	x.Copy = a
	if expected != nil && !prior.matches(a) {
		return nil, agentFenceUnproven("previous drain receipt does not match this copy", nil)
	}
	if err = syncAgentFenceDir(a.receipt); err != nil {
		return nil, agentFenceUnproven("cannot persist the copy identity", err)
	}
	if expected != nil && prior.Guest != (scopedGuestBinding{}) {
		x.s, err = w.connectScopedGuest(ctx, prior.Guest)
	} else if expected != nil {
		x.s, err = w.Open(ctx)
	} else {
		var pins []toolchainPin
		pins, err = declaredToolchains(a, verifyTree != "")
		if err == nil {
			if len(pins) == 0 {
				x.s, err = w.Open(ctx)
			} else {
				x.s, err = w.openScopedGuest(ctx, a, pins)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	boot, err := x.s.privateAgentBootID(ctx)
	if err != nil {
		return nil, err
	}
	if expected != nil && prior.Guest != (scopedGuestBinding{}) && boot != prior.BootID {
		return nil, agentFenceUnproven("dedicated Guest rebooted before the copy could be resumed", nil)
	}
	if git {
		if _, err := checkedOutCopyRef(ctx, spec.Source); err != nil {
			return nil, err
		}
	}
	fence := a.fenceRecord(boot, "mounting")
	fence.Guest = x.s.scoped
	if err = writeAgentFence(x.marker, fence); err != nil {
		return nil, agentFenceUnproven("cannot persist private mount intent", err)
	}
	if spec.Mode == AgentCopyPlainWrite {
		if err = newProcessMarker(activeWriterMarker(w.Home, key), x.user); err != nil {
			return nil, agentFenceUnproven("cannot reserve the plain writer", err)
		}
		if err = syncAgentFenceDir(x.marker); err != nil {
			return nil, agentFenceUnproven("cannot persist the plain writer fence", err)
		}
	}
	// Establish permissions as root before any process runs as this UID.
	// A partial setup must not be reported as an admitted or drained copy.
	if err = x.setup(ctx, expected == nil); err != nil {
		return nil, agentFenceUnproven("private mount did not finish", err)
	}
	fence.Phase = "active"
	if err = writeAgentFence(x.marker, fence); err != nil {
		return nil, agentFenceUnproven("cannot persist private mount admission", err)
	}
	return x, nil
}

func (x *AgentWorkspace) setup(ctx context.Context, fresh bool) error {
	a := x.Copy
	var out bytes.Buffer
	// No old project or shared credential group membership. The username is
	// namespaced (legacy users begin with p), deterministic and derived from
	// immutable copy identifiers, never an agent-supplied uid/path.
	const account = `set -eu
u=$1
id "$u" >/dev/null 2>&1 || useradd -m -U -s /bin/bash -K UMASK=077 "$u"
[ "$(id -u "$u")" -ge 1000 ]
[ "$(id -Gn "$u")" = "$u" ]
[ "$(getent passwd "$u" | cut -d: -f6)" = "/home/$u" ]
[ -d "/home/$u" ] && [ ! -L "/home/$u" ]
chmod 700 "/home/$u"
# Refuse admission if proc exposes the other session credentials.
mount -o remount,hidepid=2 /proc 2>/dev/null || true
awk '$2=="/proc" && $4 ~ /(^|,)hidepid=(2|invisible)(,|$)/ {ok=1} END {exit !ok}' /proc/mounts`
	x.home = "/home/" + x.user
	code, err := x.s.Stream(ctx, "root", "/", nil, []string{"/bin/sh", "-c", account, "sh", x.user}, nil, &out, 30*time.Second)
	if err != nil || code != 0 {
		return fmt.Errorf("cannot confirm private Guest UID isolation: %v %s", err, clip(out.String()))
	}
	if err = x.s.stopProjectProcesses(ctx, x.user); err != nil {
		return err
	}
	out.Reset()
	if a.spec.Mode == AgentCopyReadOnly {
		x.mount = "/var/lib/sous/readonly-agents/" + x.user + "/project"
		x.cwd = x.mount
		source := scopedReadOnlySource(a)
		backing := guestReadOnlyRoot
		if x.s.scoped != (scopedGuestBinding{}) {
			backing = source
		}
		const mount = `set -eu
u=$1; src=$2; dst=$3
awk -v backing="$4" '$2==backing && $4 ~ /(^|,)ro(,|$)/ {ok=1} END {exit !ok}' /proc/mounts
[ -d "$src" ] && [ ! -L "$src" ]
mkdir -p "$dst"
chown "root:$u" "${dst%/*}"
chmod 750 "${dst%/*}"
[ -d "$dst" ] && [ ! -L "$dst" ]
if mountpoint -q "$dst"; then umount "$dst"; fi
mount --bind "$src" "$dst"
mount -o remount,bind,ro,nosuid,nodev "$dst"
findmnt -n -o OPTIONS --mountpoint "$dst" | grep -Eq '(^|,)ro(,|$)'`
		code, err = x.s.Stream(ctx, "root", "/", nil, []string{"/bin/sh", "-c", mount, "sh", x.user, source, x.mount, backing}, nil, &out, 30*time.Second)
	} else {
		x.cwd = a.writableGuestPath()
		const own = `set -eu
u=$1; d=$2; f=$3
[ -d "$d" ] && [ ! -L "$d" ]
chmod 711 "${d%/*}" "${d%/*/*}"
if [ "$f" = new ]; then
  find -P "$d" -xdev -exec chown -h "$u:$u" {} +
fi
[ "$(stat -c '%U' "$d")" = "$u" ]
chmod 700 "$d"`
		kind := "resume"
		if fresh {
			kind = "new"
		}
		code, err = x.s.Stream(ctx, "root", "/", nil, []string{"/bin/sh", "-c", own, "sh", x.user, x.cwd, kind}, nil, &out, 30*time.Second)
	}
	if err != nil || code != 0 {
		return fmt.Errorf("cannot confirm private Guest copy mount: %v %s", err, clip(out.String()))
	}
	return nil
}

// Drain confirms the whole UID can no longer write and commits a persistent
// receipt. A failure leaves the copy fenced even if the file lock goes away.
func (x *AgentWorkspace) Drain(ctx context.Context) error {
	if x.closed {
		return errors.New("copy handle is closed")
	}
	if x.drained {
		return nil
	}
	r, err := readAgentFence(x.marker)
	if err != nil {
		return agentFenceUnproven("cannot read the live process fence", err)
	}
	if err = completeAgentFence(ctx, x.s, x.marker, x.user, x.Copy, r); err != nil {
		return err
	}
	x.drained = true
	return nil
}

// Release never claims the UID drained. A failed or unattempted Drain is
// recoverable only after the runtime can prove that the original writer died.
func (x *AgentWorkspace) Release() {
	if x.closed {
		return
	}
	x.closed = true
	if x.copyLock != nil {
		_ = x.copyLock.Close()
	}
	if x.physical != nil {
		_ = x.physical.Close()
	}
	if x.s != nil {
		x.s.Close()
	}
}

type agentSessionOutput interface {
	io.WriteCloser
	SetWriteDeadline(time.Time) error
}

const agentFrameWriteTimeout = 10 * time.Second

// Drive transparently proxies the versioned Guest protocol over its private
// exec pipes after binding start. It owns both parent pipe ends and closes
// them on return or cancellation; neither a frame nor EOF is drain evidence.
func (x *AgentWorkspace) Drive(ctx context.Context, input io.ReadCloser, output agentSessionOutput) error {
	return x.DriveWithDiagnostics(ctx, input, output, io.Discard)
}

func (x *AgentWorkspace) DriveWithDiagnostics(ctx context.Context, input io.ReadCloser, output agentSessionOutput, diagnostics io.Writer) error {
	var tail guestwork.AgentDiagnosticTail
	defer func() { _, _ = io.WriteString(diagnostics, tail.String()) }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer input.Close()
	defer output.Close()
	stopClosing := context.AfterFunc(ctx, func() {
		_ = input.Close()
		_ = output.Close()
	})
	defer stopClosing()
	if x.closed || x.drained || x.started {
		return errors.New("copy process has no unused live lease")
	}
	scan := guestwork.SessionScanner(input)
	if !scan.Scan() {
		return errors.Join(errors.New("missing private Guest session start"), ctx.Err(), scan.Err())
	}
	line := scan.Bytes()
	if v, ok := guestwork.SessionFrameVersion(line); ok && v != guestwork.SessionVersion {
		err := output.SetWriteDeadline(time.Now().Add(time.Second))
		if err == nil {
			err = guestwork.WriteSessionVersionError(output)
		}
		return errors.Join(guestwork.ErrUnsupportedSessionVersion, err)
	}
	var frame guestwork.SessionFrame
	var start guestwork.StartSession
	if guestwork.StrictObject(line, &frame) != nil || frame.Version != guestwork.SessionVersion || frame.Type != guestwork.SessionStart || frame.ID <= 0 || frame.Decode(&start) != nil || start.Run.Source != guestwork.SourceSous || len(start.Run.Env) > 0 {
		return errors.New("invalid or unsupported private Guest session start")
	}
	start.Run.Cwd, start.Run.Home = x.cwd, x.home
	frame.Payload, _ = json.Marshal(start)
	line, _ = json.Marshal(frame)
	if len(line)+1 >= guestwork.MaxSessionFrame {
		return errors.New("bound private Guest session start exceeds frame limit")
	}
	if err := x.s.checkAgentInstall(ctx, start.Helper); err != nil {
		return err
	}
	// This exec is the incarnation, not a single prompt. The driver times
	// active turns; the parent owns expiry and may intentionally hold idle.
	x.started = true
	command, user, args := wsDriver, x.user, []string{"--session"}
	if x.quota != nil {
		defer x.quota.close()
		command, user, args = quotaPython, "root", x.quota.execArgs
	}
	env := map[string]string{"HOME": x.home, "PATH": "/usr/local/bin:/usr/bin:/bin"}
	if paths := x.s.scoped.binPath(); paths != "" {
		env["SOUS_TOOLCHAIN_PATH"] = paths
	}
	h, err := x.s.Box.ExecStream(ctx, command, args, msb.WithExecCwd(x.cwd), msb.WithExecStdinPipe(), msb.WithExecUser(user), msb.WithExecEnv(env))
	if err != nil {
		return err
	}
	defer h.Close()
	sink := h.TakeStdin()
	if sink == nil {
		return errors.New("private Guest command channel unavailable")
	}
	inputError, inputDone := make(chan error, 1), make(chan struct{})
	defer func() {
		cancel()
		_ = input.Close()
		<-inputDone
	}()
	go func(first []byte) {
		defer close(inputDone)
		defer sink.Close()
		forward := func(line []byte) bool {
			if ctx.Err() != nil {
				return false
			}
			write := func() error {
				wire := append(line, '\n')
				writeCtx, done := context.WithTimeout(ctx, agentFrameWriteTimeout)
				defer done()
				n, err := sink.WriteCtx(writeCtx, wire)
				if err == nil && n != len(wire) {
					err = io.ErrShortWrite
				}
				return err
			}
			var err error
			if x.quota == nil {
				err = write()
			} else {
				err = x.quota.ingest(line, write)
			}
			if err != nil {
				inputError <- err
				cancel()
			}
			return err == nil
		}
		if !forward(first) {
			return
		}
		for scan.Scan() {
			if !forward(scan.Bytes()) {
				return
			}
		}
		if err := scan.Err(); err != nil {
			inputError <- err
			cancel()
		}
	}(line)
	exit := -1
	var pending []byte
	for {
		ev, err := h.Recv(ctx)
		if err != nil {
			select {
			case inputErr := <-inputError:
				return inputErr
			default:
				return err
			}
		}
		if ev == nil || ev.Kind == msb.ExecEventDone {
			break
		}
		switch ev.Kind {
		case msb.ExecEventStarted:
			if x.quota != nil {
				x.quota.mu.Lock()
				x.quota.pid = ev.PID
				x.quota.mu.Unlock()
			}
		case msb.ExecEventExited:
			if x.quota != nil {
				x.quota.close()
			}
			exit = ev.ExitCode
		case msb.ExecEventFailed, msb.ExecEventStdinError:
			return errors.New("private Guest exec failed")
		case msb.ExecEventStderr:
			_, _ = tail.Write(ev.Data)
		case msb.ExecEventStdout:
			for len(ev.Data) > 0 {
				i := bytes.IndexByte(ev.Data, '\n')
				n := len(ev.Data)
				if i >= 0 {
					n = i + 1
				}
				if len(pending)+n >= guestwork.MaxSessionFrame {
					return errors.New("private Guest frame limit exceeded")
				}
				pending = append(pending, ev.Data[:n]...)
				ev.Data = ev.Data[n:]
				if i >= 0 {
					write := func() error {
						if err := output.SetWriteDeadline(time.Now().Add(agentFrameWriteTimeout)); err != nil {
							return err
						}
						return quotaWrite(output, pending)
					}
					var err error
					if x.quota == nil {
						err = write()
					} else {
						err = x.quota.emit(pending[:len(pending)-1], write)
					}
					if err != nil {
						return err
					}
					pending = pending[:0]
				}
			}
		}
	}
	select {
	case err := <-inputError:
		return err
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if exit != 0 || len(pending) != 0 {
		return errors.New("private Guest session ended without a clean protocol exit")
	}
	return nil
}

// FenceAgentWorkspace uses the retained copy identity, not a live source
// grant. Only the caller's durable runtime epoch can authorize what comes
// after this observation; a receipt is never an execution permit.
func (w Workstation) FenceAgentWorkspace(ctx context.Context, spec AgentCopySpec, expected AgentCopyBaseline) error {
	if w.Projects != filepath.Join(spec.Home, "projects") || !filepath.IsAbs(w.Home) {
		return agentFenceUnproven("copy mount does not match workstation", nil)
	}
	if _, err := agentCopyLayout(spec); err != nil {
		return agentFenceUnproven("invalid retained copy key", err)
	}
	how := unix.LOCK_SH
	if spec.Mode == AgentCopyPlainWrite {
		how = unix.LOCK_EX
	}
	physical, err := lockWorkspacePhysical(ctx, w.Home, expected.PhysicalKey, how)
	if err != nil {
		return agentFenceUnproven("cannot lock the pinned physical project", err)
	}
	defer physical.Close()
	user := agentGuestUser(spec.Project, spec.Agent)
	copyLock, err := lockFile(w.Home, ".ws-agent-"+user+".lock")
	if err != nil {
		return agentFenceUnproven("cannot open retained copy lock", err)
	}
	defer copyLock.Close()
	if err = unix.Flock(int(copyLock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return agentFenceUnproven("copy is still held by a runner", err)
	}
	a, err := openRetainedAgentCopy(spec, expected, true)
	if err != nil {
		return agentFenceUnproven("cannot verify the retained copy receipt", err)
	}
	marker := filepath.Join(w.Home, ".ws-session-"+user)
	r, err := readAgentFence(marker)
	if err != nil || !r.matches(a) || r.Phase != "active" && r.Phase != "drained" {
		return agentFenceUnproven("private mount was not admitted or no matched process fence exists", err)
	}
	var s *Session
	if r.Phase == "active" {
		s, err = w.openFenceGuest(ctx, r)
		if err != nil {
			return agentFenceUnproven("cannot open the retained Guest runtime", err)
		}
		defer s.Close()
	}
	return completeAgentFence(ctx, s, marker, user, a, r)
}

// RetireAgentCopy removes only this copy, not Git branches/result artifacts
// or the shared pinned base. The caller's durable retention gate must still
// be valid while the host moves the copy into its private tombstone.
func (w Workstation) RetireAgentCopy(ctx context.Context, spec AgentCopySpec, expected AgentCopyBaseline, permit PermitCopyRetirement) error {
	if permit == nil || w.Projects != filepath.Join(spec.Home, "projects") {
		return errors.New("copy retirement requires a durable permit")
	}
	user := agentGuestUser(spec.Project, spec.Agent)
	if _, err := agentCopyLayout(spec); err != nil {
		return err
	}
	lock, err := lockFile(w.Home, ".ws-agent-"+user+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.New("private copy has an active process")
	}
	a, err := OpenAgentCopy(spec, expected)
	if err != nil {
		return err
	}
	marker := filepath.Join(w.Home, ".ws-session-"+user)
	r, err := readAgentFence(marker)
	if err != nil || !r.matches(a) || r.Phase != "drained" {
		return agentFenceUnproven("private copy has no verified drain receipt", err)
	}
	tombstone := a.receipt + ".retiring"
	removed := false
	err = permit(func(state CopyRetentionState) error {
		if removed || !CopyRetentionDue(time.Now(), state.TerminalAt, state.Days, state.Drained, state.UnconsumedEvidence, state.OpenDelegation) {
			return errors.New("copy retention has not expired")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := a.checkWorkIdentity(); err != nil {
			return err
		}
		if err := os.Mkdir(tombstone, 0o700); err != nil {
			return err
		}
		if a.spec.Mode != AgentCopyReadOnly {
			if err := os.Rename(a.work, filepath.Join(tombstone, "work")); err != nil {
				return err
			}
		}
		if err := os.Rename(a.receipt, filepath.Join(tombstone, "receipt.json")); err != nil {
			return err
		}
		removed = true
		return nil
	})
	if err != nil {
		return err
	}
	if !removed {
		return errors.New("retirement authorization did not remove the copy")
	}
	if err := os.Remove(marker); err != nil {
		return err
	}
	return os.RemoveAll(tombstone)
}

// AgentSessionProtocol is reported only after the binary-level protocol
// check. Adapter eligibility and real-machine mount verification are separate
// gates owned by the workspace service; no unsupported fallback is implied.
func AgentSessionProtocol() int { return guestwork.SessionVersion }

func (x *AgentWorkspace) Verify(ctx context.Context, command string) (int, []byte, error) {
	if x.closed || x.drained || x.Copy.spec.Mode == AgentCopyReadOnly {
		return -1, nil, errors.New("verification requires a live writable copy")
	}
	if strings.TrimSpace(command) == "" {
		return 0, nil, nil
	}
	var out bytes.Buffer
	code, err := x.s.Stream(ctx, x.user, x.cwd, map[string]string{"HOME": x.home, "CI": "1"}, []string{"/bin/sh", "-c", x.s.verificationToolchainPath(command)}, nil, &out, 10*time.Minute)
	return code, out.Bytes(), err
}
