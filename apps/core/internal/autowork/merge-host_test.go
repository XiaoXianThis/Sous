package autowork

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const fixtureDeliveryAgent = "publish-agent"

func (f *mergeAuthorityFixture) bindDeliveryAgent(w *store.Writer, j job, e DeliveryEntry) error {
	l, err := w.CopyLease(e.CopyID)
	if err != nil {
		return err
	}
	l.AgentID = fixtureDeliveryAgent
	if err := w.PutCopyLease(l, l.Version); err != nil {
		return err
	}
	const thread, conversation = "publish-thread", "publish-conversation"
	if _, err := w.Append(event.New(event.ThreadCreated, event.ActorSystem, thread, event.ThreadCreatedPayload{Kind: event.KindBotAgent, ProjectID: e.ProjectID})); err != nil {
		return err
	}
	if _, err := w.Append(event.New(event.BotConversationPut, event.ActorSystem, thread, event.BotConversationPutPayload{
		ConversationID: conversation, BotID: j.Bot, Kind: "agent", ParentID: f.turn.ConversationID,
		SubjectID: e.TaskID, Members: []string{"user", "bot:" + j.Bot, "agent:" + fixtureDeliveryAgent},
	})); err != nil {
		return err
	}
	return w.PutAgent(store.AgentRef{ID: fixtureDeliveryAgent, TaskID: e.TaskID, BotID: j.Bot, ProjectID: e.ProjectID,
		DelegationID: j.Delegation, ConversationID: conversation, HelperID: j.Helper, AdapterVersion: "adapter-v1", Pool: f.lease.Pool,
		CopyID: e.CopyID, RuntimeEpoch: e.RuntimeEpoch, State: "ready", ACPSessionID: "publish-acp", SessionIncarnation: 1}, 0)
}

func TestPublishAgentGitCandidateRequiresRetainedDoneIntent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the workstation identity fixture uses a POSIX runner")
	}
	f := newMergeAuthorityFixture(t, true)
	f.entry.PhysicalKey = digestHex([]byte("git:1:2:3:4"))
	dir, err := filepath.EvalSymlinks(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	e := f.candidateIntent("retained result\n")
	f.write(func(w *store.Writer) error {
		if _, err := w.Tx().Exec(`UPDATE auto_work_grants SET directory=? WHERE project_id=?`, dir, e.ProjectID); err != nil {
			return err
		}
		j, err := p3WorkInWriter(f.ctx, w, e.TaskID)
		if err != nil {
			return err
		}
		if err := f.s.persistWorkState(f.ctx, w, j, StateRunning, "fixture executing", nil, false); err != nil {
			return err
		}
		return f.bindDeliveryAgent(w, j, e)
	})
	locked := false
	opts := StoreMergeHostOptions{RuntimeHome: f.home, LockDelivery: func(_ context.Context, home, key string, plain bool) (func(), error) {
		if locked || home != f.home || key != e.PhysicalKey || plain {
			t.Fatal("publication did not take the Git project lock")
		}
		locked = true
		return func() { locked = false }, nil
	}}
	publish := func(e DeliveryEntry) error { return f.bridge.PublishAgentGitCandidate(f.ctx, e, opts) }
	if err := publish(e); !errors.Is(err, botchat.ErrDenied) || ObserveGitCandidate(f.ctx, dir, e) || locked {
		t.Fatalf("published while the task was still running: %v", err)
	}
	f.write(func(w *store.Writer) error {
		l, err := w.ResourceLease(f.lease.ID)
		if err != nil {
			return err
		}
		if err := f.s.FinishAgentWork(f.ctx, w, l, e, &f.artifact); err != nil {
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
		if err := w.ReleaseResourceLease(store.LeaseRelease{LeaseID: l.ID, RuntimeEpoch: l.RuntimeEpoch, Kind: "exited", EvidenceID: "fixture-drained"}); err != nil {
			return err
		}
		copy, err := w.CopyLease(e.CopyID)
		if err != nil {
			return err
		}
		copy.State = "retained"
		return w.PutCopyLease(copy, copy.Version)
	})
	wrong := e
	wrong.SourceCheckpointSeq++
	if err := publish(wrong); !errors.Is(err, botchat.ErrDenied) || ObserveGitCandidate(f.ctx, dir, e) || locked {
		t.Fatalf("published from a mismatched checkpoint: %v", err)
	}
	setIdentity := func(id string) {
		f.write(func(w *store.Writer) error {
			_, err := w.Tx().Exec(`UPDATE auto_work_grants SET identity=? WHERE project_id=?`, id, e.ProjectID)
			return err
		})
	}
	setIdentity("4:3:2:1")
	if err := publish(e); err == nil || ObserveGitCandidate(f.ctx, dir, e) || locked {
		t.Fatalf("published despite a changed directory identity: %v", err)
	}
	setIdentity("1:2:3:4")
	if err := publish(e); err != nil || !ObserveGitCandidate(f.ctx, dir, e) || locked {
		t.Fatalf("could not publish the retained, verified candidate: %v", err)
	}
	if err := publish(e); err == nil {
		t.Fatal("published the same initial ref twice")
	}
	if tip := strings.TrimSpace(gitT(t, dir, "rev-parse", e.TargetRef)); tip != e.SourceBaseOID || gitT(t, dir, "status", "--porcelain") != "" {
		t.Fatal("branch publication changed the original ref, index or worktree")
	}
}

func TestAgentResultReadyFrameAndReadFollowCommittedTransfer(t *testing.T) {
	f := newMergeAuthorityFixture(t, false)
	e := f.candidateIntent("transferred result\n")
	f.write(func(w *store.Writer) error {
		j, err := p3WorkInWriter(f.ctx, w, e.TaskID)
		if err != nil {
			return err
		}
		if err := f.s.persistWorkState(f.ctx, w, j, StateRunning, "fixture executing", nil, false); err != nil {
			return err
		}
		return f.bindDeliveryAgent(w, j, e)
	})
	stashed := filepath.Join(f.home, "auto-results", f.artifact.Directory)
	pending := filepath.Join(t.TempDir(), f.artifact.Directory)
	if err := os.Rename(stashed, pending); err != nil {
		t.Fatal(err)
	}
	const summary = "Summary from the ACP turn"
	f.artifact.TranscriptTail = summary
	result := f.artifact
	result.TranscriptTail = "" // The native copy receipt has no ACP transcript.
	calls := 0
	f.bridge.options.ResolveAgentResult = func(_ context.Context, p DeliveryEntry) (guestwork.Result, error) {
		calls++
		if p.TaskID != e.TaskID || p.ProjectID != e.ProjectID || p.Revision != e.Revision || p.CopyID != e.CopyID || p.SourceCheckpointSeq != e.SourceCheckpointSeq {
			t.Fatalf("result lookup passed an unbound candidate: %+v", p)
		}
		return result, nil
	}
	mux := http.NewServeMux()
	f.s.Routes(mux, func(pattern string, handler http.HandlerFunc) { mux.HandleFunc(pattern, handler) })
	get := func(suffix string) *httptest.ResponseRecorder {
		t.Helper()
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+e.TaskID+"/auto-work"+suffix, nil))
		return res
	}
	if res := get("/files/0"); res.Code != http.StatusNotFound || calls != 0 {
		t.Fatalf("opened a result before committed transfer: %d, calls=%d", res.Code, calls)
	}
	if err := os.Rename(pending, stashed); err != nil {
		t.Fatal(err)
	}
	evs, err := f.s.log.Write(f.ctx, func(w *store.Writer) error {
		l, err := w.ResourceLease(f.lease.ID)
		if err != nil {
			return err
		}
		return f.s.FinishAgentWork(f.ctx, w, l, e, &f.artifact)
	})
	if err != nil {
		t.Fatal(err)
	}
	frames := 0
	for _, ev := range evs {
		if ev.Type != event.BotTeamChanged {
			continue
		}
		var frame event.BotTeamChangedPayload
		if err := ev.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.Reason == "artifact_ready" && frame.TaskID == e.TaskID && frame.BotID == f.turn.Policy.BotID {
			frames++
			if strings.Contains(string(ev.Payload), f.artifact.Directory) {
				t.Fatal("result notification leaked a host artifact location")
			}
		}
	}
	if frames != 1 || calls != 0 {
		t.Fatalf("result completion notified %d times, resolved %d times inside writer", frames, calls)
	}
	if res := get(""); res.Code != http.StatusOK || strings.Contains(res.Body.String(), summary) ||
		!strings.Contains(res.Body.String(), `"path":"a.txt"`) || strings.Contains(res.Body.String(), f.artifact.Directory) {
		t.Fatalf("result metadata did not refresh safely: %d %s", res.Code, res.Body)
	}
	if res := get("/files/0"); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "transferred result") {
		t.Fatalf("result preview did not follow transfer: %d %s", res.Code, res.Body)
	}
	if path, err := f.s.ResultDirectory(f.ctx, e.TaskID); err != nil || path != stashed {
		t.Fatalf("native result lookup = %q, %v", path, err)
	}
	result.Changes++
	if res := get(""); res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), `"code":"evidence_incomplete"`) {
		t.Fatalf("mismatched transfer did not return typed evidence error: %d %s", res.Code, res.Body)
	}
	if res := get("/files/0"); res.Code != http.StatusNotFound {
		t.Fatalf("mismatched transfer served files: %d", res.Code)
	}
}

type storeMergeQueueFixture struct{ *mergeAuthorityFixture }

func (f storeMergeQueueFixture) ReadMergeQueue(ctx context.Context, project string) (out DeliveryQueueView, err error) {
	_, err = f.s.log.Write(ctx, func(w *store.Writer) error {
		q, err := w.MergeQueue(project)
		if err != nil {
			return err
		}
		out, err = DeliveryQueueFromStore(q, w.CopyLease)
		if err != nil {
			return err
		}
		for i := range out.Entries {
			e := &out.Entries[i]
			intent, err := w.LatestManualMergeIntent(e.TaskID, e.Revision)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			a, err := w.ManualMergeApproval(intent.ID)
			if err != nil {
				return err
			}
			e.ManualApprovalID, e.ManualApprovalTargetOID, e.ManualApprovalTreeOID = a.ID, a.TargetOID, a.CandidateTreeOID
		}
		return nil
	})
	return out, err
}

func (f storeMergeQueueFixture) ReplayDeliveryOrder(ctx context.Context, step DeliveryOrderStep) (OrderDeliveryResult, bool, error) {
	r, found, err := f.st.ReplayMergeOrder(ctx, StoreMergeOrderStep(step))
	return OrderDeliveryResult(r), found, err
}

func (f storeMergeQueueFixture) WriteMergeQueue(ctx context.Context, project string, version int64, change DeliveryQueueChange) (out int64, err error) {
	_, err = f.s.log.Write(ctx, func(w *store.Writer) error {
		out, err = WriteDeliveryProjection(w, project, version, change, nil)
		return err
	})
	return out, err
}

func (f *mergeAuthorityFixture) testManualStoreQueue(h DeliveryBackend, e DeliveryEntry, targetChange string) {
	f.t.Helper()
	f.finishForReview(e)
	db := storeMergeQueueFixture{f}
	q := NewMergeQueue(db, h)
	run := func() DeliveryEntry {
		f.t.Helper()
		if ran, err := q.RunNext(f.ctx, e.ProjectID); !ran || err != nil {
			f.t.Fatalf("queue run = %v, %v", ran, err)
		}
		view, err := db.ReadMergeQueue(f.ctx, e.ProjectID)
		if err != nil || len(view.Entries) != 1 {
			f.t.Fatalf("queue snapshot = %+v, %v", view, err)
		}
		return view.Entries[0]
	}
	blocked := run()
	if blocked.State != MergeBlocked || blocked.BlockedCode != "review_required" || blocked.ExpectedTargetOID != e.SourceBaseOID ||
		blocked.CandidateTreeOID != e.SourceTreeOID || blocked.ExpectedResultOID != "" || blocked.ReviewSeq <= 0 {
		f.t.Fatalf("review did not persist exactly the approvable preview: %+v", blocked)
	}
	a := f.recordApproval(blocked)
	queued := f.enqueueApproval(blocked, a)
	if targetChange != "manual" {
		gitT(f.t, f.dir, "commit", "--allow-empty", "-qm", "move target after owner enqueue")
		target := strings.TrimSpace(gitT(f.t, f.dir, "rev-parse", e.TargetRef))
		if targetChange == "manual-preflight-moved" {
			gitT(f.t, f.dir, "checkout", "--detach", "-q", target)
			if _, err := h.PreflightDelivery(f.ctx, queued); !errors.Is(err, ErrDeliveryMoved) {
				f.t.Fatalf("preflight did not reject the moved checkout: %v", err)
			}
		} else {
			p := f.prepare(queued)
			if p.TargetOID == a.TargetOID || p.ResultTreeOID != a.CandidateTreeOID {
				f.t.Fatal("fixture must move only the target pin")
			}
		}
		got := run()
		if got.State != MergeBlocked || got.BlockedCode != "target_moved" || got.ExpectedTargetOID != "" || got.ExpectedResultOID != "" || got.CandidateTreeOID != "" {
			f.t.Fatalf("stale approval did not settle without approval pins: %+v", got)
		}
		rows, err := f.st.BotTodos(f.ctx, "blocked_change", f.turn.Policy.BotID, 10)
		if err != nil || len(rows) != 1 || rows[0].SourceID != e.TaskID || rows[0].MessageID == "" || rows[0].MergeTodo == nil ||
			rows[0].MergeTodo.Code != "target_moved" || rows[0].MergeTodo.Reason != "ref_moved" {
			f.t.Fatalf("stale approval did not reach the lead's merge todo: %+v, %v", rows, err)
		}
		if ran, err := q.RunNext(f.ctx, e.ProjectID); ran || err != nil {
			f.t.Fatalf("stale approval remained runnable: ran=%v, %v", ran, err)
		}
		if tip := strings.TrimSpace(gitT(f.t, f.dir, "rev-parse", e.TargetRef)); tip != target ||
			gitT(f.t, f.dir, "show", "HEAD:a.txt") != "broken\n" || gitT(f.t, f.dir, "status", "--porcelain") != "" {
			f.t.Fatal("stale approval changed the host checkout")
		}
		f.write(func(w *store.Writer) error {
			stored, err := w.ManualMergeApproval(a.ID)
			if err == nil && stored != a {
				f.t.Fatalf("stale approval was changed or consumed: %+v", stored)
			}
			return err
		})
		return
	}
	merged := run()
	if merged.State != MergeApplied || merged.ExpectedTargetOID != a.TargetOID || merged.CandidateTreeOID != a.CandidateTreeOID {
		f.t.Fatalf("queue did not apply the approved pins: %+v", merged)
	}
	if obs, err := h.ObserveDelivery(f.ctx, merged); err != nil || !obs.Applied {
		f.t.Fatalf("could not observe applied result: %+v %v", obs, err)
	}
	f.write(func(w *store.Writer) error {
		used, err := w.ManualMergeApproval(a.ID)
		a.ConsumedBy = e.TaskID + ":1"
		if err == nil && used != a {
			f.t.Fatalf("approval not consumed exactly: %+v", used)
		}
		return err
	})
}

func TestStoreMergeQueueDisablesAutoMergeIntoReview(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the workstation identity fixture uses a POSIX runner")
	}
	f := newMergeAuthorityFixture(t, true)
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
		return w.PutAgent(a, a.Version)
	})
	f.finishForReview(e)
	const hold = "Do not merge; wait for owner approval."
	f.write(func(w *store.Writer) error {
		_, err := w.Tx().Exec(`UPDATE auto_work SET verify='go test ./...', acceptance=?, bot_policy=json_set(bot_policy,'$.AutoMerge',json('false')) WHERE id=?`, hold, e.TaskID)
		return err
	})
	v := &verdict{text: `{"merge":true,"confidence":"high","reason":"passed"}`}
	f.s.Model = func() (Model, bool) { return Model{ID: "review-fixture", Provider: v}, true }
	if err := f.s.saveSettings(f.ctx, HelperSettings{AutoMerge: false}); err != nil {
		t.Fatal(err)
	}
	locked := false
	h := NewStoreMergeHost(f.bridge, StoreMergeHostOptions{
		RuntimeHome: f.home,
		LockDelivery: func(_ context.Context, home, key string, plain bool) (func(), error) {
			if home != f.home || key != e.PhysicalKey || plain || locked {
				t.Fatalf("unexpected lock before manual review: home=%q key=%q plain=%v locked=%v", home, key, plain, locked)
			}
			locked = true
			return func() { locked = false }, nil
		},
		Artifacts: func(_ context.Context, got DeliveryEntry) (guestwork.Result, error) {
			if got.TaskID != e.TaskID || got.Revision != e.Revision || got.ManifestDigest != e.ManifestDigest {
				t.Fatal("requested the wrong artifact")
			}
			return f.artifact, nil
		},
	})
	q := NewMergeQueue(storeMergeQueueFixture{f}, h)
	if ran, err := q.RunNext(f.ctx, e.ProjectID); !ran || err != nil {
		t.Fatalf("queue run = %v, %v", ran, err)
	}
	view, err := (storeMergeQueueFixture{f}).ReadMergeQueue(f.ctx, e.ProjectID)
	if err != nil || len(view.Entries) != 1 {
		t.Fatalf("queue view = %+v, %v", view, err)
	}
	got := view.Entries[0]
	if got.State != MergeBlocked || got.BlockedCode != "review_required" || got.ExpectedTargetOID == "" || got.CandidateTreeOID == "" ||
		got.ExpectedResultOID != "" || got.ReviewSeq <= 0 || locked || strings.TrimSpace(gitT(f.t, f.dir, "rev-parse", e.TargetRef)) != e.SourceBaseOID {
		t.Fatalf("disabled auto merge did not retain a fresh approval preview: %+v", got)
	}
	if len(v.got) != 1 {
		t.Fatalf("independent review requests before the manual gate = %d", len(v.got))
	}
	req := v.got[0]
	prompt := req.Messages[0].PlainText()
	if !strings.Contains(req.System, "technical verdict, not permission to merge") || !strings.Contains(prompt, hold) ||
		!strings.HasPrefix(prompt, `Trusted verification for this exact tree: "go test ./..." exited 0.`) {
		t.Fatalf("wrong independent review input: %s\n%s", req.System, prompt)
	}
	f.write(func(w *store.Writer) error {
		c, err := w.MergeCandidate(e.TaskID, e.Revision)
		if err != nil {
			return err
		}
		if c.State != "blocked" || c.BlockedCode != "review_required" || c.ExpectedTargetOID == "" || c.CandidateTreeOID == "" || c.ExpectedResultOID != "" {
			t.Fatalf("persisted candidate did not retain approval pins: %+v", c)
		}
		return nil
	})
}

func TestStoreMergeHostRoutesRealAuthority(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the workstation identity fixture uses a POSIX runner")
	}
	for _, kind := range []string{"automatic", "manual", "manual-target-moved", "manual-preflight-moved", "plain", "synthesized-tree", "forged-review", "fenced-at-apply"} {
		t.Run(kind, func(t *testing.T) {
			manual := strings.HasPrefix(kind, "manual")
			f := newMergeAuthorityFixture(t, kind != "plain")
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
				return w.PutAgent(a, a.Version)
			})
			if kind == "synthesized-tree" {
				f.write(func(w *store.Writer) error {
					_, err := w.Tx().Exec(`UPDATE auto_work SET verify='true' WHERE id=?`, e.TaskID)
					return err
				})
				if err := os.WriteFile(filepath.Join(f.dir, "other.txt"), []byte("new baseline\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitT(t, f.dir, "add", "other.txt")
				gitT(t, f.dir, "commit", "-qm", "advance original")
			}
			v := &verdict{text: `{"merge":true,"confidence":"high","reason":"passed"}`}
			if manual || kind == "forged-review" {
				v.text = `{"merge":false,"confidence":"high","reason":"manual review suggested"}`
			}
			f.s.Model = func() (Model, bool) { return Model{ID: "review-fixture", Provider: v}, true }
			if err := f.s.saveSettings(f.ctx, HelperSettings{AutoMerge: !manual}); err != nil {
				t.Fatal(err)
			}
			locked := false
			h := NewStoreMergeHost(f.bridge, StoreMergeHostOptions{
				RuntimeHome: f.home,
				LockDelivery: func(_ context.Context, home, key string, plain bool) (func(), error) {
					if home != f.home || key != e.PhysicalKey || plain != (kind == "plain") || locked {
						t.Fatal("incorrect physical lock inputs")
					}
					locked = true
					return func() { locked = false }, nil
				},
				Artifacts: func(_ context.Context, got DeliveryEntry) (guestwork.Result, error) {
					if got.TaskID != e.TaskID || got.Revision != e.Revision || got.ManifestDigest != e.ManifestDigest {
						t.Fatal("requested the wrong artifact")
					}
					return f.artifact, nil
				},
				BackupDir: func(_ context.Context, _ DeliveryEntry) (string, error) {
					if kind != "plain" {
						t.Fatal("Git delivery unexpectedly requested a backup directory")
					}
					return filepath.Join(f.home, "plain-backup"), nil
				},
			})
			if kind == "automatic" {
				plain := e
				plain.TargetRef, plain.SourceBaseOID, plain.CandidateOID, plain.SourceTreeOID, plain.BranchRef = "", "", "", "", ""
				if _, err := h.PreflightDelivery(f.ctx, plain); !errors.Is(err, botchat.ErrDenied) {
					t.Fatalf("Git copy entered plain delivery with its pins stripped: %v", err)
				}
			}
			if manual {
				f.testManualStoreQueue(h, e, kind)
				if locked {
					t.Fatal("manual queue retained the physical lock")
				}
				return
			}
			e = f.startReview(e)
			p, err := h.PreflightDelivery(f.ctx, e)
			if err != nil {
				t.Fatal(err)
			}
			review, err := h.ReviewDelivery(f.ctx, e, p)
			if kind == "synthesized-tree" {
				if !errors.Is(err, localrun.ErrAgentVerifyUnproven) || p.ResultTreeOID == e.SourceTreeOID || len(v.got) != 0 {
					t.Fatalf("source-tree receipt was accepted as exact synthesized-result proof: %+v, %v", review, err)
				}
				return
			}
			if err != nil || !review.HardGateOK || review.Seq <= e.Version || !review.Verified ||
				review.IndependentOK != (kind == "automatic" || kind == "plain" || kind == "fenced-at-apply") {
				t.Fatalf("review = %+v, error = %v", review, err)
			}
			if len(v.got) != 1 || strings.Contains(v.got[0].Messages[0].PlainText(), "Trusted verification for this exact tree:") {
				t.Fatal("artifact without a configured command must not claim command verification")
			}
			if kind == "automatic" && !strings.Contains(v.got[0].System, "without the user looking at it") {
				t.Fatal("an auto-merge eligible candidate must retain the automatic merge review question")
			}
			unlock, err := h.LockDelivery(f.ctx, e)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			e.State, e.ReviewSeq, e.PolicyVersion = MergeApplying, review.Seq, review.PolicyVersion
			e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID = p.TargetOID, p.ResultOID, p.ResultTreeOID
			e = f.project(e, nil, nil)
			if kind == "forged-review" {
				review.IndependentOK = true
			}
			if kind == "fenced-at-apply" {
				f.write(func(w *store.Writer) error {
					a, err := w.Agent(fixtureDeliveryAgent)
					if err != nil {
						return err
					}
					a.State = "blocked"
					return w.PutAgent(a, a.Version)
				})
			}
			calls := 0
			err = h.WithApplyAuthority(f.ctx, e, p, review, func() error {
				if !locked {
					t.Fatal("apply ran without the physical lock")
				}
				calls++
				return h.ApplyDelivery(f.ctx, e, p)
			})
			if kind == "forged-review" {
				if !errors.Is(err, ErrDeliveryTreeMismatch) || calls != 0 || strings.TrimSpace(gitT(t, f.dir, "rev-parse", e.TargetRef)) != p.TargetOID {
					t.Fatalf("changed review verdict reached apply: %d, %v", calls, err)
				}
				return
			}
			if kind == "fenced-at-apply" {
				if !errors.Is(err, botchat.ErrDenied) || calls != 0 || strings.TrimSpace(gitT(t, f.dir, "rev-parse", e.TargetRef)) != p.TargetOID {
					t.Fatalf("session blocked after review reached apply: %d, %v", calls, err)
				}
				return
			}
			if err != nil || calls != 1 {
				t.Fatalf("write-back calls = %d, error = %v", calls, err)
			}
			if obs, err := h.ObserveDelivery(f.ctx, e); err != nil || !obs.Applied {
				t.Fatalf("could not observe applied result: %+v %v", obs, err)
			}
		})
	}
}
