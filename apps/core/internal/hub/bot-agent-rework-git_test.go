package hub

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// The authenticated fixture submits an owner instruction bound to the exact
// candidate. There is intentionally no product endpoint, tool, or NL parser.
func submitTestReworkOwner(w *store.Writer, r store.BotReworkRequest, c store.MergeCandidate, conv store.Conversation) (store.BotReworkIntent, error) {
	pin := fmt.Sprintf("%s/%d/%d/%s/%s", c.TaskID, c.Revision, c.Version, c.CandidateOID, r.TargetOID)
	seq, _, err := w.AppendBotMessage(event.New(event.MessageUser, event.ActorUser, conv.ThreadID, event.MessagePayload{MessageID: "rework-owner", Content: r.Instruction}),
		event.BotMessageRoutedPayload{ConversationID: conv.ID, MessageID: "rework-owner", From: "user", Origin: "user", Kind: "chat", About: []event.BotObject{{Type: "rework_candidate", ID: pin}}, Routes: []event.BotRoute{{Recipient: "bot:" + conv.BotID, Authority: "instruction"}}})
	if err != nil {
		return store.BotReworkIntent{}, err
	}
	msg, err := w.ResolveMessage(conv.ID, "rework-owner")
	if err != nil || msg.Legacy || msg.From != "user" || msg.Origin != "user" || msg.OriginalMessageID != "" || msg.BotKind != "chat" ||
		msg.Content != r.Instruction || len(msg.About) != 1 || msg.About[0] != (event.BotObject{Type: "rework_candidate", ID: pin}) ||
		conv.BotID != r.LeadBotID || r.SourceRev != c.Revision || r.SourceVersion != c.Version {
		return store.BotReworkIntent{}, errors.Join(store.ErrBotConflict, err)
	}
	lead, err := w.Bot(conv.BotID)
	if err != nil || lead.Kind != "lead" || lead.ProjectID != c.ProjectID {
		return store.BotReworkIntent{}, errors.Join(store.ErrBotConflict, err)
	}
	const operation = "fixture_same_task_rework"
	turn := event.BotTurnStartedPayload{ConversationID: conv.ID, BotID: lead.ID, TurnNo: 1, Mode: "chat", Inputs: json.RawMessage(`["rework-owner"]`), InputSeq: seq, PermVersion: lead.PermVersion, BindingVersion: "fixture"}
	if _, err := w.Append(event.New(event.BotTurnStarted, event.ActorSystem, conv.ThreadID, turn)); err != nil {
		return store.BotReworkIntent{}, err
	}
	step := event.BotTurnStepPayload{ConversationID: conv.ID, TurnNo: turn.TurnNo, Tool: operation, ArgsHash: fmt.Sprintf("%x", sha256.Sum256([]byte(pin+"\x00"+msg.Content))), State: "intended"}
	if _, err := w.Append(event.New(event.BotTurnStep, event.ActorSystem, conv.ThreadID, step)); err != nil {
		return store.BotReworkIntent{}, err
	}
	live, err := w.ActiveBotTurn(lead.ID)
	if err != nil || live.InputSeq != seq || live.ConversationID != conv.ID || live.PermVersion != lead.PermVersion {
		return store.BotReworkIntent{}, errors.Join(store.ErrBotConflict, err)
	}
	saved, err := w.BotTurnStep(conv.ID, live.TurnNo, step.Ordinal)
	if err != nil || saved.State != "intended" || saved.Tool != operation || saved.ArgsHash != step.ArgsHash {
		return store.BotReworkIntent{}, errors.Join(store.ErrBotConflict, err)
	}
	r.SourceSeq, r.Instruction, r.TurnNo, r.ToolStepKey, r.RequestHash = seq, msg.Content, live.TurnNo, fmt.Sprintf("%s:%d:%d", conv.ID, live.TurnNo, step.Ordinal), saved.ArgsHash
	i, fresh, err := w.AcceptBotRework(r, time.Now().UnixMilli())
	if err != nil || !fresh {
		return store.BotReworkIntent{}, errors.Join(store.ErrBotConflict, err)
	}
	step.State, step.EffectRef = "committed", fmt.Sprintf("rework:%d", i.IntentSeq)
	_, err = w.Append(event.New(event.BotTurnStep, event.ActorSystem, conv.ThreadID, step))
	return i, err
}

type gitReworkScript struct {
	fakeRework
	log     *eventlog.Log
	lost    bool
	stage   func()
	produce func()
}

func (s *gitReworkScript) Prepare(ctx context.Context, c agentReworkClaim) (agentReworkPreparation, error) {
	s.stage()
	return s.fakeRework.Prepare(ctx, c)
}

func (s *gitReworkScript) Load(_ context.Context, c agentReworkClaim, prep agentReworkPreparation) (agentReworkSession, error) {
	s.loads++
	return gitReworkSession{fakeReworkSession: fakeReworkSession{f: &s.fakeRework, c: c, prep: prep}, script: s}, nil
}

type gitReworkSession struct {
	fakeReworkSession
	script *gitReworkScript
}

func (s gitReworkSession) Prompt(ctx context.Context, key, text string) (agentReworkDrain, error) {
	s.script.sends++
	if key != fmt.Sprintf("rework:%d", s.c.IntentSeq) || text != s.c.Instruction || s.script.lost {
		return agentReworkDrain{}, errReworkPromptUnknown
	}
	s.script.produce()
	_, err := s.script.log.Write(ctx, func(w *store.Writer) error {
		p, err := w.AgentPromptByKey(s.c.AgentID, key)
		if err != nil {
			return err
		}
		return w.CompleteProcessedAgentPrompt(p)
	})
	if err != nil {
		return agentReworkDrain{}, err
	}
	p, err := s.script.log.Store.AgentPromptByKey(ctx, s.c.AgentID, key)
	return agentReworkDrain{IntentSeq: s.c.IntentSeq, Epoch: s.c.Epoch, Incarnation: s.c.Incarnation, DrainSeq: p.Version,
		AgentID: s.c.AgentID, SessionID: s.c.SessionID, LeaseID: s.c.LeaseID}, err
}

func writeScriptedReworkArtifact(t *testing.T, home, name, role, lease, point, text string, epoch int64) string {
	t.Helper()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	manifest := localrun.Report{Version: 1, RunID: "fixture", Changes: []localrun.Change{{
		Path: "result.txt", Operation: "added", After: digest, AfterFile: "change-0001-after",
	}}}
	write := func(dir, file string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body := func(v any) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	artifact := filepath.Join(home, "auto-results", name)
	manifestBytes := body(manifest)
	write(artifact, "manifest.json", manifestBytes)
	write(artifact, "change-0001-after", []byte(text))
	receipts := filepath.Join(home, "agent-runs", fmt.Sprintf("agent-%d-%s", epoch, role))
	write(receipts, "artifact-transfer.json", body(agentArtifactTransfer{Name: name, TaskID: "task", AgentID: "agent", LeaseID: lease, RuntimeEpoch: epoch, Incarnation: 1, Digest: point}))
	write(receipts, "copy-checkpoint.json", body(agentCheckpointReceipt{ManifestDigest: point, Paths: []string{"result.txt"}}))
	write(receipts, "copy-result.json", body(guestwork.Result{Directory: name, Changes: 1}))
	return fmt.Sprintf("%x", sha256.Sum256(manifestBytes))
}

func TestAgentReworkGitScriptedSettlement(t *testing.T) {
	for _, mode := range []string{"applied", "unchanged", "conflict", "unknown-prompt", "no-exit"} {
		t.Run(mode, func(t *testing.T) { testAgentReworkGitScriptedSettlement(t, mode, nil) })
	}
}

type gitReworkAfterSettlement func(dir, home string) (physicalKey string, finish func(*eventlog.Log, store.BotReworkIntent))

func testAgentReworkGitScriptedSettlement(t *testing.T, mode string, after gitReworkAfterSettlement) {
	t.Helper()
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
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
	git("init", "-qb", "main")
	git("config", "user.name", "Rework fixture")
	git("config", "user.email", "rework@example.invalid")
	git("commit", "--allow-empty", "-qm", "target")
	base := git("rev-parse", "HEAD")
	candidate := func(text string) (oid, tree string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "result.txt"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "result.txt")
		tree = git("write-tree")
		return git("commit-tree", tree, "-p", base, "-m", text), tree
	}
	oldOID, oldTree := candidate("original candidate")
	const ref = "refs/heads/sous/task"
	const archive = "refs/sous/fixture-retained"
	git("update-ref", ref, oldOID)
	var staged, newOID, newTree, newManifest string
	home := t.TempDir()
	db := filepath.Join(home, "rework.db")
	cfg := autowork.Config{Home: home}
	oldManifest := writeScriptedReworkArtifact(t, home, "sous-result-aaaaaaaaaaaa", "launch", "old-lease", "old-checkpoint", "original candidate", 1)
	newCheckpoint := strings.Repeat("c", 64)
	var st *store.Store
	var log *eventlog.Log
	open := func() {
		t.Helper()
		var err error
		st, err = store.Open(db)
		if err != nil {
			t.Fatal(err)
		}
		log = eventlog.New(st, event.NewBus())
	}
	write := func(fn func(*store.Writer) error) {
		t.Helper()
		if _, err := log.Write(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	enable := func(w *store.Writer) error {
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		return w.EnableBotAgents()
	}
	open()
	defer func() { _ = st.Close() }()
	var physicalKey string
	var finish func(*eventlog.Log, store.BotReworkIntent)
	if after != nil {
		physicalKey, finish = after(dir, home)
	}
	claim, intent := seedAgentReworkSource(t, log, store.MergeCandidate{SourceBaseOID: base, CandidateOID: oldOID, SourceTreeOID: oldTree, ManifestDigest: oldManifest}, base, physicalKey, submitTestReworkOwner)
	ledger := storeAgentReworkLedger{log: log, authorize: func(_ context.Context, w *store.Writer, i store.BotReworkIntent, _ botchat.Stage) (autowork.ReworkJobAuthority, error) {
		digest, err := w.CheckBotReworkAuthority(i, time.Now().UnixMilli())
		if err != nil || digest == ([32]byte{}) {
			return autowork.ReworkJobAuthority{}, errors.Join(store.ErrBotConflict, err)
		}
		a, err := w.Agent(i.AgentID)
		return autowork.ReworkJobAuthority{AgentJobAuthority: autowork.AgentJobAuthority{Directory: dir, Identity: claim.DirectoryIdentity, Epoch: claim.DirectoryEpoch, ExpiresAt: claim.Deadline, Agent: a}, ScopeDigest: claim.ScopeDigest}, err
	}}
	script := &gitReworkScript{log: log, lost: mode == "unknown-prompt", stage: func() {
		git("update-ref", archive, oldOID)
		staged = filepath.Join(t.TempDir(), "stage")
		git("worktree", "add", "--quiet", "--detach", staged, oldOID)
	}, produce: func() {
		if err := os.WriteFile(filepath.Join(staged, "result.txt"), []byte("updated candidate"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("-C", staged, "add", "result.txt")
		newTree = git("-C", staged, "write-tree")
		work, err := os.ReadFile(filepath.Join(staged, "result.txt"))
		if err != nil {
			t.Fatal(err)
		}
		newManifest = writeScriptedReworkArtifact(t, home, "sous-result-bbbbbbbbbbbb", "rework", claim.LeaseID, newCheckpoint, string(work), claim.Epoch)
		newOID = git("commit-tree", newTree, "-p", base, "-m", "updated candidate")
	}}
	qualify := func(c autowork.ReworkCombination) bool { return c == claim.Combination }
	reopen := func() {
		t.Helper()
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		open()
		write(enable)
		ledger.log, script.log = log, log
	}
	err = runAgentRework(ctx, claim, ledger, script, qualify)
	if mode == "unknown-prompt" {
		if !errors.Is(err, errReworkPromptUnknown) {
			t.Fatalf("unknown prompt: %v", err)
		}
		reopen()
		if err := runAgentRework(ctx, claim, ledger, script, qualify); !errors.Is(err, errReworkPromptUnknown) || script.prepares != 1 || script.loads != 1 || script.sends != 1 {
			t.Fatalf("unknown prompt repeated work: %v, calls=%d/%d/%d", err, script.prepares, script.loads, script.sends)
		}
		if _, err := st.MergeBranchIntent(ctx, intent.TaskID, intent.NextRev); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unknown prompt created candidate: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	e := autowork.DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: intent.TaskID, ProjectID: intent.ProjectID, CopyID: intent.CopyID,
		Revision: intent.NextRev, RuntimeEpoch: intent.RuntimeEpoch, SourceBaseOID: base, BranchRef: ref, TargetRef: intent.TargetRef,
		CandidateOID: newOID, SourceTreeOID: newTree, ManifestDigest: newManifest, State: "branch_intended"}}
	point := store.Checkpoint{CopyID: intent.CopyID, RuntimeEpoch: intent.RuntimeEpoch, CandidateRev: intent.NextRev,
		ManifestDigest: newCheckpoint, Paths: []string{"result.txt"}, ObservedAt: time.Now().UnixMilli()}
	exit := autowork.AgentDrainEvidence{ID: fmt.Sprintf("vm-fence:%s:%d:%s", claim.AgentID, claim.Epoch, claim.LeaseID), TaskID: intent.TaskID,
		AgentID: claim.AgentID, LeaseID: claim.LeaseID, RuntimeEpoch: claim.Epoch, SessionIncarnation: claim.Incarnation, Source: "vm"}
	if mode == "no-exit" {
		for _, bad := range []autowork.AgentDrainEvidence{{}, {ID: exit.ID, TaskID: exit.TaskID, AgentID: exit.AgentID, LeaseID: exit.LeaseID, RuntimeEpoch: claim.PreviousEpoch, SessionIncarnation: exit.SessionIncarnation, Source: "vm"}} {
			if _, err := ledger.sealAgentReworkCandidate(ctx, claim, e, point, bad); !errors.Is(err, store.ErrBotConflict) {
				t.Fatalf("sealed without matching host exit: %v", err)
			}
		}
		if got, err := st.BotRework(ctx, intent.TaskID, intent.IntentSeq); err != nil || got.State != store.BotReworkRunning {
			t.Fatalf("ACP terminal advanced publication: %+v %v", got, err)
		}
		if _, err := st.MergeBranchIntent(ctx, intent.TaskID, intent.NextRev); !errors.Is(err, store.ErrNotFound) || git("rev-parse", ref) != oldOID {
			t.Fatalf("undrained attempt changed candidate: %v", err)
		}
		write(func(w *store.Writer) error {
			lease, err := w.ResourceLease(claim.LeaseID)
			if err != nil || lease.State != "active" {
				return fmt.Errorf("host exit was inferred: %v %v", lease.State, err)
			}
			return nil
		})
		return
	}
	pending, err := ledger.sealAgentReworkCandidate(ctx, claim, e, point, exit)
	if err != nil {
		t.Fatal(err)
	}
	e.MergeCandidate, err = st.MergeBranchIntent(ctx, pending.TaskID, pending.NextRev)
	if err != nil {
		t.Fatal(err)
	}
	verifyArtifacts := func(i store.BotReworkIntent) {
		t.Helper()
		host := agentCandidateHost{queue: &agentLaunchQueue{log: log, service: autowork.New(log, cfg), runner: agentRunner{cfg: cfg}}}
		if _, err := host.checkGitReworkArtifacts(ctx, e, i); err != nil {
			t.Fatalf("artifact/fence verification: %v", err)
		}
	}
	verifyArtifacts(pending)
	var reserved store.BotReworkIntent
	write(func(w *store.Writer) error {
		var err error
		reserved, err = w.ReserveBotReworkBranchAttempt(pending, e.Version, time.Now().UnixMilli())
		return err
	})
	// Test injection of the crash boundary: real CAS, no writer receipt. The
	// production host additionally checks physical lock and artifact receipts.
	wantOID := oldOID
	switch mode {
	case "applied":
		if err := autowork.PublishGitCandidate(ctx, dir, e, oldOID); err != nil {
			t.Fatal(err)
		}
		wantOID = newOID
	case "conflict":
		thirdOID := git("commit-tree", oldTree, "-p", base, "-m", "third-party commit")
		git("update-ref", ref, thirdOID, oldOID)
		wantOID = thirdOID
	}
	reopen()
	fromDisk, err := st.BotRework(ctx, reserved.TaskID, reserved.IntentSeq)
	if err != nil || fromDisk != reserved {
		t.Fatalf("reopen did not recover the exact attempted publication: %+v %v", fromDisk, err)
	}
	e.MergeCandidate, err = st.MergeBranchIntent(ctx, fromDisk.TaskID, fromDisk.NextRev)
	if err != nil || e.Version != fromDisk.BranchIntentSeq {
		t.Fatalf("reopen did not recover the exact branch intent: %+v %v", e, err)
	}
	write(func(w *store.Writer) error {
		if _, err := w.MergePublishEvidence(fromDisk.TaskID, fromDisk.NextRev, e.Version); !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("crash fixture already has a receipt: %v", err)
		}
		return nil
	})
	verifyArtifacts(fromDisk)
	obs, err := autowork.ObserveGitBranchIntent(ctx, dir, e.MergeCandidate, fromDisk.SourceOID)
	if err != nil || obs.Outcome != mode {
		t.Fatalf("observe %s: %+v %v", mode, obs, err)
	}
	write(func(w *store.Writer) error {
		return settleGitReworkObservation(w, fromDisk, obs, time.Now().UnixMilli())
	})
	if _, err := log.Write(ctx, func(w *store.Writer) error {
		return settleGitReworkObservation(w, reserved, obs, time.Now().UnixMilli())
	}); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("replayed observation: %v", err)
	}
	write(func(w *store.Writer) error {
		live, err := w.BotRework(reserved.TaskID, reserved.IntentSeq)
		if err != nil {
			return err
		}
		c, err := w.MergeCandidate(live.TaskID, live.NextRev)
		if err != nil {
			return err
		}
		proof, err := w.MergePublishEvidence(live.TaskID, live.NextRev, e.Version)
		if mode == "applied" {
			if live.State != store.BotReworkReviewPending || c.State != "queued" || proof.ObservedResultOID != newOID || err != nil {
				return fmt.Errorf("applied publication not queued: %v %v %+v %v", live.State, c.State, proof, err)
			}
			var receipts int
			if err := w.Tx().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id=? AND type=? AND json_extract(payload,'$.CandidateRev')=?`,
				live.TaskID, event.BotAgentPublishSeen, live.NextRev).Scan(&receipts); err != nil || receipts != 1 {
				return fmt.Errorf("publication receipt count: %d (%v)", receipts, err)
			}
		} else if live.State != store.BotReworkBlocked || c.State != "branch_intended" || !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("non-applied publication advanced: %v %v %v", live.State, c.State, err)
		}
		return nil
	})
	if got := git("rev-parse", ref); got != wantOID || git("rev-parse", "refs/heads/main") != base || git("rev-parse", archive) != oldOID {
		t.Fatalf("observation wrote Git refs: candidate=%s want=%s", got, wantOID)
	}
	if finish != nil {
		git("reset", "--hard", base) // discard the fixture's initial staged source bytes
		finish(log, fromDisk)
	}
}
