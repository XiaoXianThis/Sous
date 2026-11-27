package httpapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const testAgentID = "g2-agent"
const testTaskID = "g2-task"
const testChildID = "g2-child"
const testChildThread = "g2-child-thread"
const testPoolID = "g2-pool"
const testGrant = "g2-delegation"
const testWarningID = "g2-warning"

var testDigest = strings.Repeat("a", 64)

type p3Fixture struct {
	*env
	router          *botchat.Router
	main            store.Conversation
	agent           store.AgentRef
	clock           atomic.Int64
	legacy          atomic.Int64
	staleQueue      atomic.Bool
	liveMergePolicy atomic.Int64
}

func newP3Fixture(t *testing.T, path string, activate bool) *p3Fixture {
	t.Helper()
	return newP3FixtureWithRepo(t, path, activate, false)
}

func newP3FixtureWithRepo(t *testing.T, path string, activate, git bool) *p3Fixture {
	t.Helper()
	f := &p3Fixture{}
	f.clock.Store(time.Now().UnixMilli())
	f.env = botEnvWith(t, path, true, func(s *httpapi.Server, log *eventlog.Log) {
		f.router = &botchat.Router{Log: log, Now: func() time.Time { return time.UnixMilli(f.clock.Load()) }}
		f.router.Agents = &botchat.AgentMessaging{Ledger: botchat.NewAgentLedger,
			Authorize: func(_ context.Context, w *store.Writer, a store.AgentRef, _ botchat.AgentAction) (time.Time, error) {
				d, err := w.BotDelegation(a.DelegationID)
				if err == nil && d.State != "active" {
					err = botchat.ErrDenied
				}
				return time.UnixMilli(d.ExpiresAt), err
			},
			Modes: func(_ store.AgentRef, m store.DeliveryMode) bool {
				return m == store.DeliveryQueue || m == store.DeliveryInterrupt
			},
		}
		s.BotAgents = httpapi.BotAgentSources{Messages: f.router, Quota: f, Team: f, Warnings: f, Conversations: f, Merge: f}
	}, func(_ *http.ServeMux, protect func(string, http.HandlerFunc)) {
		for _, pattern := range []string{"GET /api/v1/auto-tasks/{id}", "POST /api/v1/auto-tasks/{id}/merge", "GET /api/v1/tasks/{id}/auto-work/log", "POST /api/v1/threads/{id}/dm"} {
			protect(pattern, func(w http.ResponseWriter, r *http.Request) {
				f.legacy.Add(1)
				w.WriteHeader(204)
			})
		}
	})
	f.main = mainBotConversation(t, f.env, "p-one")
	if !activate {
		return f
	}
	ctx := t.Context()
	root, err := f.router.PostUser(ctx, f.main.ID, botchat.UserMessage{ClientMessageID: "g2-root", Body: "work within src"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.log.Store.ResolveMessage(ctx, f.main.ID, root.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	f.agent = store.AgentRef{ID: testAgentID, TaskID: testTaskID, BotID: f.main.BotID, ProjectID: "p-one",
		ConversationID: testChildID, DelegationID: testGrant, HelperID: "codex", AdapterVersion: "test-v1",
		CopyID: "g2-copy", ACPSessionID: "internal-acp-secret", RuntimeEpoch: 1, SessionIncarnation: 1, State: "ready"}
	f.write(t, func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		created := event.New(event.TaskCreated, event.ActorSupervisor, f.main.ThreadID, event.TaskCreatedPayload{ProjectID: "p-one", Title: "G2 task", Kind: event.TaskKindCode, Status: event.TaskPlanned})
		created.TaskID = testTaskID
		ready, err := w.Append(created)
		if err != nil {
			return err
		}
		// AutoWork registration is older than P3's events. Only that fixture
		// row is seeded directly; all P3 facts use the production writer.
		if _, err := w.Tx().Exec(`INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,helper,title,created_at,updated_at)
			VALUES(?,?,?,'',?,'goal','verify','epoch','model','queued','codex','G2 task',?,?)`, testTaskID, "p-one", f.main.ThreadID, m.Seq, f.clock.Load(), f.clock.Load()); err != nil {
			return err
		}
		base := event.New(event.MessageAssistant, event.ActorSupervisor, f.main.ThreadID, event.MessagePayload{MessageID: "g2-brief", Content: "brief"})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{ConversationID: f.main.ID, MessageID: "g2-brief", From: "bot:" + f.main.BotID,
			Origin: "bot", Kind: "delegate", QuoteID: root.MessageID}); err != nil {
			return err
		}
		for _, ev := range []event.Event{
			event.New(event.BotDelegationPut, event.ActorSystem, f.main.ThreadID, event.BotDelegationPayload{DelegationID: testGrant, MessageID: "g2-brief",
				Issuer: "bot:" + f.main.BotID, Assignee: "helper:codex", BotID: f.main.BotID, ProjectID: "p-one", SourceKind: "user_grant", SourceSeq: m.Seq,
				Scope: json.RawMessage(`{"paths":["src"]}`), ExpiresAt: time.UnixMilli(f.clock.Load()).Add(time.Hour).UnixMilli(), Revision: 1, State: "active"}),
			event.New(event.BotAutoWorkAssigned, event.ActorSystem, f.main.ThreadID, event.BotAutoWorkAssignedPayload{TaskID: testTaskID, BotID: f.main.BotID,
				DelegationID: testGrant, Policy: json.RawMessage(`{"auto_merge":false}`)}),
			event.New(event.ThreadCreated, event.ActorSystem, testChildThread, event.ThreadCreatedPayload{Title: "G2 helper", Kind: event.KindBotAgent, ProjectID: "p-one"}),
			event.New(event.BotConversationPut, event.ActorSystem, testChildThread, event.BotConversationPutPayload{ConversationID: testChildID,
				BotID: f.main.BotID, Kind: "agent", ParentID: f.main.ID, SubjectID: testTaskID, Members: []string{"user", "bot:" + f.main.BotID, "agent:" + testAgentID}}),
		} {
			if _, err := w.Append(ev); err != nil {
				return err
			}
		}
		if err := w.MarkBotAgentWork(testTaskID); err != nil {
			return err
		}
		for _, id := range []string{testPoolID, "hidden-pool"} {
			if err := w.PutQuotaPool(store.PoolState{Binding: store.PoolBinding{PoolID: id, Source: store.PoolProvider, SourceRef: "private-credential-" + id, BindingRevision: 1},
				Label: "Fixture", Configured: 2, Effective: 2}, 0); err != nil {
				return err
			}
		}
		p, err := w.QuotaPool(testPoolID)
		if err != nil {
			return err
		}
		f.agent.Pool = p.Binding
		if err := w.AcquireResourceLease(store.ResourceLease{ID: "g2-lease", Kind: store.WorkExecution, TaskID: testTaskID, BotID: f.main.BotID,
			ProjectID: "p-one", Pool: p.Binding, RuntimeEpoch: 1}, store.ResourceLimits{MachineSlots: 2, BotMaxParallel: 2, PoolVersion: p.Version, Now: f.clock.Load()}); err != nil {
			return err
		}
		copy := store.CopyLease{ID: f.agent.CopyID, TaskID: testTaskID, AgentID: testAgentID, ProjectID: "p-one", PhysicalKey: "g2-worktree",
			DirectoryEpoch: "epoch", Mode: store.CopySerialRW, State: "active", BaseManifestDigest: "base", RuntimeEpoch: 1, CandidateRev: 1}
		if git {
			copy.Mode, copy.TargetRef, copy.SourceBaseOID = store.CopyIsolatedRW, "refs/heads/main", strings.Repeat("a", 40)
		}
		if err := w.PutCopyLease(copy, 0); err != nil {
			return err
		}
		if err := w.PutAgent(f.agent, 0); err != nil {
			return err
		}
		checkpoint, err := w.RecordCheckpoint(store.Checkpoint{CopyID: f.agent.CopyID, RuntimeEpoch: 1, CandidateRev: 1, ManifestDigest: testDigest,
			Paths: []string{"src/file.go"}, ObservedAt: f.clock.Load()})
		if err != nil {
			return err
		}
		candidate := store.MergeCandidate{TaskID: testTaskID, ProjectID: "p-one", CopyID: f.agent.CopyID, Revision: 1, RuntimeEpoch: 1,
			ManifestDigest: testDigest, ReadySeq: ready.Seq, SourceCheckpointSeq: checkpoint, State: "blocked"}
		if git {
			candidate.TargetRef, candidate.SourceBaseOID = copy.TargetRef, copy.SourceBaseOID
			candidate.BranchRef, candidate.State, candidate.ReadySeq = "refs/heads/sous/"+testTaskID, "branch_intended", 0
			candidate.CandidateOID, candidate.SourceTreeOID = strings.Repeat("b", 40), strings.Repeat("c", 40)
		}
		if err := w.PutMergeCandidate(candidate, 0); err != nil {
			return err
		}
		if git {
			c, err := w.MergeCandidate(testTaskID, 1)
			if err != nil {
				return err
			}
			if err := w.RecordPublishEvidence(store.PublishEvidence{TaskID: c.TaskID, CandidateRev: c.Revision, RuntimeEpoch: c.RuntimeEpoch,
				IntentSeq: c.Version, Kind: "branch", Outcome: "applied", ObservedResultOID: c.CandidateOID, ObservedResultTreeOID: c.SourceTreeOID,
				ManifestDigest: c.ManifestDigest, EvidenceID: "g2-branch", ObservedAt: f.clock.Load()}); err != nil {
				return err
			}
			c.State, c.ReadySeq = "queued", c.Version
			if err := w.PutMergeCandidate(c, c.Version); err != nil {
				return err
			}
		}
		if err := w.PutScopeWarning(store.ScopeWarning{ID: testWarningID, ProjectID: "p-one", TaskLo: testTaskID, TaskHi: testTaskID,
			Kind: "merge_conflict", Active: true, Paths: []string{"src/file.go"}, PathTotal: 1, PathDigest: testDigest}, 0); err != nil {
			return err
		}
		const queued = "g2-queued"
		created.ID, created.TaskID = "", queued
		if _, err := w.Append(created); err != nil {
			return err
		}
		if _, err := w.Tx().Exec(`INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,idx,goal,verify,epoch,model,state,helper,title,created_at,updated_at)
			VALUES(?,?,?,'',?,1,'goal','verify','epoch','model','queued','codex','Another task',?,?)`, queued, "p-one", f.main.ThreadID, m.Seq, f.clock.Load(), f.clock.Load()); err != nil {
			return err
		}
		const queuedGrant = "g2-queued-grant"
		base = event.New(event.MessageAssistant, event.ActorSupervisor, f.main.ThreadID, event.MessagePayload{MessageID: "g2-queued-brief", Content: "brief"})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{ConversationID: f.main.ID, MessageID: "g2-queued-brief", From: "bot:" + f.main.BotID,
			Origin: "bot", Kind: "delegate", QuoteID: root.MessageID}); err != nil {
			return err
		}
		if _, err := w.Append(event.New(event.BotDelegationPut, event.ActorSystem, f.main.ThreadID, event.BotDelegationPayload{DelegationID: queuedGrant,
			MessageID: "g2-queued-brief", Issuer: "bot:" + f.main.BotID, Assignee: "helper:codex", BotID: f.main.BotID, ProjectID: "p-one", SourceKind: "user_grant",
			SourceSeq: m.Seq, Scope: json.RawMessage(`{"paths":["src"]}`), ExpiresAt: time.UnixMilli(f.clock.Load()).Add(time.Hour).UnixMilli(), Revision: 1, State: "active"})); err != nil {
			return err
		}
		if _, err := w.Append(event.New(event.BotAutoWorkAssigned, event.ActorSystem, f.main.ThreadID, event.BotAutoWorkAssignedPayload{TaskID: queued, BotID: f.main.BotID,
			DelegationID: queuedGrant, Policy: json.RawMessage(`{"auto_merge":false}`)})); err != nil {
			return err
		}
		return w.MarkBotAgentWork(queued)
	})
	return f
}

func (f *p3Fixture) write(t *testing.T, fn func(*store.Writer) error) []event.Event {
	t.Helper()
	evs, err := f.log.Write(t.Context(), fn)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func (f *p3Fixture) QuotaPools(ctx context.Context, tx *sql.Tx) ([]httpapi.QuotaPoolView, error) {
	pools, err := autowork.ReadQuotaPoolViews(ctx, tx, func(_ context.Context, _ *sql.Tx, b store.PoolBinding) (bool, bool, error) {
		return b.PoolID != "hidden-pool", false, nil
	}, nil)
	out := make([]httpapi.QuotaPoolView, 0, len(pools))
	for _, p := range pools {
		out = append(out, httpapi.QuotaPoolView{ID: p.ID, Label: p.Label, Source: string(p.Source), ConfiguredLimit: p.ConfiguredLimit,
			EffectiveLimit: p.EffectiveLimit, ActiveLeases: p.ActiveLeases, WaitingCount: p.WaitingCount, State: p.State, RetryAt: p.RetryAt, ConfigVersion: p.ConfigVersion})
	}
	return out, err
}

func (f *p3Fixture) SetQuotaLimit(_ context.Context, w *store.Writer, id string, version int64, limit int) error {
	return autowork.WriteQuotaPoolLimit(w, id, version, limit)
}

func (f *p3Fixture) Team(ctx context.Context, tx *sql.Tx, botID string, finished bool) (httpapi.AgentTeamView, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM bot_work_leases WHERE bot_id=? AND state<>'released'`, botID).Scan(&n)
	view := httpapi.AgentTeamView{Machine: &httpapi.MachineView{ConfiguredSlots: 2, ActiveLeases: n}, RunningCount: n, MaxParallel: 2, WaitingCounts: map[string]int{"quota": 0}}
	if botID == f.main.BotID {
		view.Items = []httpapi.AgentTeamItem{{TaskID: testTaskID, AgentID: testAgentID, ConversationID: testChildID, State: "running", Phase: "idle",
			IdleSince: f.clock.Load(), UpdatedAt: f.clock.Load(), DeliveryModes: []string{"queue", "interrupt"}, DelegationID: testGrant}}
	}
	return view, err
}

func (f *p3Fixture) WorkWarnings(ctx context.Context, tx *sql.Tx, botID, projectID string, active bool, cursor httpapi.WarningPosition, limit int) ([]httpapi.WorkWarningView, error) {
	rows, err := tx.QueryContext(ctx, `SELECT w.id,w.kind,w.active,e.seq,e.ts FROM bot_scope_warnings w JOIN events e ON e.seq=json_extract(w.record,'$.Version')
		WHERE w.project_id=? AND (NOT ? OR w.active=1) AND (?='' OR e.ts<? OR e.ts=? AND w.id>?) ORDER BY e.ts DESC,w.id LIMIT ?`,
		projectID, active, cursor.ID, cursor.UpdatedAt, cursor.UpdatedAt, cursor.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []httpapi.WorkWarningView{}
	for rows.Next() {
		x := httpapi.WorkWarningView{ProjectID: projectID, Paths: []string{"src/file.go"}, PathCount: 1,
			Tasks: []httpapi.WorkWarningTask{{TaskID: testTaskID, AgentID: testAgentID, ConversationID: testChildID, Title: "G2 task"}}, State: "resolved"}
		var active bool
		if err := rows.Scan(&x.ID, &x.Kind, &active, &x.Revision, &x.UpdatedAt); err != nil {
			return nil, err
		}
		if active {
			x.State = "active"
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (f *p3Fixture) AgentConversation(_ context.Context, _ *sql.Tx, c store.Conversation) (*httpapi.AgentConversationView, error) {
	if c.ID != testChildID {
		return nil, nil
	}
	return &httpapi.AgentConversationView{ID: testAgentID, TaskID: testTaskID, State: "running", Phase: "idle", IdleSince: f.clock.Load(),
		DeliveryModes: []string{"queue", "interrupt"}, DefaultDelivery: "queue", CanStop: true, DelegationID: testGrant}, nil
}

func (f *p3Fixture) mergePolicyVersion() int64 { return max(1, f.liveMergePolicy.Load()) }

func (f *p3Fixture) TaskMerge(ctx context.Context, tx *sql.Tx, id string) (*httpapi.TaskMergeView, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT record FROM bot_merge_entries WHERE task_id=? ORDER BY candidate_rev DESC LIMIT 1`, id).Scan(&raw); err != nil {
		return nil, err
	}
	var c store.MergeCandidate
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	selection := &httpapi.MergeSelection{CandidateRev: c.Revision, ManifestDigest: c.ManifestDigest, ApprovalVersion: httpapi.MergeApprovalVersion(c, f.mergePolicyVersion())}
	if c.TargetRef != "" {
		selection.CandidateOID, selection.CandidateTreeOID, selection.TargetOID = c.CandidateOID, c.CandidateTreeOID, c.ExpectedTargetOID
		selection.ManifestDigest = ""
	}
	return &httpapi.TaskMergeView{State: c.State, CandidateRev: c.Revision, TargetBranch: strings.TrimPrefix(c.TargetRef, "refs/heads/"),
		BlockedCode: c.BlockedCode, Approval: selection}, nil
}

func (f *p3Fixture) ManualMerge(_ context.Context, w *store.Writer, id string) (httpapi.ManualMergeCandidate, error) {
	var m httpapi.ManualMergeCandidate
	c, err := w.MergeCandidate(id, 1)
	if err != nil {
		return m, err
	}
	q, err := w.MergeQueue(c.ProjectID)
	m.RuntimeEpoch, m.QueueVersion = c.RuntimeEpoch, q.Version
	if f.staleQueue.Load() {
		m.QueueVersion--
	}
	m.Approval = store.ManualMergeApproval{ProjectID: c.ProjectID, TaskID: c.TaskID, Revision: c.Revision, ManifestDigest: c.ManifestDigest, PolicyRev: f.mergePolicyVersion()}
	if c.TargetRef != "" {
		m.Approval.TargetRef, m.Approval.TargetOID = c.TargetRef, c.ExpectedTargetOID
		m.Approval.CandidateOID, m.Approval.CandidateTreeOID = c.CandidateOID, c.CandidateTreeOID
		m.Approval.ManifestDigest = ""
	}
	return m, err
}

func requireBotResponse(t *testing.T, e *env, method, path string, req any, code int, errCode string) {
	t.Helper()
	var out struct{ Error struct{ Code string } }
	if got := e.do(t, method, path, req, &out); got != code || out.Error.Code != errCode {
		t.Fatalf("%s %s: want %d %s, got %d %s", method, path, code, errCode, got, out.Error.Code)
	}
}

func TestP3HTTPQuotaTeamAndWarnings(t *testing.T) {
	f := newP3Fixture(t, ":memory:", true)
	const pools = "/api/v1/quota-pools"
	requireBotResponse(t, f.env, "GET", pools, nil, 401, "unauthorized")
	f.login(t)
	var quota struct {
		Pools   []httpapi.QuotaPoolView
		LastSeq int64 `json:"last_seq"`
	}
	if code := f.do(t, "GET", pools, nil, &quota); code != 200 || len(quota.Pools) != 1 || quota.Pools[0].State != "unavailable" || quota.Pools[0].ActiveLeases != 1 {
		t.Fatalf("quota: %d %+v", code, quota)
	}
	seq, _ := f.log.Store.LastSeq(t.Context())
	if quota.LastSeq != seq {
		t.Fatalf("pool watermark = %d, want %d", quota.LastSeq, seq)
	}
	var team httpapi.AgentTeamView
	if code := f.do(t, "GET", "/api/v1/bots/"+f.main.BotID+"/team", nil, &team); code != 200 || team.RunningCount != 1 || team.Machine.ActiveLeases != 1 ||
		len(team.Items) != 1 || team.Items[0].Phase != "idle" || team.Items[0].IdleSince == 0 || team.Items[0].DelegationID != testGrant {
		t.Fatalf("team: %d %+v", code, team)
	}
	requireBotResponse(t, f.env, "GET", "/api/v1/bots/missing/team", nil, 404, "not_found")
	for _, c := range []struct {
		id, err string
		v       int64
		limit   int
		status  int
	}{
		{testPoolID, "invalid", 1, 65, 400}, {testPoolID, "stale_version", 22, 5, 409},
		{"hidden-pool", "not_found", 1, 5, 404}, {"missing", "not_found", 1, 5, 404}, {testPoolID, "", 1, 1, 200},
	} {
		requireBotResponse(t, f.env, "PATCH", pools+"/"+c.id, map[string]any{"config_version": c.v, "configured_limit": c.limit}, c.status, c.err)
	}
	p, err := f.log.Store.QuotaPool(t.Context(), testPoolID)
	if err != nil || p.ConfigVersion != 2 || p.Configured != 1 || p.Effective != 1 || p.Binding.SourceRef != "private-credential-"+testPoolID {
		t.Fatalf("unexpected pool update: %+v %v", p, err)
	}
	f.write(t, func(w *store.Writer) error {
		return w.PutScopeWarning(store.ScopeWarning{ID: "second-warning", ProjectID: "p-one", TaskLo: "g2-queued", TaskHi: testTaskID,
			Kind: "declared_overlap", Active: true, Paths: []string{"src/file.go"}, PathTotal: 1}, 0)
	})
	path := "/api/v1/bots/" + f.main.BotID + "/work-warnings?active=1&limit=1"
	var warnings struct {
		Warnings []httpapi.WorkWarningView
		Next     string `json:"next_cursor"`
	}
	if code := f.do(t, "GET", path, nil, &warnings); code != 200 || len(warnings.Warnings) != 1 || warnings.Next == "" || warnings.Warnings[0].Tasks[0].ConversationID != testChildID {
		t.Fatalf("warnings: %d %+v", code, warnings)
	}
	first, next := warnings.Warnings[0].ID, warnings.Next
	if code := f.do(t, "GET", path+"&cursor="+url.QueryEscape(next), nil, &warnings); code != 200 || len(warnings.Warnings) != 1 || warnings.Warnings[0].ID == first {
		t.Fatalf("warning page two: %d %+v", code, warnings)
	}
	requireBotResponse(t, f.env, "GET", "/api/v1/bots/"+f.main.BotID+"/work-warnings?cursor="+url.QueryEscape(next), nil, 400, "invalid")
	requireBotResponse(t, f.env, "GET", "/api/v1/bots/sup/work-warnings", nil, 404, "not_found")
}

func TestP3HTTPAgentRouteVisibilityAskAndLegacyFence(t *testing.T) {
	f := newP3Fixture(t, ":memory:", true)
	f.login(t)
	path := "/api/v1/conversations/" + testChildID
	var detail struct {
		Conversation struct {
			ReadOnly bool `json:"read_only"`
			Agent    httpapi.AgentConversationView
		}
	}
	if code := f.do(t, "GET", path, nil, &detail); code != 200 || detail.Conversation.ReadOnly || detail.Conversation.Agent.ID != testAgentID {
		t.Fatalf("agent conversation: %d %+v", code, detail)
	}
	req := botchat.UserMessage{ClientMessageID: "g2-agent-post", Body: "message", To: "agent:" + testAgentID, Delivery: "queue"}
	foreign := mainBotConversation(t, f.env, "p-two")
	requireBotResponse(t, f.env, "POST", "/api/v1/conversations/"+foreign.ID+"/messages", req, 404, "not_found")
	var accepted botchat.PostedMessage
	if got := f.do(t, "POST", "/api/v1/conversations/"+f.main.ID+"/messages", req, &accepted); got != 202 || accepted.ConversationID != testChildID || accepted.ReceiptState != "sending" {
		t.Fatalf("agent post: %d %+v", got, accepted)
	}
	req.ClientMessageID, req.Delivery = "unsupported", "piggyback"
	requireBotResponse(t, f.env, "POST", path+"/messages", req, 422, "unsupported_delivery")
	req.ClientMessageID, req.Kind, req.Delivery = "wrong-steer", botchat.KindSteer, "queue"
	requireBotResponse(t, f.env, "POST", path+"/messages", req, 400, "invalid")
	req.DelegationID = "other-grant"
	requireBotResponse(t, f.env, "POST", path+"/messages", req, 404, "not_found")
	for _, prefix := range []string{"/api/v1/threads/", "/api/v1/device/threads/"} {
		requireBotResponse(t, f.env, "GET", prefix+testChildThread+"/messages", nil, 404, "not_found")
		requireBotResponse(t, f.env, "POST", prefix+testChildThread+"/messages", map[string]string{"content": "bypass"}, 409, "legacy_read_only")
	}
	requireBotResponse(t, f.env, "POST", "/api/v1/threads/unmanaged/dm", map[string]any{"content": "bypass", "to": map[string]string{"task_id": testTaskID}}, 409, "legacy_read_only")
	requireBotResponse(t, f.env, "GET", "/api/v1/tasks/"+testTaskID+"/auto-work/log", nil, 404, "not_found")
	if f.legacy.Load() != 0 {
		t.Fatal("P3 operation reached a legacy handler")
	}

	b := botchat.AgentBinding{AgentID: testAgentID, RuntimeEpoch: 1, SessionIncarnation: 1}
	p, _, err := f.router.PrepareAgentPrompt(t.Context(), b, "g2-prompt")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.router.ObserveAgentTurn(t.Context(), b, p.Intent.TurnNo, botchat.AgentTurnObservation{Accepted: true, EvidenceID: "g2-proof"}); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(2 * time.Second)
	ask := func(key, expire string) string {
		t.Helper()
		args := fmt.Sprintf(`{"request_id":%q,"question":"Can I continue?","wait":false,"deadline":%d,"on_expire":%q}`, key, expires.UnixMilli(), expire)
		r, err := f.router.CallAgentMCP(t.Context(), b, p.Intent.TurnNo, "ask", json.RawMessage(args))
		if err != nil || r.AskID == "" {
			t.Fatalf("agent ask: %+v %v", r, err)
		}
		return r.AskID
	}
	answer, reminded, closed := ask("answer-me", "close"), ask("remind-me", "remind_once"), ask("close-me", "close")
	var todos struct {
		Todos []struct {
			MessageID      string `json:"message_id"`
			ConversationID string `json:"conversation_id"`
			ExpiredOutcome string `json:"expired_outcome"`
			Action         *botchat.TodoAction
		}
		Counts map[string]int
	}
	if got := f.do(t, "GET", "/api/v1/todos?kind=ask", nil, &todos); got != 200 || todos.Counts["ask"] != 3 || len(todos.Todos) != 3 ||
		todos.Todos[0].ConversationID != testChildID || todos.Todos[0].Action.ObjectID != todos.Todos[0].MessageID {
		t.Fatalf("open agent todos: %d %+v", got, todos)
	}
	res := botchat.UserMessage{ClientMessageID: "first-answer", Body: "yes", ReplyToID: answer, Delivery: "queue"}
	requireBotResponse(t, f.env, "POST", path+"/messages", res, 202, "")
	res.ClientMessageID = "second-answer"
	requireBotResponse(t, f.env, "POST", path+"/messages", res, 409, "ask_already_answered")
	// The projection uses the actual persisted event timestamp as evidence.
	time.Sleep(time.Until(expires) + time.Millisecond)
	f.clock.Store(time.Now().UnixMilli())
	if err := f.router.ExpireQuestions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.do(t, "GET", "/api/v1/todos?kind=ask", nil, &todos); got != 200 || len(todos.Todos) != 0 || todos.Counts["ask"] != 0 {
		t.Fatalf("closed items leaked into open view: %d %+v", got, todos)
	}
	if got := f.do(t, "GET", "/api/v1/todos?kind=ask&include_expired=1", nil, &todos); got != 200 || len(todos.Todos) != 2 || todos.Counts["ask"] != 0 {
		t.Fatalf("expired items: %d %+v", got, todos)
	}
	for _, todo := range todos.Todos {
		want := map[string]string{reminded: "reminded", closed: "closed"}[todo.MessageID]
		if todo.Action != nil || want == "" || todo.ExpiredOutcome != want {
			t.Fatalf("invalid expired todo: %+v", todo)
		}
	}
	var page struct{ Messages []map[string]any }
	if got := f.do(t, "GET", path+"/messages", nil, &page); got != 200 || !slices.ContainsFunc(page.Messages, func(m map[string]any) bool {
		_, hasClosedReason := m["closed_reason"]
		return m["id"] == reminded && m["expired_outcome"] == "reminded" && !hasClosedReason
	}) {
		t.Fatalf("expiry outcome missing from timeline: %d %+v", got, page)
	}
	requireBotResponse(t, f.env, "POST", path+"/messages", botchat.UserMessage{ClientMessageID: "steer-valid", Kind: botchat.KindSteer,
		Body: "adjust", DelegationID: testGrant, Delivery: "queue"}, 202, "")
	requireBotResponse(t, f.env, "POST", path+"/messages", botchat.UserMessage{ClientMessageID: "stop-valid", Kind: botchat.KindStop,
		Body: "stop", DelegationID: testGrant}, 202, "")
	requireBotResponse(t, f.env, "POST", path+"/messages", botchat.UserMessage{ClientMessageID: "after-stop", Body: "no more",
		Delivery: "queue"}, 409, "agent_unavailable")
}

func TestP3HTTPAskClosedByStopSurvivesReopen(t *testing.T) {
	db := filepath.Join(t.TempDir(), "asks.db")
	f := newP3Fixture(t, db, true)
	f.login(t)
	ctx := t.Context()
	path := "/api/v1/conversations/" + testChildID + "/messages"
	requireBotResponse(t, f.env, "POST", path, botchat.UserMessage{ClientMessageID: "ask-stop-input", Body: "please begin", Delivery: "queue"}, 202, "")
	b := botchat.AgentBinding{AgentID: testAgentID, RuntimeEpoch: 1, SessionIncarnation: 1}
	p, ready, err := f.router.PrepareAgentPrompt(ctx, b, "ask-stop-prompt")
	if err != nil || !ready {
		t.Fatalf("prepare ask prompt: ready=%t err=%v", ready, err)
	}
	if err := f.router.ObserveAgentTurn(ctx, b, p.Intent.TurnNo, botchat.AgentTurnObservation{Accepted: true, EvidenceID: "ask-stop-proof"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute).UnixMilli()
	ask := func(key string) string {
		t.Helper()
		args := fmt.Sprintf(`{"request_id":%q,"question":"Can I continue?","wait":false,"deadline":%d,"on_expire":"remind_once"}`, key, deadline)
		r, err := f.router.CallAgentMCP(ctx, b, p.Intent.TurnNo, "ask", json.RawMessage(args))
		if err != nil || r.AskID == "" {
			t.Fatalf("agent ask: %+v %v", r, err)
		}
		return r.AskID
	}
	check := func(e *env, id, want string) {
		t.Helper()
		var page struct{ Messages []map[string]any }
		if code := e.do(t, "GET", path+"?around="+url.QueryEscape(id), nil, &page); code != 200 {
			t.Fatalf("ask snapshot: HTTP %d", code)
		}
		for _, m := range page.Messages {
			if m["id"] != id {
				continue
			}
			closed, hasClosed := m["closed_reason"]
			_, hasExpired := m["expired_outcome"]
			if hasExpired || want == "" && hasClosed || want != "" && closed != want {
				t.Fatalf("ask %s: want closed_reason %q, no expired_outcome; got %+v", id, want, m)
			}
			return
		}
		t.Fatalf("ask %s missing from snapshot", id)
	}

	ordinary := ask("closed-without-stop")
	if err := f.router.CloseAgentQuestions(ctx, b); err != nil {
		t.Fatal(err)
	}
	stopped := ask("closed-by-stop")
	check(f.env, stopped, "")
	requireBotResponse(t, f.env, "POST", path, botchat.UserMessage{ClientMessageID: "ask-stop", Kind: botchat.KindStop,
		Body: "stop", DelegationID: testGrant}, 202, "")
	f.clock.Store(deadline + 1)
	if err := f.router.ExpireQuestions(ctx); err != nil {
		t.Fatal(err)
	}
	check(f.env, stopped, "stopped")

	f.srv.Close()
	if err := f.log.Store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := newP3Fixture(t, db, false)
	reopened.write(t, (*store.Writer).EnableBotAgents)
	reopened.login(t)
	check(reopened.env, stopped, "stopped")
	check(reopened.env, ordinary, "")
}

func TestP3HTTPBlockedWorkTodoIsNotAnApproval(t *testing.T) {
	f := newP3Fixture(t, ":memory:", true)
	f.login(t)
	const task = "g2-queued"
	var anchor store.BotTodo
	f.write(t, func(w *store.Writer) error {
		if _, err := w.Tx().Exec(`UPDATE auto_work SET state='blocked' WHERE id=?`, task); err != nil {
			return err
		}
		var err error
		anchor, err = w.PutBlockedWorkTodo(task, "detached_head")
		return err
	})
	path := "/api/v1/todos?kind=blocked_work"
	var out struct {
		Todos  []botchat.Todo
		Counts map[string]int
	}
	if status := f.do(t, "GET", path, nil, &out); status != 200 || len(out.Todos) != 1 || out.Counts["blocked"] != 1 || out.Counts["blocked_change"] != 0 {
		t.Fatalf("blocked todo/counts: %d %+v", status, out)
	}
	v := out.Todos[0]
	if v.SourceID != task || v.Action.Type != "open_task" || v.Action.ObjectID != task || v.ReasonCode != "detached_head" || v.Revision != 1 ||
		v.MessageID != anchor.MessageID || v.ConversationID != f.main.ID || v.Title == "" {
		t.Fatalf("blocked work lost its real anchor or action: %+v", v)
	}
	f.write(t, func(w *store.Writer) error {
		if _, err := w.Tx().Exec(`UPDATE auto_work SET state='queued' WHERE id=?`, task); err != nil {
			return err
		}
		return w.CloseBlockedWorkTodo(task)
	})
	if status := f.do(t, "GET", path, nil, &out); status != 200 || len(out.Todos) != 0 || out.Counts["blocked"] != 0 {
		t.Fatalf("resolved work left a blocked todo: %d %+v", status, out)
	}
}

func TestP3HTTPDeliveryActionRequiresFreshExactRequest(t *testing.T) {
	f := newP3Fixture(t, ":memory:", true)
	f.login(t)
	path := "/api/v1/auto-tasks/" + testTaskID + "/delivery-action"
	if _, err := f.log.Store.DB().Exec(`UPDATE sessions SET created_at=?`, time.Now().Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	requireBotResponse(t, f.env, "POST", path, map[string]any{"action": "discard", "candidate_rev": 1}, 401, "reauth")
	retry := map[string]any{"action": "retry_review", "candidate_rev": 1, "candidate_oid": testDigest, "failure_generation": 1}
	requireBotResponse(t, f.env, "POST", path, retry, 401, "reauth")
	if _, err := f.log.Store.DB().Exec(`UPDATE sessions SET created_at=?`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	requireBotResponse(t, f.env, "POST", path, retry, 409, "stale_version")
	delete(retry, "failure_generation")
	requireBotResponse(t, f.env, "POST", path, retry, 400, "invalid")
	requireBotResponse(t, f.env, "POST", path, map[string]any{"action": "requeue", "candidate_rev": 1, "target_oid": testDigest}, 400, "invalid")
	requireBotResponse(t, f.env, "POST", path, map[string]any{"action": "discard", "candidate_rev": 2}, 409, "stale_version")
}

func TestP3HTTPManualMergeFreshExactAndAtomic(t *testing.T) {
	f := newP3Fixture(t, ":memory:", true)
	f.login(t)
	path := "/api/v1/auto-tasks/" + testTaskID
	var detail struct{ Merge httpapi.TaskMergeView }
	if code := f.do(t, "GET", path, nil, &detail); code != 200 || detail.Merge.Approval == nil || detail.Merge.Approval.ManifestDigest != testDigest {
		t.Fatalf("merge detail: %d %+v", code, detail)
	}
	update := func(age time.Duration) {
		t.Helper()
		if _, err := f.log.Store.DB().Exec(`UPDATE sessions SET created_at=?`, time.Now().Add(-age).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	update(time.Hour)
	requireBotResponse(t, f.env, "POST", path+"/merge", detail.Merge.Approval, 401, "reauth")
	update(0)
	requireBotResponse(t, f.env, "POST", path+"/merge", map[string]any{"candidate_rev": 1}, 400, "invalid")
	wrong := *detail.Merge.Approval
	wrong.ManifestDigest = strings.Repeat("c", 64)
	requireBotResponse(t, f.env, "POST", path+"/merge", wrong, 409, "stale_version")
	for _, target := range []any{strings.Repeat("d", 40), "", nil} {
		requireBotResponse(t, f.env, "POST", path+"/merge", map[string]any{
			"candidate_rev": 1, "manifest_digest": testDigest, "target_oid": target, "approval_version": detail.Merge.Approval.ApprovalVersion,
		}, 422, "unsupported_phase")
	}
	before, _ := f.log.Store.LastSeq(t.Context())
	f.staleQueue.Store(true)
	requireBotResponse(t, f.env, "POST", path+"/merge", detail.Merge.Approval, 409, "scope_conflict")
	if seq, _ := f.log.Store.LastSeq(t.Context()); seq != before {
		t.Fatal("failed enqueue committed approval or changed the queue")
	}
	f.staleQueue.Store(false)
	var result struct {
		ID  string `json:"approval_id"`
		Seq int64
	}
	if code := f.do(t, "POST", path+"/merge", detail.Merge.Approval, &result); code != 202 || result.ID == "" || result.Seq <= before {
		t.Fatalf("manual merge: %d %+v", code, result)
	}
	evs, err := f.log.Store.AuditEventsSince(t.Context(), before, 10)
	if err != nil || len(evs) < 2 || evs[0].Type != event.BotAgentMergeApproved || evs[1].Type != event.BotAgentManualMerge || evs[0].Actor != event.ActorUser || evs[1].Seq != result.Seq {
		t.Fatalf("missing ordered approval and enqueue: %+v %v", evs, err)
	}
	f.write(t, func(w *store.Writer) error {
		a, err := w.ManualMergeApproval(result.ID)
		if err != nil || a.ManifestDigest != testDigest || a.ConsumedBy != "" {
			return fmt.Errorf("bad persisted approval: %+v, %w", a, err)
		}
		intent, err := w.LatestManualMergeIntent(testTaskID, 1)
		if err != nil || intent.ID != result.ID {
			return fmt.Errorf("missing queue reference: %+v, %w", intent, err)
		}
		return nil
	})
	requireBotResponse(t, f.env, "POST", "/api/v1/auto-tasks/legacy/merge", nil, 204, "")
}

func TestP3HTTPManualMergePinsGitTarget(t *testing.T) {
	f := newP3FixtureWithRepo(t, ":memory:", true, true)
	f.login(t)
	path := "/api/v1/auto-tasks/" + testTaskID
	selection := httpapi.MergeSelection{CandidateRev: 1, CandidateOID: strings.Repeat("b", 40),
		CandidateTreeOID: strings.Repeat("d", 40), TargetOID: strings.Repeat("e", 40)}
	move := func(state, blockedCode string) {
		t.Helper()
		f.write(t, func(w *store.Writer) error {
			c, err := w.MergeCandidate(testTaskID, 1)
			if err != nil {
				return err
			}
			c.State, c.BlockedCode = state, blockedCode
			if blockedCode == "review_required" {
				c.CandidateTreeOID, c.ExpectedTargetOID, c.PolicyVersion = selection.CandidateTreeOID, selection.TargetOID, f.mergePolicyVersion()
			}
			if blockedCode == "review_required" {
				ev := event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: true})
				ev.TaskID = c.TaskID
				saved, err := w.Append(ev)
				if err != nil {
					return err
				}
				c.ReviewSeq = saved.Seq
			}
			return w.PutMergeCandidate(c, c.Version)
		})
	}
	move("reviewing", "")
	move("blocked", "target_moved")
	var detail struct{ Merge httpapi.TaskMergeView }
	if code := f.do(t, "GET", path, nil, &detail); code != 200 || detail.Merge.TargetBranch != "main" || detail.Merge.Approval != nil {
		t.Fatalf("blocked candidate without trusted pins advertised an approval: %d %+v", code, detail.Merge)
	}
	requireBotResponse(t, f.env, "POST", path+"/merge", selection, 409, "stale_version")
	move("queued", "")
	move("reviewing", "")
	move("blocked", "review_required")
	if code := f.do(t, "GET", path, nil, &detail); code != 200 || detail.Merge.Approval == nil || detail.Merge.Approval.ApprovalVersion == "" {
		t.Fatalf("GET did not expose the exact preflight pins: %d %+v", code, detail.Merge.Approval)
	}
	initial := *detail.Merge.Approval
	pins := initial
	pins.ApprovalVersion = ""
	if pins != selection {
		t.Fatalf("GET exposed different Git pins: %+v, want %+v", pins, selection)
	}
	assertStale := func(submitted httpapi.MergeSelection) {
		t.Helper()
		before, _ := f.log.Store.LastSeq(t.Context())
		requireBotResponse(t, f.env, "POST", path+"/merge", submitted, 409, "stale_version")
		if after, _ := f.log.Store.LastSeq(t.Context()); after != before {
			t.Fatalf("stale request appended events: %d -> %d", before, after)
		}
	}
	assertStale(selection) // legacy client, with otherwise exact Git pins
	malformed := initial
	malformed.ApprovalVersion = "not-a-version"
	assertStale(malformed)
	refresh := func(previous httpapi.MergeSelection) httpapi.MergeSelection {
		t.Helper()
		if code := f.do(t, "GET", path, nil, &detail); code != 200 || detail.Merge.Approval == nil {
			t.Fatalf("GET approval: %d %+v", code, detail.Merge)
		}
		fresh := *detail.Merge.Approval
		oldVersion := previous.ApprovalVersion
		previous.ApprovalVersion = fresh.ApprovalVersion
		if fresh != previous || fresh.ApprovalVersion == "" || fresh.ApprovalVersion == oldVersion {
			t.Fatalf("expected new version and identical Git pins: %+v", fresh)
		}
		return fresh
	}
	move("queued", "")
	move("reviewing", "")
	move("blocked", "review_required")
	assertStale(initial) // same Git pins, different review
	reviewedAgain := refresh(initial)
	f.liveMergePolicy.Store(2)
	assertStale(reviewedAgain) // changed policy before a new review is displayed
	move("queued", "")
	move("reviewing", "")
	move("blocked", "review_required")
	assertStale(reviewedAgain) // new policy reviewed, but not yet approved
	selection = refresh(reviewedAgain)
	before, err := f.log.Store.LastSeq(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wrong := selection
	wrong.TargetOID = strings.Repeat("a", 40) // the helper's source base, not the merge target
	requireBotResponse(t, f.env, "POST", path+"/merge", wrong, 409, "stale_version")
	wrong.TargetOID = ""
	requireBotResponse(t, f.env, "POST", path+"/merge", wrong, 400, "invalid")
	if seq, err := f.log.Store.LastSeq(t.Context()); err != nil || seq != before {
		t.Fatalf("rejected Git approvals advanced the event log: %d -> %d (%v)", before, seq, err)
	}
	var result struct {
		ID  string `json:"approval_id"`
		Seq int64
	}
	if code := f.do(t, "POST", path+"/merge", selection, &result); code != 202 || result.ID == "" || result.Seq <= before {
		t.Fatalf("exact Git approval was not enqueued: %d %+v", code, result)
	}
	f.write(t, func(w *store.Writer) error {
		a, err := w.ManualMergeApproval(result.ID)
		if err != nil || a.TargetOID != selection.TargetOID || a.CandidateTreeOID != selection.CandidateTreeOID || a.PolicyRev != 2 || a.ConsumedBy != "" {
			return fmt.Errorf("wrong persisted Git approval: %+v (%w)", a, err)
		}
		c, err := w.MergeCandidate(testTaskID, 1)
		if err != nil || c.State != "queued" {
			return fmt.Errorf("accepted request did not leave Git delivery queued: %s (%w)", c.State, err)
		}
		return nil
	})
}

func TestP3WebSocketReplayVisibilityAndDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "g2.db")
	f := newP3Fixture(t, path, true)
	f.login(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	other := mainBotConversation(t, f.env, "p-two")
	since, _ := f.log.Store.LastSeq(ctx)
	socketPath := func(seq int64) string { return "/ws?since=" + strconv.FormatInt(seq, 10) }
	conn := botSocket(t, ctx, f.env, socketPath(since))
	appendSentinel := func(id string) event.Event {
		return event.New(event.ThreadCreated, event.ActorUser, id, event.ThreadCreatedPayload{Kind: "chat", Title: id})
	}
	// Commit without publishing, then publish the highest seq first and repeat
	// it. The stream must replay SQL order and skip hidden pools and private facts.
	var persisted []event.Event
	persisted, _, err := f.log.Store.Write(ctx, func(w *store.Writer) error {
		if err := w.PutScopeWarning(store.ScopeWarning{ID: "ws-warning", ProjectID: "p-one", TaskLo: "g2-queued", TaskHi: testTaskID,
			Kind: "declared_overlap", Paths: []string{"not-in-frame.go"}, Active: true, PathTotal: 1}, 0); err != nil {
			return err
		}
		for _, id := range []string{"hidden-pool", testPoolID} {
			if err := autowork.WriteQuotaPoolLimit(w, id, 1, 3); err != nil {
				return err
			}
		}
		for _, ev := range []event.Event{
			event.New(event.BotWorkWarningChanged, event.ActorSystem, "", event.BotWorkWarningChangedPayload{
				BotID: other.BotID, ProjectID: "p-two", WarningID: testWarningID, Revision: 1, Action: "upsert"}),
			event.New(event.BotTeamChanged, event.ActorSystem, "", event.BotTeamChangedPayload{
				BotID: other.BotID, ConversationID: other.ID, TaskID: testTaskID, Reason: "session"}),
		} {
			if _, err := w.Append(ev); err != nil {
				return err
			}
		}
		_, err := w.Append(appendSentinel("ws-wake"))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var last event.Event
	for _, ev := range persisted {
		if ev.ThreadID == "ws-wake" {
			last = ev
		}
	}
	if last.Seq == 0 {
		t.Fatal("missing wake event")
	}
	f.log.Bus.Publish(last)
	f.log.Bus.Publish(last)
	assertBrowser := func(since int64, read func() ([]byte, error), want ...event.Type) int64 {
		t.Helper()
		var checkpoint int64
		var types []event.Type
		for {
			raw, err := read()
			var ev event.Event
			if err != nil || json.Unmarshal(raw, &ev) != nil || ev.Seq <= since {
				t.Fatalf("bad order after %d: %s %v", since, raw, err)
			}
			since = ev.Seq
			if strings.Contains(string(raw), "hidden-pool") || strings.Contains(string(raw), "not-in-frame.go") || ev.Type.IsBot() && !ev.Type.BotPublic() {
				t.Fatalf("private frame: %s", raw)
			}
			types = append(types, ev.Type)
			if checkpoint == 0 {
				checkpoint = ev.Seq
			}
			if ev.Seq == last.Seq {
				break
			}
		}
		if !slices.Equal(types, want) {
			t.Fatalf("frames: %v, want %v", types, want)
		}
		return checkpoint
	}
	checkpoint := assertBrowser(since, func() ([]byte, error) { _, raw, err := conn.Read(ctx); return raw, err },
		event.BotWorkWarningChanged, event.BotQuotaChanged, event.ThreadCreated)
	if _, err := f.log.Append(ctx, appendSentinel("dedup-wake")); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := conn.Read(ctx); err != nil || !strings.Contains(string(raw), "dedup-wake") {
		t.Fatalf("duplicate event before the next notification: %s %v", raw, err)
	}
	conn.CloseNow()
	resumed := botSocket(t, ctx, f.env, socketPath(checkpoint))
	assertBrowser(checkpoint, func() ([]byte, error) { _, raw, err := resumed.Read(ctx); return raw, err }, event.BotQuotaChanged, event.ThreadCreated)
	device := botSocket(t, ctx, f.env, "/api/v1/device/ws?since="+strconv.FormatInt(since, 10))
	if _, raw, err := device.Read(ctx); err != nil || !strings.Contains(string(raw), "ws-wake") {
		t.Fatalf("device replay exposed P3: %s %v", raw, err)
	}
	resumed.CloseNow()
	device.CloseNow()
	f.srv.Close()
	if err := f.log.Store.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		t.Fatal(err)
	}
	off := newP3Fixture(t, path, false)
	off.login(t)
	requireBotResponse(t, off.env, "GET", "/api/v1/quota-pools", nil, 404, "not_found")
	requireBotResponse(t, off.env, "GET", "/api/v1/bots/"+off.main.BotID+"/work-warnings", nil, 404, "not_found")
	requireBotResponse(t, off.env, "POST", "/api/v1/conversations/"+testChildID+"/messages", botchat.UserMessage{ClientMessageID: "off", Body: "off"}, 422, "unsupported_phase")
	requireBotResponse(t, off.env, "POST", "/api/v1/auto-tasks/"+testTaskID+"/merge", nil, 422, "unsupported_phase")
	var payload map[string]json.RawMessage
	if got := off.do(t, "GET", "/api/v1/conversations/"+testChildID, nil, &payload); got != 200 || strings.Contains(string(payload["conversation"]), `"agent":`) {
		t.Fatalf("P3 metadata leaked into disabled historical conversation: %d %+v", got, payload)
	}
	disabled := botSocket(t, ctx, off.env, socketPath(since))
	if _, err := off.log.Append(ctx, appendSentinel("disabled-wake")); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := disabled.Read(ctx)
		var ev event.Event
		if err != nil || json.Unmarshal(raw, &ev) != nil || ev.Type.IsBotAgents() || ev.Type == event.BotTeamChanged {
			t.Fatalf("disabled replay exposed P3: %s %v", raw, err)
		}
		if ev.ThreadID == "disabled-wake" {
			break
		}
	}
}
