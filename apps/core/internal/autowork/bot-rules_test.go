package autowork

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/policy"
)

func TestWorkstationModeChangeDoesNotBlockAnIsolatedJob(t *testing.T) {
	f := newBotWorkFixture(t)
	f.bridge.options.Rules = NewWorkstationRules()
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.log.Append(f.ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "proj", Name: "Fixture", DefaultMode: policy.ModeDefault})); err != nil {
		t.Fatal(err)
	}
	if j, err := f.s.claim(f.ctx, func() {}); err != nil || j.ID != r.TaskID {
		t.Fatalf("mode change blocked previously authorized isolated work: %+v (%v)", j, err)
	}
}

func TestWorkstationRulesMatchLegacyTaskExecuteAcrossModesAndOperations(t *testing.T) {
	modes := []string{policy.ModeOpen, policy.ModeDefault, policy.ModeAuto, policy.ModeReadOnly, policy.ModeVerify, "invalid"}
	operations := []struct {
		name, kind, verify string
	}{
		{name: "write", kind: "dev"},
		{name: "read-only research", kind: "research"},
		{name: "with verification", kind: "dev", verify: "true"},
	}
	ctx := context.Background()
	for _, mode := range modes {
		for _, op := range operations {
			t.Run(mode+"/"+op.name, func(t *testing.T) {
				setMode := func(f *fixture) {
					t.Helper()
					if _, err := f.s.log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{
						ProjectID: "proj", Name: "Fixture", DefaultMode: mode,
					})); err != nil {
						t.Fatal(err)
					}
				}
				legacy := newFixture(t, false)
				bot := newBotWorkFixture(t)
				setMode(legacy)
				setMode(bot.fixture)
				bot.bridge.options.Rules = NewWorkstationRules()
				args := bot.args
				args.Kind, args.Verify = op.kind, op.verify
				if op.kind == "research" {
					args.Brief = "Read the fixture and summarize it without editing files."
				}

				// task_execute in f566f22 forwards these fields to Execute.
				old, oldErr := legacy.s.Execute(ctx, Request{
					ThreadID: "main", ProjectID: "proj", SourceSeq: 1,
					Title: args.Title, Goal: args.Brief, Acceptance: args.Acceptance,
					Kind: args.Kind, Verify: args.Verify, Helper: args.Helper,
				})
				new, newErr := bot.delegate(args, bot.turn)
				if oldErr != nil || newErr != nil {
					t.Fatalf("registration: task_execute=%v, delegate=%v", oldErr, newErr)
				}
				oldJob, oldErr := legacy.s.claim(ctx, func() {})
				newJob, newErr := bot.s.claim(ctx, func() {})
				if oldErr != nil || newErr != nil || oldJob.ID != old.ID || newJob.ID != new.TaskID {
					t.Fatalf("claim: task_execute=%q (%v), delegate=%q (%v)", oldJob.ID, oldErr, newJob.ID, newErr)
				}
				if newJob.State != oldJob.State || newJob.Kind != oldJob.Kind || newJob.Verify != oldJob.Verify || newJob.Helper != oldJob.Helper || newJob.Goal != oldJob.Goal {
					t.Fatalf("claimed jobs differ: task_execute=%+v, delegate=%+v", oldJob, newJob)
				}
			})
		}
	}
}

func TestWorkstationRulesStillRequireDirectoryGrant(t *testing.T) {
	f := newBotWorkFixture(t)
	f.bridge.options.Rules = NewWorkstationRules()
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.Revoke(f.ctx, "proj"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.claim(f.ctx, func() {}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("revoked work was not parked: %v", err)
	}
	if j, err := f.s.job(f.ctx, r.TaskID); err != nil || j.State != StateBlocked {
		t.Fatalf("revoked work: %+v (%v)", j, err)
	}
}
