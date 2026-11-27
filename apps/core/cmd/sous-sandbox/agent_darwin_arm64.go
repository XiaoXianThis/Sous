//go:build cgo

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"golang.org/x/sys/unix"
)

// The child protocol occupies stdout alone. Copy and completion receipts go
// to the host-only output directory, which is not mounted in the Guest.
func runPrivateAgent(ctx context.Context, command string, args []string) error {
	if command == "agent-protocol" {
		if len(args) != 0 {
			return errors.New("unexpected protocol arguments")
		}
		return json.NewEncoder(os.Stdout).Encode(struct {
			Version int `json:"version"`
		}{localrun.AgentSessionProtocol()})
	}
	flags, w, sousHome := wsFlags("sous-sandbox " + command)
	var spec localrun.AgentCopySpec
	var baseline localrun.AgentCopyBaseline
	var mode, output, verify string
	var quotaFD int
	var quota localrun.AgentQuotaBinding
	flags.IntVar(&quotaFD, "quota-control-fd", 0, "")
	flags.StringVar(&quota.TaskID, "quota-task", "", "")
	flags.StringVar(&quota.LeaseID, "quota-lease", "", "")
	flags.Int64Var(&quota.RuntimeEpoch, "quota-epoch", 0, "")
	flags.Int64Var(&quota.SessionIncarnation, "quota-incarnation", 0, "")
	flags.StringVar(&spec.Source, "source", "", "")
	flags.StringVar(&spec.SourceIdentity, "source-identity", "", "")
	flags.StringVar(&spec.Project, "project", "", "")
	flags.StringVar(&spec.Agent, "agent", "", "")
	flags.StringVar(&spec.TargetRef, "target-ref", "", "")
	flags.StringVar(&spec.BaseOID, "base-oid", "", "")
	flags.StringVar(&spec.ReviewTargetOID, "review-target-oid", "", "")
	flags.StringVar(&spec.ConflictInputOID, "conflict-input-oid", "", "")
	flags.StringVar(&mode, "copy-mode", "", "")
	flags.StringVar(&spec.PhysicalKey, "physical-key", "", "")
	flags.StringVar(&baseline.ManifestDigest, "base-manifest", "", "")
	flags.StringVar(&output, "output", "", "")
	flags.StringVar(&verify, "verify", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected private agent arguments")
	}
	if quotaFD != 0 || quota != (localrun.AgentQuotaBinding{}) {
		if command != "agent-session" || quotaFD < 3 {
			return errors.New("quota_unproven: quota requires a private agent-session control socket")
		}
		quota.AgentID = spec.Agent
	}
	if err := finish(w, *sousHome); err != nil {
		return err
	}
	spec.Home, spec.Mode = filepath.Dir(w.Projects), localrun.AgentCopyMode(mode)
	baseline.PhysicalKey, baseline.TargetRef, baseline.BaseOID = spec.PhysicalKey, spec.TargetRef, spec.BaseOID
	if command == "agent-pin" {
		p, err := localrun.ResolveAgentCopyPin(ctx, spec)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(p)
	}
	if command == "agent-checkpoint" {
		a, err := localrun.OpenAgentCopy(spec, baseline)
		if err != nil {
			return err
		}
		p, err := a.Checkpoint(ctx)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(p)
	}
	if command == "agent-fence" {
		// Source flags are optional for fence only: revocation may have
		// deleted the live grant. The retained pins and host receipt must match.
		return w.FenceAgentWorkspace(ctx, spec, baseline)
	}
	if !filepath.IsAbs(output) || filepath.Clean(output) != output {
		return errors.New("host-only output directory required")
	}
	if spec.Mode == localrun.AgentCopyReadOnly && verify != "" {
		return errors.New("read-only task cannot run write-enabled verification")
	}
	if spec.PhysicalKey == "" || spec.TargetRef != "" && spec.BaseOID == "" {
		return errors.New("physical key and any target commit must be pinned in the copy intent")
	}
	out, err := os.OpenRoot(output)
	if err != nil {
		return err
	}
	defer out.Close()
	in, err := takeAgentPipe(os.Stdin)
	if err != nil {
		return err
	}
	defer in.Close()
	wire, err := takeAgentPipe(os.Stdout)
	if err != nil {
		return err
	}
	defer wire.Close()
	var expected *localrun.AgentCopyBaseline
	if baseline.ManifestDigest != "" {
		expected = &baseline
	}
	x, err := w.OpenAgentWorkspace(ctx, spec, expected)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sous-diag "+guestwork.FailureCode(err))
		return err
	}
	defer x.Release()
	drain := func() error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return x.Drain(cleanup)
	}
	if spec.ConflictInputOID != "" {
		seed, err := x.Copy.Checkpoint(ctx)
		if err != nil {
			return errors.Join(err, drain())
		}
		if err := writeAgentReceipt(out, "copy-seeded.json", seed); err != nil {
			return errors.Join(err, drain())
		}
	}
	if err = writeAgentReceipt(out, "copy-ready.json", x.Copy.Baseline()); err != nil {
		return errors.Join(err, drain())
	}
	var baselineExit, verifyExit int
	var logs []byte
	if verify != "" {
		baselineExit, logs, err = x.Verify(ctx, verify)
		writePrivateAgentVerifyDiagnostic("baseline", baselineExit, err)
		if err != nil {
			return errors.Join(err, drain())
		}
	}
	if err = drivePrivateAgent(ctx, x, in, wire, quotaFD, quota); err != nil {
		var diagnostics guestwork.AgentDiagnosticTail
		diagnostics.Record("agent_session_failed")
		_, _ = os.Stderr.WriteString(diagnostics.String())
		return errors.Join(err, drain())
	}
	if verify != "" {
		var log []byte
		verifyExit, log, err = x.Verify(ctx, verify)
		writePrivateAgentVerifyDiagnostic("verification", verifyExit, err)
		if err != nil {
			return errors.Join(err, drain())
		}
		logs = append(append(logs, '\n'), log...)
	}
	if err = drain(); err != nil {
		return err
	}
	where, checkpoint, err := x.Copy.CollectReport(ctx, output, verifyExit, logs)
	if err != nil {
		return err
	}
	// The result receipt is written last. The parent binds this sample, not a
	// later rescan of the copy, to any candidate built from these artifacts.
	if err = writeAgentReceipt(out, "copy-checkpoint.json", checkpoint); err != nil {
		return err
	}
	return writeAgentReceipt(out, "copy-result.json", guestwork.Result{Directory: where, Changes: len(checkpoint.Paths), BaselineExit: baselineExit, VerifyExit: verifyExit})
}

func writePrivateAgentVerifyDiagnostic(stage string, exit int, err error) {
	var tail guestwork.AgentDiagnosticTail
	switch {
	case err == nil && exit == 127:
		tail.Record(stage + "_command_not_found")
	case err != nil || exit != 0:
		tail.Record(stage + "_failed")
	}
	_, _ = os.Stderr.WriteString(tail.String())
}

func drivePrivateAgent(ctx context.Context, x *localrun.AgentWorkspace, in, wire *os.File, quotaFD int, b localrun.AgentQuotaBinding) error {
	if quotaFD == 0 {
		return x.DriveWithDiagnostics(ctx, in, wire, os.Stderr)
	}
	file := os.NewFile(uintptr(quotaFD), "agent-quota-control")
	if file == nil {
		return errors.New("quota_unproven: missing control socket")
	}
	defer file.Close()
	conn, err := net.FileConn(file)
	if err != nil {
		return errors.Join(errors.New("quota_unproven: invalid control socket"), err)
	}
	defer conn.Close()
	if c, ok := conn.(*net.UnixConn); !ok || c.LocalAddr().Network() != "unix" {
		return errors.New("quota_unproven: control requires a connected Unix stream socket")
	}
	if err := x.EnableAgentQuota(ctx, b); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := x.ServeAgentQuota(ctx, conn)
		if ctx.Err() == nil {
			err = errors.Join(errors.New("quota_unproven: control channel ended"), err)
		} else {
			err = nil
		}
		done <- err
		if err != nil {
			cancel()
		}
	}()
	err = x.DriveWithDiagnostics(ctx, in, wire, os.Stderr)
	cancel()
	return errors.Join(err, <-done)
}

// Inherited stdio is not registered with Go's poller. Upgrade the private
// pipe before streaming so cancellation and write deadlines unblock I/O.
func takeAgentPipe(f *os.File) (*os.File, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 {
		return nil, errors.New("private Guest protocol requires a pipe")
	}
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return nil, err
	}
	if err = unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	pipe := os.NewFile(uintptr(fd), f.Name())
	if err = pipe.SetDeadline(time.Time{}); err != nil {
		_ = pipe.Close()
		return nil, err
	}
	if err = f.Close(); err != nil {
		_ = pipe.Close()
		return nil, err
	}
	return pipe, nil
}

func writeAgentReceipt(root *os.Root, name string, v any) error {
	tmp := name + ".pending"
	if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		return errors.New("runner receipt already exists")
	}
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	err = json.NewEncoder(f).Encode(v)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = root.Rename(tmp, name); err != nil {
		return err
	}
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
