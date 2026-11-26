package autowork

import (
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentNoChangesCompletionRequiresHostEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, wantState, reason, kind, verify string
		mode                                            store.CopyMode
	}{
		{"unchanged writable", "base-manifest", StateDone, "执行结束，未改动文件。", "dev", "", store.CopySerialRW},
		{"mismatched writable", "other-manifest", StateBlocked, "unreported_changes", "dev", "", store.CopySerialRW},
		{"verified read only", "", StateDone, "验收命令通过，未改动文件。", "dev", "true", store.CopySharedRO},
		{"inconclusive review", "base-manifest", StateBlocked, store.BlockedWorkReviewDecision, "review", "", store.CopySerialRW},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgentStopFixtureWithMode(t, false, tc.mode)
			l := quotaFixtureClaim(f).Lease
			result := &guestwork.Result{Summary: "No changes"}
			drain := stopProof(AgentStopTarget{Agent: f.ref, Lease: l})
			f.write(func(w *store.Writer) error {
				if _, err := w.Tx().Exec(`UPDATE auto_work SET kind=?, verify=? WHERE id=?`, tc.kind, tc.verify, f.ref.TaskID); err != nil {
					return err
				}
				j, err := p3WorkInWriter(f.ctx, w, f.ref.TaskID)
				if err != nil {
					return err
				}
				return f.s.persistWorkState(f.ctx, w, j, StateRunning, "fixture running", nil, false)
			})
			f.write(func(w *store.Writer) error {
				var seq int64
				if tc.manifest != "" {
					var err error
					seq, err = w.RecordCheckpoint(store.Checkpoint{CopyID: f.copy.ID, RuntimeEpoch: f.copy.RuntimeEpoch, CandidateRev: f.copy.CandidateRev,
						ManifestDigest: tc.manifest, ObservedAt: time.Now().UnixMilli()})
					if err != nil {
						return err
					}
					if err := f.s.FinishAgentWorkNoChanges(f.ctx, w, l, result, AgentNoChangesEvidence{Drain: drain}); !errors.Is(err, store.ErrBotConflict) {
						t.Fatalf("writable task finished with no final checkpoint: %v", err)
					}
				}
				wrong := drain
				wrong.LeaseID = "another-lease"
				if err := f.s.FinishAgentWorkNoChanges(f.ctx, w, l, result, AgentNoChangesEvidence{CheckpointSeq: seq, Drain: wrong}); !errors.Is(err, store.ErrBotConflict) {
					t.Fatalf("task finished with foreign drain proof: %v", err)
				}
				wrong = drain
				wrong.SessionIncarnation++
				if err := f.s.FinishAgentWorkNoChanges(f.ctx, w, l, result, AgentNoChangesEvidence{CheckpointSeq: seq, Drain: wrong}); !errors.Is(err, store.ErrBotConflict) {
					t.Fatalf("task finished with drain proof for another incarnation: %v", err)
				}
				return f.s.FinishAgentWorkNoChanges(f.ctx, w, l, result, AgentNoChangesEvidence{CheckpointSeq: seq, Drain: drain})
			})
			j, err := f.s.job(f.ctx, f.ref.TaskID)
			if err != nil || j.State != tc.wantState || j.Reason != tc.reason {
				t.Fatalf("unexpected no-change conclusion: %+v %v", j, err)
			}
			if tc.wantState == StateBlocked {
				todos, err := f.st.BotTodos(f.ctx, "blocked_work", j.Bot, 10)
				if err != nil || len(todos) != 1 || todos[0].SourceID != j.ID || todos[0].ReasonCode != tc.reason {
					t.Fatalf("blocked work did not create a todo: %+v %v", todos, err)
				}
			}
			if live, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(live) != 0 {
				t.Fatalf("proved drain did not release active resources: %+v %v", live, err)
			}
			if a, err := f.st.Agent(f.ctx, f.ref.ID); err != nil || a.State != "ended" || !sameAgentSession(a, f.ref) {
				t.Fatalf("completion lost the session history: %+v %v", a, err)
			}
			if c, err := f.st.CopyLease(f.ctx, f.copy.ID); err != nil || c.ID != f.copy.ID || c.State == "deleted" {
				t.Fatalf("completion did not retain the copy: %+v %v", c, err)
			}
			var candidates int
			if err := f.st.DB().QueryRow(`SELECT COUNT(*) FROM bot_merge_entries WHERE task_id=?`, j.ID).Scan(&candidates); err != nil || candidates != 0 {
				t.Fatalf("no-change path invented a merge candidate: %d %v", candidates, err)
			}
		})
	}
}
