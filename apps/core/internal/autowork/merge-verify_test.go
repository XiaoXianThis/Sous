package autowork

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const fixtureVerifyCommand = "test -f other.txt && grep -qx fixed a.txt"

func mergeVerificationFixture(t *testing.T, verify string) (*mergeAuthorityFixture, DeliveryEntry, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the workstation identity fixture uses a POSIX runner")
	}
	f := newMergeAuthorityFixture(t, true)
	f.entry.PhysicalKey = strings.Repeat("f", 64)
	e := f.candidate("fixed\n")
	f.write(func(w *store.Writer) error {
		j, err := p3WorkInWriter(f.ctx, w, e.TaskID)
		if err != nil {
			return err
		}
		if err := f.bindDeliveryAgent(w, j, e); err != nil {
			return err
		}
		a, err := w.Agent(fixtureDeliveryAgent)
		if err != nil {
			return err
		}
		a.State = "ended"
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		_, err = w.Tx().Exec(`UPDATE auto_work SET verify=? WHERE id=?`, verify, e.TaskID)
		return err
	})
	if err := os.WriteFile(filepath.Join(f.dir, "other.txt"), []byte("new baseline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.dir, "add", "other.txt")
	gitT(t, f.dir, "commit", "-qm", "advance target")
	f.finishForReview(e)
	f.write(func(w *store.Writer) error {
		l, err := w.CopyLease(e.CopyID)
		if err != nil {
			return err
		}
		l.State = "retained"
		return w.PutCopyLease(l, l.Version)
	})
	f.s.Model = func() (Model, bool) {
		return Model{ID: "review-fixture", Provider: &verdict{text: `{"merge":true,"confidence":"high","reason":"passed"}`}}, true
	}
	if err := f.s.saveSettings(f.ctx, HelperSettings{AutoMerge: true}); err != nil {
		t.Fatal(err)
	}
	return f, e, strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD"))
}

func makeVerificationHost(f *mergeAuthorityFixture, run func(context.Context, AgentVerifyRequest) (localrun.AgentVerifyReceipt, error)) *storeMergeHost {
	return &storeMergeHost{bridge: f.bridge, opts: StoreMergeHostOptions{
		RuntimeHome:  f.home,
		LockDelivery: func(context.Context, string, string, bool) (func(), error) { return func() {}, nil },
		Artifacts:    func(context.Context, DeliveryEntry) (guestwork.Result, error) { return f.artifact, nil },
		RunVerify:    run,
	}}
}

func currentMergeEntry(t *testing.T, db MergeQueueStore, e DeliveryEntry) DeliveryEntry {
	t.Helper()
	v, err := db.ReadMergeQueue(t.Context(), e.ProjectID)
	if err != nil || len(v.Entries) != 1 {
		t.Fatalf("queue = %+v, %v", v, err)
	}
	return v.Entries[0]
}

func requireVerifyBlock(t *testing.T, f *mergeAuthorityFixture, e DeliveryEntry, code, target string) {
	t.Helper()
	if e.State != MergeBlocked || e.BlockedCode != code || e.ExpectedResultOID != "" || e.CandidateTreeOID != "" ||
		strings.TrimSpace(gitT(t, f.dir, "rev-parse", e.TargetRef)) != target || gitT(t, f.dir, "show", "HEAD:a.txt") != "broken\n" {
		t.Fatalf("verification did not fail closed: %+v", e)
	}
	rows, err := f.st.BotTodos(f.ctx, "blocked_change", f.turn.Policy.BotID, 10)
	if err != nil || len(rows) != 1 || rows[0].MessageID == "" || rows[0].SourceID != e.TaskID || rows[0].MergeTodo == nil || rows[0].MergeTodo.Code != code || rows[0].MergeTodo.Reason != code {
		t.Fatalf("lead's needs_user notice = %+v, %v", rows, err)
	}
}

func TestMergeVerificationChecksExactTreeAndPolicy(t *testing.T) {
	for _, outcome := range []string{"pass", "no-policy", "exit-failed", "wrong-tree", "policy-changed", "wrong-command", "wrong-timeout", "unproven"} {
		t.Run(outcome, func(t *testing.T) {
			command := fixtureVerifyCommand
			if outcome == "no-policy" {
				command = ""
			}
			f, e, target := mergeVerificationFixture(t, command)
			policy := verificationPolicy(command, f.turn.Policy.PermVersion)
			calls := 0
			h := makeVerificationHost(f, func(ctx context.Context, req AgentVerifyRequest) (localrun.AgentVerifyReceipt, error) {
				calls++
				if req.TreeOID == e.SourceTreeOID || req.TargetOID != target || req.PhysicalKey != e.PhysicalKey || req.TaskID != e.TaskID {
					t.Fatalf("wrong verification request: %+v", req)
				}
				if f.s.verifications != 1 {
					t.Fatalf("verification owns %d machine slots", f.s.verifications)
				}
				if got := gitT(t, f.dir, "show", req.TreeOID+":a.txt"); got != "fixed\n" || gitT(t, f.dir, "show", req.TreeOID+":other.txt") != "new baseline\n" {
					t.Fatal("verification was not given the prospective tree")
				}
				receipt := localrun.AgentVerifyReceipt{Binding: policy.Binding(req.TreeOID)}
				switch outcome {
				case "pass":
					db := filepath.Join(t.TempDir(), "hub.db")
					if _, err := f.st.DB().ExecContext(ctx, "VACUUM INTO ?", db); err != nil {
						t.Fatal(err)
					}
					_, live, err := ReadAgentVerifyPolicy(ctx, db, req)
					if err != nil || live != policy {
						t.Fatalf("runner did not derive stored policy: %+v, %v", live, err)
					}
					wrong := req
					wrong.TreeOID = strings.Repeat("e", 40)
					if _, _, err := ReadAgentVerifyPolicy(ctx, db, wrong); !errors.Is(err, localrun.ErrAgentVerifyUnproven) {
						t.Fatalf("runner allowed a tree outside the persisted intent: %v", err)
					}
				case "exit-failed":
					receipt.ExitCode = 7
				case "wrong-tree":
					receipt.Binding.TreeOID = e.SourceTreeOID
				case "policy-changed":
					f.write(func(w *store.Writer) error {
						_, err := w.Tx().Exec(`UPDATE bots SET perm_version=perm_version+1 WHERE id=?`, f.turn.Policy.BotID)
						return err
					})
				case "wrong-command":
					receipt.Binding.CommandSHA256 = strings.Repeat("0", 64)
				case "wrong-timeout":
					receipt.Binding.TimeoutMillis++
				case "unproven":
					return localrun.AgentVerifyReceipt{}, localrun.ErrAgentVerifyUnproven
				}
				return receipt, nil
			})
			db := storeMergeQueueFixture{f}
			q := NewMergeQueue(db, h)
			if ran, err := q.RunNext(f.ctx, e.ProjectID); err != nil || !ran {
				t.Fatalf("delivery run = %v, %v", ran, err)
			}
			got := currentMergeEntry(t, db, e)
			if outcome == "pass" || outcome == "no-policy" {
				want := 1
				if outcome == "no-policy" {
					want = 0
				}
				if calls != want || got.State != MergeApplied || got.ExpectedTargetOID != target || gitT(t, f.dir, "show", "HEAD:a.txt") != "fixed\n" {
					t.Fatalf("verified merge not applied: calls=%d, %+v", calls, got)
				}
				return
			}
			code := "verify_unproven"
			if outcome == "exit-failed" {
				code = "verify_failed"
			}
			if calls != 1 {
				t.Fatalf("ran verification %d times", calls)
			}
			requireVerifyBlock(t, f, got, code, target)
			if ran, err := q.RunNext(f.ctx, e.ProjectID); err != nil || ran || calls != 1 {
				t.Fatalf("verification retried after blocking: %v %v", ran, err)
			}
		})
	}
}

func TestAgentVerificationRunnerRequiresReceiptOrFences(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture uses the host shell")
	}
	for _, mode := range []string{"complete", "no-exit", "process-lost", "unfenced"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, false)
			f.s.cfg.RuntimeHome = filepath.Join(f.home, "runtime")
			f.s.cfg.Runner = filepath.Join(f.home, "verify-runner")
			request := AgentVerifyRequest{TaskID: "task", ProjectID: "proj", Revision: 1, Version: 2,
				PhysicalKey: strings.Repeat("c", 64), TargetOID: strings.Repeat("a", 40), TreeOID: strings.Repeat("b", 40)}
			want := localrun.AgentVerifyReceipt{Binding: verificationPolicy(fixtureVerifyCommand, 3).Binding(request.TreeOID)}
			body, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "no-exit" {
				body = []byte(strings.Replace(string(body), `,"exit_code":0`, "", 1))
			}
			run := `printf '%s\n' '` + string(body) + `'`
			if mode == "process-lost" || mode == "unfenced" {
				run = "exit 23"
			}
			fence := ": >fenced"
			if mode == "unfenced" {
				fence = "exit 1"
			}
			script := `#!/bin/sh
set -eu
case "$1" in
agent-verify)
    for arg in "$@"; do
        case "$arg" in --verify|--timeout|--source) exit 13 ;; esac
    done
    ` + run + ` ;;
agent-verify-fence) ` + fence + ` ;;
*) exit 77 ;;
esac
`
			if err := os.WriteFile(f.s.cfg.Runner, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			got, err := f.s.AgentVerificationRunner(filepath.Join(f.home, "hub.db"))(t.Context(), request)
			_, fenced := os.Stat(filepath.Join(f.home, "fenced"))
			switch mode {
			case "complete":
				if err != nil || got != want || !errors.Is(fenced, os.ErrNotExist) {
					t.Fatalf("runner receipt = %+v, %v; unexpected fence = %v", got, err, fenced)
				}
			case "unfenced":
				if !errors.Is(err, ErrAgentVerificationDrainUnproven) {
					t.Fatalf("uncertain drain did not retain the machine slot: %v", err)
				}
			default:
				if !errors.Is(err, localrun.ErrAgentVerifyUnproven) || errors.Is(err, ErrAgentVerificationDrainUnproven) || fenced != nil {
					t.Fatalf("missing result did not verify the fence: %v, %v", err, fenced)
				}
			}
		})
	}
}

var errBeforeMergeAcknowledged = errors.New("fixture lost power before settling merge")

type unacknowledgedMerge struct{ storeMergeQueueFixture }

func (f unacknowledgedMerge) WriteMergeQueue(ctx context.Context, project string, version int64, change DeliveryQueueChange) (int64, error) {
	if len(change.Entries) == 1 && change.Entries[0].State == MergeApplied {
		return 0, errBeforeMergeAcknowledged
	}
	return f.storeMergeQueueFixture.WriteMergeQueue(ctx, project, version, change)
}

func TestMergeVerificationRecoveryDoesNotReplayWriteback(t *testing.T) {
	f, e, _ := mergeVerificationFixture(t, fixtureVerifyCommand)
	policy := verificationPolicy(fixtureVerifyCommand, f.turn.Policy.PermVersion)
	calls := 0
	h := makeVerificationHost(f, func(_ context.Context, r AgentVerifyRequest) (localrun.AgentVerifyReceipt, error) {
		calls++
		return localrun.AgentVerifyReceipt{Binding: policy.Binding(r.TreeOID)}, nil
	})
	db := storeMergeQueueFixture{f}
	q := NewMergeQueue(unacknowledgedMerge{db}, h)
	if ran, err := q.RunNext(f.ctx, e.ProjectID); !ran || !errors.Is(err, errBeforeMergeAcknowledged) {
		t.Fatalf("did not interrupt after write-back: %v %v", ran, err)
	}
	before := gitT(t, f.dir, "rev-parse", "HEAD")
	if got := currentMergeEntry(t, db, e); got.State != MergeApplying || gitT(t, f.dir, "show", "HEAD:a.txt") != "fixed\n" {
		t.Fatalf("write-back was not already applied: %+v", got)
	}
	recovery := NewMergeQueue(db, h)
	if err := recovery.RecoverProject(f.ctx, e.ProjectID); err != nil {
		t.Fatal(err)
	}
	if ran, err := recovery.RunNext(f.ctx, e.ProjectID); ran || err != nil || calls != 1 || gitT(t, f.dir, "rev-parse", "HEAD") != before {
		t.Fatalf("recovery replayed a settled effect: ran=%v calls=%d err=%v", ran, calls, err)
	}
	if got := currentMergeEntry(t, db, e); got.State != MergeApplied {
		t.Fatalf("recovery did not observe the bound write-back: %+v", got)
	}
}

func TestMergeVerificationRecoveryRetriesAnInterruptedCheckOnce(t *testing.T) {
	f, e, target := mergeVerificationFixture(t, fixtureVerifyCommand)
	calls := 0
	h := makeVerificationHost(f, func(context.Context, AgentVerifyRequest) (localrun.AgentVerifyReceipt, error) {
		calls++
		return localrun.AgentVerifyReceipt{}, errBeforeMergeAcknowledged
	})
	db := storeMergeQueueFixture{f}
	for i := range 2 {
		e = currentMergeEntry(t, db, e)
		e.State = MergeReviewing
		e = f.project(e, nil, nil)
		p, err := h.PreflightDelivery(f.ctx, e)
		if err != nil {
			t.Fatal(err)
		}
		// Lose the outcome before the queue records the blocked transition.
		if err := h.verifyDelivery(f.ctx, e, p); !errors.Is(err, errBeforeMergeAcknowledged) {
			t.Fatalf("interrupted check %d: %v", i, err)
		}
		if err := NewMergeQueue(db, h).RecoverProject(f.ctx, e.ProjectID); err != nil {
			t.Fatal(err)
		}
		got := currentMergeEntry(t, db, e)
		if i == 0 && got.State != MergeQueued {
			t.Fatalf("first unobserved check did not get a retry: %+v", got)
		}
		if i == 1 {
			requireVerifyBlock(t, f, got, "verify_unproven", target)
		}
	}
	if calls != 2 {
		t.Fatalf("ran %d checks, want two", calls)
	}
}
