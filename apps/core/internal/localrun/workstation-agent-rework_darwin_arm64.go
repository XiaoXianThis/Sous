//go:build cgo

package localrun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckAgentReworkActivation verifies host-side prerequisites for the first
// generation change from a retained ordinary copy. It does not connect to a
// Guest, mutate a fence, export work, or authorize a subsequent mount. An
// eventual mount must recheck these prerequisites while holding both locks,
// prove the original live Guest boot, and hold the durable execution permit.
func (w Workstation) CheckAgentReworkActivation(ctx context.Context, spec AgentCopySpec, prepared AgentReworkCopyReceipt, sourceBranch string) error {
	pin := prepared.Pin
	if w.Home != spec.Home || w.Projects != filepath.Join(spec.Home, "projects") || spec.Mode != AgentCopyGitWrite ||
		prepared.WorkIdentity == "" || pin.InputOID == "" || pin.InputTreeOID == "" || sourceBranch == spec.TargetRef {
		return ErrAgentCopyPinDrift
	}
	unlock, err := LockWorkstationDelivery(ctx, w.Home, spec.PhysicalKey, false)
	if err != nil {
		return err
	}
	defer unlock()
	physical, err := lockWorkspacePhysical(ctx, w.Home, spec.PhysicalKey, unix.LOCK_SH)
	if err != nil {
		return err
	}
	defer physical.Close()
	if _, err := os.Lstat(activeWriterMarker(w.Home, spec.PhysicalKey)); !errors.Is(err, os.ErrNotExist) {
		return agentFenceUnproven("legacy or plain writer has not drained", err)
	}
	user := agentGuestUser(spec.Project, spec.Agent)
	lock, err := lockFile(w.Home, ".ws-agent-"+user+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return agentFenceUnproven("copy is still held by a runner", err)
	}
	old, err := openRetainedAgentCopy(spec, pin.OldBaseline, true)
	if err != nil {
		return agentFenceUnproven("cannot verify original retained copy", err)
	}
	prior, err := readAgentFence(filepath.Join(w.Home, ".ws-session-"+user))
	if err := checkReworkPriorFence(old, prior, err); err != nil {
		return err
	}
	got, err := ObserveAgentReworkCopy(ctx, spec, pin)
	if err != nil || got != prepared {
		return errors.Join(ErrAgentCopyPinDrift, err)
	}
	if err := checkReworkDirectRef(ctx, spec.Source, sourceBranch, pin.SourceCandidateOID); err != nil {
		return err
	}
	return checkReworkDirectRef(ctx, spec.Source, spec.TargetRef, pin.TargetOID)
}

func checkReworkDirectRef(ctx context.Context, dir, ref, want string) error {
	if !strings.HasPrefix(ref, "refs/heads/") || !gitOIDPattern.MatchString(want) {
		return ErrAgentCopyPinDrift
	}
	if _, err := copyGitValue(ctx, dir, "check-ref-format", ref); err != nil {
		return errors.Join(ErrAgentCopyPinDrift, err)
	}
	_, err := copyGitValue(ctx, dir, "symbolic-ref", "-q", ref)
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 1 {
		return errors.Join(ErrAgentCopyPinDrift, err)
	}
	got, err := copyGitValue(ctx, dir, "show-ref", "--hash", "--verify", ref)
	if err != nil || got != want {
		return errors.Join(ErrAgentCopyPinDrift, err)
	}
	return nil
}

func checkReworkPriorFence(old AgentCopy, prior agentFenceRecord, err error) error {
	if err != nil || prior.Phase != "drained" || !prior.matches(old) {
		return agentFenceUnproven("no matched drain receipt for the original copy", err)
	}
	// The dedicated Guest was created with a static binding to the old work
	// leaf. Reopening that exact boot cannot switch the source of that mount.
	if prior.Guest != (scopedGuestBinding{}) {
		return agentFenceUnproven("dedicated Guest binds the original work tree", nil)
	}
	return nil
}
