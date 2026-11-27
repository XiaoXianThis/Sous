//go:build cgo

package localrun

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"
)

const agentCopyVerify AgentCopyMode = "verify_only"

// prepareAgentVerifyCopy never uses the ref, host checkout or shared base
// cache as input. Unsupported paths or entries cannot produce a receipt for
// a partial checkout of the expected tree.
func prepareAgentVerifyCopy(ctx context.Context, spec AgentCopySpec, tree string) (AgentCopy, error) {
	a, err := agentCopyLayout(spec)
	if err != nil || spec.Mode != agentCopyVerify || !gitOIDPattern.MatchString(tree) {
		return a, ErrAgentVerifyUnproven
	}
	checkSource := func() error {
		key, git, err := ProjectPhysicalKey(ctx, spec.Source, spec.SourceIdentity)
		if err != nil || !git || key != spec.PhysicalKey {
			return ErrAgentCopyPinDrift
		}
		return nil
	}
	if err := checkSource(); err != nil {
		return a, err
	}
	if kind, err := copyGitValue(ctx, spec.Source, "cat-file", "-t", tree); err != nil || kind != "tree" {
		return a, ErrAgentVerifyUnproven
	}
	for _, dir := range []string{filepath.Dir(a.receipt), filepath.Dir(filepath.Dir(a.work)), filepath.Dir(a.work)} {
		if err := privateDir(dir); err != nil {
			return a, err
		}
	}
	stage, err := os.MkdirTemp(filepath.Dir(a.receipt), "verify-")
	if err != nil {
		return a, err
	}
	defer os.RemoveAll(stage)
	if skipped, err := materializeGitTree(ctx, spec.Source, tree, stage, true); err != nil || skipped != 0 {
		return a, errors.Join(ErrAgentVerifyUnproven, err)
	}
	files, skipped, err := hashAgentTree(ctx, stage, false)
	if err != nil || skipped != 0 {
		return a, errors.Join(ErrAgentVerifyUnproven, err)
	}
	if err := checkSource(); err != nil {
		return a, err
	}
	if err := unix.RenameatxNp(unix.AT_FDCWD, stage, unix.AT_FDCWD, a.work, unix.RENAME_EXCL); err != nil {
		return a, err
	}
	workID, err := IdentifySource(a.work)
	if err != nil {
		return a, err
	}
	// In this host-only fence record BaseOID names the immutable verification
	// input; the distinct mode cannot be used for an agent copy or delivery.
	a.manifest = agentCopyManifest{Mode: spec.Mode, SourceIdentity: spec.SourceIdentity, WorkIdentity: workID, Files: files,
		Baseline: AgentCopyBaseline{PhysicalKey: spec.PhysicalKey, BaseOID: tree, ManifestDigest: agentManifestDigest(files)}}
	return a, writeCloneReceipt(a.receipt, a.manifest)
}

// VerifyAgentTree runs only the host-resolved policy command as a fresh Guest
// UID. No driver, model connection or helper credentials are started.
func (w Workstation) VerifyAgentTree(ctx context.Context, spec AgentCopySpec, tree string, policy AgentVerifyPolicy) (AgentVerifyReceipt, error) {
	if !validVerificationCopy(spec) || !gitOIDPattern.MatchString(tree) || !policy.Valid() {
		return AgentVerifyReceipt{}, ErrAgentVerifyUnproven
	}
	if err := w.runtimeEnv(); err != nil {
		return AgentVerifyReceipt{}, errors.Join(ErrAgentVerifyUnproven, err)
	}
	lock, err := lockFile(w.Home, AgentVerifyRuntimeLock)
	if err != nil {
		return AgentVerifyReceipt{}, err
	}
	defer lock.Close()
	if err := flockWait(ctx, lock, unix.LOCK_SH); err != nil || ctx.Err() != nil {
		return AgentVerifyReceipt{}, errors.Join(ErrAgentVerifyUnproven, err, ctx.Err())
	}
	spec.Mode = agentCopyVerify
	w.Driver = "" // verification does not even install a Guest driver
	x, err := w.openAgentWorkspace(ctx, spec, nil, tree)
	if err != nil {
		return AgentVerifyReceipt{}, errors.Join(ErrAgentVerifyUnproven, err)
	}
	defer x.Release()
	kernel, runErr := x.prepareVerificationScope(ctx)
	code := -1
	if runErr == nil {
		run, cancel := context.WithTimeout(ctx, policy.Timeout)
		code, runErr = x.runVerificationCommand(run, kernel, policy)
		runErr = errors.Join(runErr, run.Err())
		cancel()
	}
	settle, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stop()
	if err := x.Drain(settle); err != nil {
		return AgentVerifyReceipt{}, errors.Join(ErrAgentVerifyUnproven, err)
	}
	if err := x.removeVerificationCopy(settle); err != nil {
		return AgentVerifyReceipt{}, errors.Join(ErrAgentVerifyUnproven, err)
	}
	if runErr != nil || ctx.Err() != nil {
		return AgentVerifyReceipt{}, errors.Join(ErrAgentVerifyUnproven, runErr, ctx.Err())
	}
	return AgentVerifyReceipt{Binding: policy.Binding(tree), ExitCode: code}, nil
}

func (x *AgentWorkspace) runVerificationCommand(ctx context.Context, kernel guestQuotaKernel, policy AgentVerifyPolicy) (int, error) {
	var out bytes.Buffer
	argv := append([]string{quotaPython}, kernel.args("verify", x.s.verificationToolchainPath(policy.Command))...)
	status, err := x.s.Stream(ctx, "root", x.cwd, map[string]string{"HOME": x.home, "CI": "1"}, argv, nil, &out, policy.Timeout+2*time.Second)
	if err != nil || status != 0 {
		return -1, errors.Join(ErrAgentVerifyUnproven, err)
	}
	// The root observer emits only the observed exit. Command output is not
	// a receipt and is never forwarded to the host or interpreted as status.
	body := out.String()
	code, err := strconv.Atoi(strings.TrimSuffix(body, "\n"))
	if err != nil || code < 0 || code > 255 || body != strconv.Itoa(code)+"\n" {
		return -1, ErrAgentVerifyUnproven
	}
	return code, nil
}

func validVerificationCopy(spec AgentCopySpec) bool {
	return guestwork.PrivateCopySegment(spec.Project) != "" && guestwork.PrivateCopySegment(spec.Agent) != "" && strings.HasPrefix(spec.Agent, "verify") &&
		len(spec.PhysicalKey) == 64 && gitOIDPattern.MatchString(spec.PhysicalKey)
}

func (x *AgentWorkspace) prepareVerificationScope(ctx context.Context) (guestQuotaKernel, error) {
	r, err := readAgentFence(x.marker)
	if err != nil || !r.matches(x.Copy) || r.Phase != "active" || r.QuotaNonce != "" {
		return guestQuotaKernel{}, agentFenceUnproven("verification mount was not admitted", err)
	}
	r.QuotaNonce = rand.Text()
	if err := writeAgentFence(x.marker, r); err != nil {
		return guestQuotaKernel{}, err
	}
	k := guestQuotaKernel{s: x.s, user: x.user, cwd: x.cwd, mode: agentCopyVerify, boot: r.BootID, nonce: r.QuotaNonce}
	_, err = k.run(ctx, "prepare", "")
	return k, err
}

// FenceAgentVerification is called only after waiting for the verification
// subprocess. It uses the same boot-pinned fence, even after grant revocation.
func (w Workstation) FenceAgentVerification(ctx context.Context, spec AgentCopySpec) error {
	if !validVerificationCopy(spec) {
		return ErrAgentFenceUnproven
	}
	return w.fenceVerification(ctx, filepath.Join(w.Home, AgentVerifyFencePrefix+agentGuestUser(spec.Project, spec.Agent)), &spec)
}

// FenceAgentVerifications is the startup barrier. It does not start a VM or
// infer drain from a new boot and must precede machine admission.
func (w Workstation) FenceAgentVerifications(ctx context.Context) error {
	if _, err := os.Lstat(w.Home); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := w.runtimeEnv(); err != nil {
		return err
	}
	lock, err := lockFile(w.Home, AgentVerifyRuntimeLock)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := flockWait(ctx, lock, unix.LOCK_EX); err != nil {
		return err
	}
	entries, err := os.ReadDir(w.Home)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), AgentVerifyFencePrefix) {
			if err := w.fenceVerification(ctx, filepath.Join(w.Home, entry.Name()), nil); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (w Workstation) fenceVerification(ctx context.Context, marker string, want *AgentCopySpec) error {
	r, err := readAgentFence(marker)
	if errors.Is(err, os.ErrNotExist) && want != nil {
		return nil // no Guest command starts before the durable marker
	}
	if err != nil || r.Version != 1 || r.Mode != agentCopyVerify || r.TargetRef != "" || r.WorkID == "" ||
		!agentBootID.MatchString(r.BootID) || !gitOIDPattern.MatchString(r.BaseOID) || !gitOIDPattern.MatchString(r.ManifestDigest) ||
		len(r.ManifestDigest) != 64 || !r.Guest.valid() || r.QuotaNonce != "" && !quotaNoncePattern.MatchString(r.QuotaNonce) {
		return agentFenceUnproven("invalid verification fence", err)
	}
	spec := AgentCopySpec{Home: filepath.Dir(w.Projects), Project: r.Project, Agent: r.Agent, Mode: r.Mode, PhysicalKey: r.PhysicalKey, BaseOID: r.BaseOID}
	user := agentGuestUser(r.Project, r.Agent)
	if !validVerificationCopy(spec) || filepath.Base(marker) != AgentVerifyFencePrefix+user ||
		want != nil && (want.Project != r.Project || want.Agent != r.Agent || want.PhysicalKey != r.PhysicalKey) {
		return agentFenceUnproven("verification fence identity changed", nil)
	}
	lock, err := lockFile(w.Home, ".ws-agent-"+user+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := flockWait(ctx, lock, unix.LOCK_EX); err != nil {
		return err
	}
	current, err := readAgentFence(marker)
	if err != nil || current != r {
		return agentFenceUnproven("verification fence changed before drain", err)
	}
	if r.Phase == "drained" {
		return syncAgentFenceDir(marker)
	}
	if r.Phase != "active" {
		return agentFenceUnproven("verification mount admission cannot be proven", nil)
	}
	a, err := openRetainedAgentCopy(spec, AgentCopyBaseline{PhysicalKey: r.PhysicalKey, BaseOID: r.BaseOID, ManifestDigest: r.ManifestDigest}, true)
	if err != nil {
		return err
	}
	s, err := w.openFenceGuest(ctx, r)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := completeAgentFence(ctx, s, marker, user, a, r); err != nil {
		return err
	}
	// If retirement is interrupted, the persisted drain still proves the
	// machine slot is no longer occupied. Never remove an unproven copy.
	x := AgentWorkspace{Copy: a, s: s, user: user, marker: marker, drained: true}
	_ = x.removeVerificationCopy(ctx)
	return nil
}

func (x *AgentWorkspace) removeVerificationCopy(ctx context.Context) error {
	if !x.drained || x.Copy.spec.Mode != agentCopyVerify {
		return ErrAgentVerifyUnproven
	}
	code, err := x.s.Stream(ctx, "root", "/", nil, []string{"/bin/sh", "-c", `set -eu
userdel --remove "$1"
! id "$1" >/dev/null 2>&1
[ ! -e "/home/$1" ] && [ ! -L "/home/$1" ]`, "sh", x.user}, nil, nil, 15*time.Second)
	if err != nil || code != 0 {
		return errors.Join(ErrAgentVerifyUnproven, err)
	}
	if x.s.scoped != (scopedGuestBinding{}) {
		if err := x.s.Box.Destroy(ctx, msb.WithDestroyForce()); err != nil {
			return err
		}
	}
	if err := x.Copy.checkWorkIdentity(); err != nil {
		return err
	}
	if err := os.RemoveAll(x.Copy.work); err != nil {
		return err
	}
	if err := os.Remove(x.Copy.receipt); err != nil {
		return err
	}
	return os.Remove(x.marker)
}
