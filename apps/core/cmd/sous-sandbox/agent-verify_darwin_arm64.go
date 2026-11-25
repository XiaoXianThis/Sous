//go:build cgo

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
)

func runAgentVerify(ctx context.Context, args []string) error {
	flags, w, home := wsFlags("sous-sandbox agent-verify")
	var db string
	var r autowork.AgentVerifyRequest
	flags.StringVar(&db, "workspace-db", "", "")
	flags.StringVar(&r.TaskID, "task", "", "")
	flags.StringVar(&r.ProjectID, "project", "", "")
	flags.Int64Var(&r.Revision, "candidate-rev", 0, "")
	flags.Int64Var(&r.Version, "queue-version", 0, "")
	flags.StringVar(&r.PhysicalKey, "physical-key", "", "")
	flags.StringVar(&r.TargetOID, "target-oid", "", "")
	flags.StringVar(&r.TreeOID, "expected-tree", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected agent-verify arguments")
	}
	if err := finish(w, *home); err != nil {
		return err
	}
	parent, err := takeAgentPipe(os.Stdin)
	if err != nil {
		return err
	}
	defer parent.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// There is no data protocol on stdin. Any input or disconnect ends the
	// attempt; the owner holds the pipe open until the subprocess exits.
	go func() {
		_, _ = io.CopyN(io.Discard, parent, 1)
		cancel()
	}()
	spec, policy, err := autowork.ReadAgentVerifyPolicy(ctx, db, r)
	if err != nil {
		return err
	}
	spec.Home = filepath.Dir(w.Projects)
	pin := spec
	pin.Mode = localrun.AgentCopyGitWrite
	if _, err := localrun.ResolveAgentCopyPin(ctx, pin); err != nil {
		return err
	}
	verifySpec := spec
	verifySpec.TargetRef, verifySpec.BaseOID = "", ""
	receipt, err := w.VerifyAgentTree(ctx, verifySpec, r.TreeOID, policy)
	if err != nil {
		return err
	}
	liveSpec, livePolicy, err := autowork.ReadAgentVerifyPolicy(ctx, db, r)
	liveSpec.Home = spec.Home
	if err != nil || ctx.Err() != nil || liveSpec != spec || livePolicy != policy {
		return localrun.ErrAgentVerifyUnproven
	}
	if _, err := localrun.ResolveAgentCopyPin(ctx, pin); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(receipt)
}

func runAgentVerifyFence(ctx context.Context, args []string) error {
	flags, w, home := wsFlags("sous-sandbox agent-verify-fence")
	var spec localrun.AgentCopySpec
	flags.StringVar(&spec.Project, "project", "", "")
	flags.StringVar(&spec.Agent, "copy", "", "")
	flags.StringVar(&spec.PhysicalKey, "physical-key", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected agent-verify-fence arguments")
	}
	if err := finish(w, *home); err != nil {
		return err
	}
	if spec == (localrun.AgentCopySpec{}) {
		return w.FenceAgentVerifications(ctx)
	}
	return w.FenceAgentVerification(ctx, spec)
}
