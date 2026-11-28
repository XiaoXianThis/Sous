package hub

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestlife"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
)

type agentProfileLookup func(string, string, string) (guestwork.SessionCapabilities, bool)

func qualifiedAgentProfile(lookup agentProfileLookup, helper, version string) (guestwork.SessionCapabilities, bool) {
	a, ok := guestwork.AgentByID(helper)
	if !ok || version == "" || a.Version != version || !slices.Contains(a.Sources(), guestwork.SourceSous) || lookup == nil {
		return guestwork.SessionCapabilities{}, false
	}
	p, ok := lookup(helper, version, guestwork.SourceSous)
	return p, ok && p.Enabled()
}

func hasAgentProfile(lookup agentProfileLookup) bool {
	for _, a := range guestwork.Agents {
		if _, ok := qualifiedAgentProfile(lookup, a.ID, a.Version); ok {
			return true
		}
	}
	return false
}

type agentRunner struct {
	cfg    autowork.Config
	wsArgs func(context.Context) ([]string, error)
	quota  bool
}

func (r agentRunner) command(ctx context.Context, args ...string) *guestlife.Command {
	cmd := r.cfg.Launches.Command(ctx, r.cfg.Runner, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + r.cfg.Home, "LANG=C.UTF-8"}
	cmd.Dir = r.cfg.Home
	cmd.WaitDelay = time.Second
	return cmd
}

func (r agentRunner) checkProtocol(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var v struct {
		Version int `json:"version"`
	}
	if err := runAgentJSON(r.command(ctx, "agent-protocol"), &v, 256); err != nil {
		if cause := ctx.Err(); cause != nil {
			return cause
		}
		return err
	}
	if v.Version != guestwork.SessionVersion {
		return guestwork.ErrUnsupportedSessionVersion
	}
	return nil
}

func (r agentRunner) supportsQuota(ctx context.Context, timeout time.Duration) bool {
	if nativeAgentQuotaSocket == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var v struct {
		Version int `json:"version"`
	}
	return runAgentJSON(r.command(ctx, "agent-quota-protocol"), &v, 256) == nil && v.Version == localrun.AgentQuotaProtocol
}

func (r agentRunner) copyArgs(ctx context.Context, command string, spec localrun.AgentCopySpec, digest string) ([]string, error) {
	ws, err := r.wsArgs(ctx)
	if err != nil {
		return nil, err
	}
	args := []string{command, "--project", spec.Project, "--agent", spec.Agent,
		"--copy-mode", string(spec.Mode), "--physical-key", spec.PhysicalKey,
		"--target-ref", spec.TargetRef, "--base-oid", spec.BaseOID, "--base-manifest", digest}
	if command == "agent-session" && spec.ReviewTargetOID != "" {
		args = append(args, "--review-target-oid", spec.ReviewTargetOID)
	}
	if command == "agent-session" && spec.ConflictInputOID != "" {
		args = append(args, "--conflict-input-oid", spec.ConflictInputOID)
	}
	if command != "agent-fence" {
		args = append(args, "--source", spec.Source, "--source-identity", spec.SourceIdentity)
	}
	return append(args, ws...), nil
}

// The v1 host receipts use Go's original default JSON names. Make the
// spelling explicit for StrictObject, which rejects aliases and duplicates.
type agentBaselineReceipt struct {
	PhysicalKey    string `json:"PhysicalKey"`
	TargetRef      string `json:"TargetRef"`
	BaseOID        string `json:"BaseOID"`
	ManifestDigest string `json:"ManifestDigest"`
}

type agentCheckpointReceipt struct {
	ManifestDigest string   `json:"ManifestDigest"`
	Paths          []string `json:"Paths"`
}

func (r agentRunner) checkpoint(ctx context.Context, spec localrun.AgentCopySpec, digest string) (localrun.AgentCopyCheckpoint, error) {
	var p agentCheckpointReceipt
	args, err := r.copyArgs(ctx, "agent-checkpoint", spec, digest)
	if err == nil {
		err = runAgentJSON(r.command(ctx, args...), &p, guestwork.MaxSessionFrame)
	}
	return localrun.AgentCopyCheckpoint(p), err
}

func (r agentRunner) fence(ctx context.Context, spec localrun.AgentCopySpec, digest string) error {
	args, err := r.copyArgs(ctx, "agent-fence", spec, digest)
	if err != nil {
		return err
	}
	cmd := r.command(ctx, args...)
	stderr := &agentRunnerOutput{max: 4096}
	cmd.Stderr = stderr
	return agentRunnerError(cmd.Run(), stderr)
}

type agentRunnerOutput struct {
	buf bytes.Buffer
	max int
	cut bool
}

func (b *agentRunnerOutput) Write(p []byte) (int, error) {
	n := min(b.max-b.buf.Len(), len(p))
	_, _ = b.buf.Write(p[:n])
	b.cut = b.cut || n < len(p)
	return len(p), nil
}

func runAgentJSON(cmd *guestlife.Command, out any, max int) error {
	stdout, stderr := &agentRunnerOutput{max: max}, &agentRunnerOutput{max: 4096}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		return agentRunnerError(err, stderr)
	}
	if stdout.cut {
		return errors.New("agent runner receipt exceeds limit")
	}
	return guestwork.StrictObject(stdout.buf.Bytes(), out)
}

func agentRunnerError(err error, stderr *agentRunnerOutput) error {
	if err != nil {
		switch text := stderr.buf.String(); {
		case strings.HasPrefix(text, "agent_copy_pin_drift:"):
			return errors.Join(localrun.ErrAgentCopyPinDrift, err)
		case strings.HasPrefix(text, "agent_fence_unproven:"):
			return errors.Join(localrun.ErrAgentFenceUnproven, err)
		default:
			for _, line := range strings.Split(text, "\n") {
				if code, ok := strings.CutPrefix(line, "sous-diag "); ok && guestwork.IsFailureCode(code) {
					return errors.Join(guestwork.ExecutionFailure(code), err)
				}
			}
		}
	}
	return err // Do not put private runner stderr in Hub errors.
}

type agentRunnerProcess struct {
	quota *agentQuotaControl
	peer  *guestwork.SessionPeer
	cmd   *guestlife.Command
	out   string
	done  chan struct{}
	err   error // read only after done
}

// A runner gets its own host-only receipt directory and pipe pair. Do not tie
// its OS lifetime to a single prompt or HTTP context: after a soft disconnect
// the runner gets a chance to drain the VM and persist its final receipts.
func (r agentRunner) start(ctx context.Context, spec localrun.AgentCopySpec, digest, verify, attempt string,
	admit func(start func() error) error, quota *localrun.AgentQuotaBinding) (*agentRunnerProcess, error) {
	if admit == nil {
		return nil, errors.New("agent runner admission required")
	}
	args, err := r.copyArgs(ctx, "agent-session", spec, digest)
	if err != nil {
		return nil, err
	}
	root := filepath.Join(r.cfg.Home, "agent-runs")
	if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if st, err := os.Lstat(root); err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("unsafe agent receipt directory")
	}
	if !filepath.IsLocal(attempt) || filepath.Base(attempt) != attempt {
		return nil, errors.New("invalid agent runner attempt")
	}
	out := filepath.Join(root, attempt)
	if err := os.Mkdir(out, 0o700); err != nil {
		return nil, err
	}
	args = append(args, "--output", out, "--verify", verify)
	var control *agentQuotaControl
	var inherited *os.File
	if r.quota && quota != nil {
		conn, child, err := nativeAgentQuotaSocket()
		if err != nil {
			return nil, err
		}
		inherited = child
		defer inherited.Close()
		control = newAgentQuotaControl(conn, *quota)
		args = append(args, "--quota-control-fd=3", "--quota-task", quota.TaskID, "--quota-lease", quota.LeaseID,
			"--quota-epoch", strconv.FormatInt(quota.RuntimeEpoch, 10), "--quota-incarnation", strconv.FormatInt(quota.SessionIncarnation, 10))
	}
	keepControl := false
	defer func() {
		if control != nil && !keepControl {
			control.close()
		}
	}()
	cmd := r.command(context.Background(), args...)
	if inherited != nil {
		cmd.ExtraFiles = []*os.File{inherited}
	}
	stdin, tx, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	rx, stdout, err := os.Pipe()
	if err != nil {
		_ = tx.Close()
		return nil, err
	}
	defer stdout.Close()
	closeTransport := func() {
		_ = tx.Close()
		_ = rx.Close()
	}
	stderr := &agentRunnerOutput{max: 4096}
	var diagnostics guestwork.AgentDiagnosticTail
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, io.MultiWriter(stderr, &diagnostics)
	if err := ctx.Err(); err != nil {
		closeTransport()
		return nil, err
	}
	startErr := admit(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return cmd.Start()
	})
	if cmd.Process == nil {
		closeTransport()
		if startErr == nil {
			startErr = errors.New("agent runner was not started")
		}
		return nil, startErr
	}
	keepControl = true
	p := &agentRunnerProcess{cmd: cmd, out: out, done: make(chan struct{}), quota: control}
	p.peer = guestwork.NewOrderedParentSessionPeer(rx, agentFrameWriter{tx}, closeTransport)
	go func() {
		p.err = agentRunnerError(cmd.Wait(), stderr)
		if control != nil {
			control.close()
		}
		switch {
		case errors.Is(p.err, localrun.ErrAgentCopyPinDrift):
			diagnostics.Record("agent_copy_pin_drift")
		case errors.Is(p.err, localrun.ErrAgentFenceUnproven):
			diagnostics.Record("agent_fence_unproven")
		case p.err != nil:
			diagnostics.Record("runner_exit_failed")
		default:
			diagnostics.Record("runner_exit_ok")
		}
		writeAgentDiagnostics(out, diagnostics.String())
		close(p.done)
	}()
	if startErr != nil {
		// The process started, but admission's commit is uncertain. Keep its
		// handle for fencing; do not send it the session_start frame.
		p.peer.Close()
	}
	return p, startErr
}

// Diagnostics are best-effort and never participate in settlement.
func writeAgentDiagnostics(out, text string) {
	root, err := os.OpenRoot(out)
	if err != nil {
		return
	}
	defer root.Close()
	f, err := root.OpenFile("diagnostics.log", os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err == nil {
		_, _ = f.WriteString(text)
		_ = f.Close()
	}
}

// The actual final wire write may occur under the authorization writer. Never
// let a stalled child keep that writer indefinitely.
type agentFrameWriter struct{ f *os.File }

func (w agentFrameWriter) Write(p []byte) (int, error) {
	if err := w.f.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return 0, err
	}
	return w.f.Write(p)
}

// Open only the exact helper build selected by the host. The runner supplies
// the Guest mount and home; credentials never cross this boundary.
func (p *agentRunnerProcess) open(ctx context.Context, helper, version, model, load string,
	admit func(send func() error) error) (ready guestwork.ReadySession, err error) {
	if admit == nil {
		return ready, errors.New("agent session admission required")
	}
	var call *guestwork.SessionCall
	err = admit(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		call, err = p.peer.Begin(guestwork.SessionStart, guestwork.StartSession{
			Helper: helper, Version: version, LoadSessionID: load,
			Run: guestwork.AgentRun{Source: guestwork.SourceSous, Model: model},
		})
		return err
	})
	if err != nil || call == nil {
		p.peer.Close()
		if err == nil {
			err = errors.New("agent session start was not sent")
		}
		return ready, err
	}
	err = call.Wait(ctx, &ready)
	return ready, err
}

func (p *agentRunnerProcess) wait(ctx context.Context) error {
	select {
	case <-p.done:
		return p.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *agentRunnerProcess) receipt(name string, out any) error {
	root, err := os.OpenRoot(p.out)
	if err != nil {
		return err
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() > guestwork.MaxSessionFrame {
		return errors.New("invalid agent runner receipt")
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, guestwork.MaxSessionFrame+1))
	if err != nil {
		return err
	}
	if len(b) > guestwork.MaxSessionFrame {
		return errors.New("agent runner receipt exceeds limit")
	}
	return guestwork.StrictObject(b, out)
}
