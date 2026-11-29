//go:build cgo

package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type reworkReviewScript struct {
	calls  int
	reject bool
}

func (*reworkReviewScript) Name() string { return "fixture-independent-review" }
func (s *reworkReviewScript) Stream(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
	s.calls++
	return provider.Response{Message: provider.Text(provider.RoleAssistant, fmt.Sprintf(`{"merge":%t,"confidence":"high","reason":"fixture verdict"}`, !s.reject))}, nil
}

func TestAgentReworkGitApproval(t *testing.T) {
	runAgentReworkGitApprovalCases(t, "exact-owner-approval", "target-moves-under-lock", "rerun-independent-review-rejects")
}

func TestAgentReworkGitWritebackRecovery(t *testing.T) {
	runAgentReworkGitApprovalCases(t, "spent-before-git", "git-before-receipt")
}

func runAgentReworkGitApprovalCases(t *testing.T, modes ...string) {
	t.Helper()
	for _, name := range modes {
		t.Run(name, func(t *testing.T) {
			testAgentReworkGitScriptedSettlement(t, "applied", func(dir, home string) (string, func(*eventlog.Log, store.BotReworkIntent)) {
				identity, err := localrun.IdentifySource(dir)
				if err != nil {
					t.Fatal(err)
				}
				key, isGit, err := localrun.ProjectPhysicalKey(t.Context(), dir, identity)
				if err != nil || !isGit {
					t.Fatalf("physical key: %s %v", key, err)
				}
				return key, func(log *eventlog.Log, i store.BotReworkIntent) {
					testSettledReworkApproval(t, log, i, dir, home, identity, key, name)
				}
			})
		})
	}
}

func testSettledReworkApproval(t *testing.T, log *eventlog.Log, i store.BotReworkIntent, dir, home, identity, key, mode string) {
	t.Helper()
	ctx := t.Context()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s (%v)", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(fn func(*store.Writer) error) {
		t.Helper()
		if _, err := log.Write(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(label string, fn func(*store.Writer) error) {
		t.Helper()
		if _, err := log.Write(ctx, fn); !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("%s: %v", label, err)
		}
	}
	// Only the identify subprocess is scripted; it returns the actual inode
	// identity used to derive the repository key. No other runner call is allowed.
	runner := filepath.Join(home, "identify-runner")
	if err := os.WriteFile(runner, []byte(fmt.Sprintf("#!/bin/sh\n[ \"$1\" = identify ] || exit 2\nprintf '%%s\\n' '%q'\n", identity)), 0o700); err != nil {
		t.Fatal(err)
	}
	write(func(w *store.Writer) error {
		_, err := w.Tx().Exec(`INSERT INTO auto_work_grants(project_id,directory,identity,model,epoch,since_seq) VALUES(?,?,?,'fixture',?,0)`, i.ProjectID, dir, identity, i.DirectoryEpoch)
		return err
	})
	reviewer := &reworkReviewScript{}
	locks, unlocks := 0, 0
	drift := mode == "target-moves-under-lock"
	moved := ""
	newHost := func(log *eventlog.Log) autowork.DeliveryBackend {
		service := autowork.New(log, autowork.Config{Home: home, Runner: runner})
		service.Model = func() (autowork.Model, bool) { return autowork.Model{ID: "fixture", Provider: reviewer}, true }
		bridge := autowork.NewBotBridge(service, autowork.BotBridgeOptions{
			Permissions: func(_ context.Context, b store.Bot) (botchat.BotPerms, error) {
				return botchat.BotPerms{BotID: b.ID, ProjectID: b.ProjectID, Version: b.PermVersion, Active: true, AutoMerge: true,
					Projects: []string{i.ProjectID}, Operations: []botchat.Operation{botchat.OpAutoMerge, botchat.OpExecute}, Helpers: []string{"codex"}, MaxParallel: 2}, nil
			},
			Rules: func(context.Context, *store.Writer, autowork.BotRuleRequest) (botchat.ExecutionRules, error) {
				return botchat.ExecutionRules{Allowed: []botchat.Operation{botchat.OpAutoMerge, botchat.OpExecute}, BudgetOK: true, StateOK: true, ScopeOK: true, MergeGateOK: true}, nil
			},
		})
		if !service.Settings(ctx).AutoMerge {
			t.Fatal("fixture global policy must allow auto-merge")
		}
		return autowork.NewStoreMergeHost(bridge, autowork.StoreMergeHostOptions{
			RuntimeHome: home,
			Artifacts: func(_ context.Context, e autowork.DeliveryEntry) (guestwork.Result, error) {
				if e.TaskID != i.TaskID || e.Revision != i.NextRev {
					return guestwork.Result{}, store.ErrBotConflict
				}
				return guestwork.Result{Directory: "sous-result-bbbbbbbbbbbb", Changes: 1}, nil
			},
			LockDelivery: func(ctx context.Context, home, gotKey string, plain bool) (func(), error) {
				if gotKey != key || plain {
					return nil, store.ErrBotConflict
				}
				unlock, err := nativeAgentDeliveryLock(ctx, home, gotKey, plain)
				if err != nil {
					return nil, err
				}
				locks++
				if drift {
					moved = git("commit-tree", git("rev-parse", i.TargetOID+"^{tree}"), "-p", i.TargetOID, "-m", "external target movement")
					git("update-ref", i.TargetRef, moved, i.TargetOID)
				}
				return func() { unlocks++; unlock() }, nil
			},
		})
	}
	host := newHost(log)
	db := agentMergeStore{log: log}
	queue := autowork.NewMergeQueue(db, host)
	run := func() (autowork.DeliveryEntry, int64) {
		t.Helper()
		if ran, err := queue.RunNext(ctx, i.ProjectID); !ran || err != nil {
			t.Fatalf("run merge queue: %v %v", ran, err)
		}
		view, err := db.ReadMergeQueue(ctx, i.ProjectID)
		if err != nil || len(view.Entries) != 1 {
			t.Fatalf("read merge queue: %+v %v", view, err)
		}
		return view.Entries[0], view.Version
	}
	before := git("reflog", "show", "--format=%H", i.TargetRef)
	blocked, version := run()
	live, err := log.Store.BotRework(ctx, i.TaskID, i.IntentSeq)
	if err != nil || live.State != store.BotReworkAwaitingApproval || blocked.State != autowork.MergeBlocked || blocked.BlockedCode != "review_required" ||
		blocked.RetryReviewAfter != 0 || blocked.ManualReviewAfter != 0 || blocked.ExpectedTargetOID != i.TargetOID || blocked.ReviewSeq <= i.Version ||
		reviewer.calls != 1 || locks != 0 || git("reflog", "show", "--format=%H", i.TargetRef) != before {
		t.Fatalf("rework was not held for fresh exact owner approval: %+v %+v %v reviews=%d locks=%d", live, blocked, err, reviewer.calls, locks)
	}
	a := store.ManualMergeApproval{ID: "fresh-owner", TaskID: i.TaskID, ProjectID: i.ProjectID, Revision: i.NextRev, PolicyRev: blocked.PolicyVersion,
		TargetRef: blocked.TargetRef, TargetOID: blocked.ExpectedTargetOID, CandidateOID: blocked.CandidateOID, CandidateTreeOID: blocked.CandidateTreeOID, At: time.Now().UnixMilli()}
	for _, bad := range []struct {
		label  string
		change func(*store.ManualMergeApproval)
	}{
		{"old revision", func(a *store.ManualMergeApproval) { a.Revision, a.CandidateOID = i.SourceRev, i.SourceOID }},
		{"old candidate", func(a *store.ManualMergeApproval) { a.CandidateOID = i.SourceOID }},
		{"drifted tree", func(a *store.ManualMergeApproval) { a.CandidateTreeOID = git("rev-parse", i.SourceOID+"^{tree}") }},
		{"drifted target", func(a *store.ManualMergeApproval) { a.TargetOID = i.SourceOID }},
		{"stale policy", func(a *store.ManualMergeApproval) { a.PolicyRev++ }},
	} {
		stale := a
		stale.ID = "stale-owner"
		bad.change(&stale)
		reject(bad.label, func(w *store.Writer) error { return w.RecordManualMergeApproval(stale) })
	}
	write(func(w *store.Writer) error {
		pin, err := (agentDeliveryViews{}).ManualMerge(ctx, w, i.TaskID)
		if err != nil {
			return err
		}
		pin.Approval.ID, pin.Approval.At = a.ID, a.At
		if pin.Approval != a || pin.QueueVersion != version || pin.RuntimeEpoch != i.RuntimeEpoch {
			return fmt.Errorf("owner preview did not bind the fresh review: %+v", pin)
		}
		if err := w.RecordManualMergeApproval(pin.Approval); err != nil {
			return err
		}
		duplicate := a
		duplicate.ID = "duplicate-owner"
		if err := w.RecordManualMergeApproval(duplicate); !errors.Is(err, store.ErrBotConflict) {
			return fmt.Errorf("duplicate approval with a new ID: %v", err)
		}
		_, err = w.EnqueueManualMerge(store.ManualMergeIntent{ID: a.ID, ProjectID: i.ProjectID, TaskID: i.TaskID, Revision: i.NextRev, RuntimeEpoch: pin.RuntimeEpoch}, pin.QueueVersion)
		return err
	})
	if mode == "spent-before-git" || mode == "git-before-receipt" {
		assertReworkWritebackRecovery(t, log, i, a, home, before, git, newHost, host, mode == "git-before-receipt")
		if locks != 2 || unlocks != 2 || reviewer.calls != 2 {
			t.Fatalf("expected one physical lock for writeback and one for recovery, without another review: locks=%d/%d reviews=%d", locks, unlocks, reviewer.calls)
		}
		return
	}
	reviewer.reject = mode == "rerun-independent-review-rejects"
	settled, _ := run()
	wantLocks := 1
	if reviewer.reject {
		wantLocks = 0
	}
	if locks != wantLocks || unlocks != wantLocks || reviewer.calls != 2 {
		t.Fatalf("rerun did not review and take the physical lock once: reviews=%d locks=%d/%d", reviewer.calls, locks, unlocks)
	}
	wantConsumption := fmt.Sprintf("%s:%d", i.TaskID, i.NextRev)
	if reviewer.reject {
		if settled.State != autowork.MergeBlocked || settled.BlockedCode != "review_failed" || git("reflog", "show", "--format=%H", i.TargetRef) != before {
			t.Fatalf("owner approval bypassed a negative independent review: %+v", settled)
		}
		wantConsumption = ""
	} else if drift {
		if settled.State != autowork.MergeBlocked || settled.BlockedCode != "target_moved" || git("rev-parse", i.TargetRef) != moved ||
			git("reflog", "show", "--format=%H", i.TargetRef) != moved+"\n"+before {
			t.Fatalf("target drift did not fence writeback: %+v", settled)
		}
		wantConsumption = ""
	} else {
		if settled.State != autowork.MergeApplied || settled.ReviewSeq <= blocked.ReviewSeq || git("show", "HEAD:result.txt") != "updated candidate" ||
			git("rev-parse", "HEAD^{tree}") != a.CandidateTreeOID || git("reflog", "show", "--format=%H", i.TargetRef) != settled.ExpectedResultOID+"\n"+before {
			t.Fatalf("approved result was not applied exactly once: %+v", settled)
		}
		if obs, err := host.ObserveDelivery(ctx, settled); err != nil || !obs.Applied {
			t.Fatalf("target observation: %+v %v", obs, err)
		}
	}
	write(func(w *store.Writer) error {
		got, err := w.ManualMergeApproval(a.ID)
		if err != nil || got.ConsumedBy != wantConsumption || got.ReviewSeq != blocked.ReviewSeq {
			return fmt.Errorf("approval disposition: %+v %w", got, err)
		}
		var count int
		if err := w.Tx().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id=? AND type=?`, i.TaskID, event.BotAgentMergeApprovalUsed).Scan(&count); err != nil || (count == 1) != (wantConsumption != "") || count > 1 {
			return fmt.Errorf("approval consumption count: %d %w", count, err)
		}
		return nil
	})
	if wantConsumption != "" {
		reject("consume twice", func(w *store.Writer) error { return w.ConsumeManualMergeApproval(a.ID, wantConsumption) })
	}
	if ran, err := queue.RunNext(ctx, i.ProjectID); ran || err != nil || locks != wantLocks {
		t.Fatalf("writeback became runnable again: %v %v locks=%d", ran, err, locks)
	}
	if reviewer.reject {
		// G still retries this exact candidate, not a third execution/revision.
		write(func(w *store.Writer) error {
			_, err := w.RetryDeliveryReview(i.TaskID, i.NextRev, settled.CandidateOID, settled.Version)
			return err
		})
		reviewer.reject = false
		retried, _ := run()
		// The fixture has no Guest verification runner. The prior source
		// artifact must not satisfy G's requirement for fresh verification.
		if retried.State != autowork.MergeBlocked || retried.BlockedCode != "verify_unproven" || retried.Revision != settled.Revision ||
			retried.CandidateOID != settled.CandidateOID || retried.RetryReviewAfter <= settled.Version || retried.ReviewSeq != 0 ||
			locks != 1 || unlocks != 1 || reviewer.calls != 2 || git("reflog", "show", "--format=%H", i.TargetRef) != before {
			t.Fatalf("same-revision retry did not stop at fresh verification: %+v reviews=%d locks=%d/%d", retried, reviewer.calls, locks, unlocks)
		}
	}

}
