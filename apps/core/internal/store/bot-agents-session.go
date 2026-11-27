package store

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

type agentSessionRecord struct {
	AgentRef
	ACPSessionID string `json:"acp_session_id"`
	SourceRef    string `json:"source_ref"`
}

func sessionRef(r agentSessionRecord) AgentRef {
	r.AgentRef.ACPSessionID, r.AgentRef.Pool.SourceRef = r.ACPSessionID, r.SourceRef
	return r.AgentRef
}

func readAgent(ctx context.Context, q botQuerier, column, value string) (AgentRef, error) {
	r, err := agentRecord[agentSessionRecord](ctx, q, `SELECT record FROM bot_agent_sessions WHERE `+column+`=?`, value)
	return sessionRef(r), err
}

func (s *Store) Agent(ctx context.Context, agentID string) (AgentRef, error) {
	return readAgent(ctx, s.db, "id", agentID)
}

func (w *Writer) Agent(agentID string) (AgentRef, error) {
	return readAgent(w.ctx, w.tx, "id", agentID)
}

func (s *Store) AgentForTask(ctx context.Context, taskID string) (AgentRef, error) {
	return readAgent(ctx, s.db, "task_id", taskID)
}

func (w *Writer) AgentForTask(taskID string) (AgentRef, error) {
	return readAgent(w.ctx, w.tx, "task_id", taskID)
}

func readAgentForDelegation(ctx context.Context, q botQuerier, delegationID string) (AgentRef, error) {
	r, err := agentRecord[agentSessionRecord](ctx, q, `SELECT a.record FROM bot_agent_sessions a JOIN auto_work x ON x.id=a.task_id
 WHERE x.delegation_id=? AND x.execution_protocol=? AND json_extract(a.record,'$.DelegationID')=x.delegation_id`, delegationID, BotAgentWorkProtocol)
	return sessionRef(r), err
}

func (s *Store) AgentForDelegation(ctx context.Context, delegationID string) (AgentRef, error) {
	return readAgentForDelegation(ctx, s.db, delegationID)
}

func (w *Writer) AgentForDelegation(delegationID string) (AgentRef, error) {
	return readAgentForDelegation(w.ctx, w.tx, delegationID)
}

func (s *Store) BotAgents(ctx context.Context, botID string) ([]AgentRef, error) {
	recs, err := agentRecords[agentSessionRecord](ctx, s.db, `SELECT record FROM bot_agent_sessions WHERE bot_id=? ORDER BY id`, botID)
	if err != nil {
		return nil, err
	}
	out := make([]AgentRef, 0, len(recs))
	for _, r := range recs {
		out = append(out, sessionRef(r))
	}
	return out, nil
}

func (w *Writer) PutAgent(agent AgentRef, expectedVersion int64) error {
	_, err := w.appendAgentFact(event.BotAgentSessionPut, agent.TaskID, 0,
		agentChange[agentSessionRecord]{agentSessionRecord{agent, agent.ACPSessionID, agent.Pool.SourceRef}, expectedVersion})
	return err
}

func projectAgentSession(w *Writer, ev event.Event, p agentChange[agentSessionRecord]) error {
	a := sessionRef(p.Value)
	preSession := a.ACPSessionID == "" && a.SessionIncarnation == 0
	if !agentKey(a.ID) || !agentKey(a.AdapterVersion) || a.RuntimeEpoch <= 0 || a.TaskID != ev.TaskID ||
		!agentOneOf(a.State, "starting", "ready", "running", "idle", "waiting_quota", "waiting_answer", "draining", "interrupted", "recovering", "blocked", "stopped", "ended", "closed") ||
		(!preSession && (!agentKey(a.ACPSessionID) || a.SessionIncarnation <= 0)) ||
		(preSession && agentOneOf(a.State, "ready", "running", "idle", "waiting_quota", "waiting_answer")) {
		return ErrBotConflict
	}
	own, err := w.agentWorkOwner(a.TaskID)
	if err != nil {
		return err
	}
	if !own.p3() || own.BotID != a.BotID || own.ProjectID != a.ProjectID || own.DelegationID != a.DelegationID || own.HelperID != a.HelperID {
		return ErrBotConflict
	}
	c, err := w.Conversation(a.ConversationID)
	if err != nil {
		return err
	}
	if c.Kind != "agent" || c.BotID != a.BotID || c.SubjectID != a.TaskID {
		return ErrBotConflict
	}
	var member bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT COUNT(*)=1 AND COALESCE(MAX(participant=?),0) FROM conversation_members
 WHERE conversation_id=? AND participant LIKE 'agent:%'`, "agent:"+a.ID, c.ID).Scan(&member); err != nil || !member {
		return errOrConflict(err)
	}
	d, err := w.BotDelegation(a.DelegationID)
	if err != nil {
		return err
	}
	if d.BotID != a.BotID || d.ProjectID != a.ProjectID || d.Issuer != "bot:"+a.BotID || d.Assignee != "helper:"+a.HelperID && d.Assignee != "agent:"+a.ID {
		return ErrBotConflict
	}
	copy, err := readCopyLease(w.ctx, w.tx, a.CopyID)
	if err != nil {
		return err
	}
	if copy.TaskID != a.TaskID || copy.ProjectID != a.ProjectID || copy.AgentID != "" && copy.AgentID != a.ID {
		return ErrBotConflict
	}
	old, err := w.Agent(a.ID)
	if err := agentVersion(p.ExpectedVersion, old.Version, err); err != nil {
		return err
	}
	if old.Version > 0 && (old.TaskID != a.TaskID || old.ConversationID != a.ConversationID || old.CopyID != a.CopyID ||
		old.AdapterVersion != a.AdapterVersion || !samePoolBinding(a.Pool, old.Pool) || a.RuntimeEpoch < old.RuntimeEpoch ||
		a.SessionIncarnation < old.SessionIncarnation || a.SessionIncarnation-old.SessionIncarnation > 1 ||
		(a.ACPSessionID == old.ACPSessionID) != (a.SessionIncarnation == old.SessionIncarnation) ||
		preSession && a.State == "starting" && (old.State != "starting" || a.RuntimeEpoch != old.RuntimeEpoch)) {
		return ErrBotConflict
	}
	newRuntime := old.Version == 0 || a.RuntimeEpoch != old.RuntimeEpoch
	rebuilt := old.Version > 0 && a.SessionIncarnation != old.SessionIncarnation
	if rebuilt && old.SessionIncarnation == 0 {
		// A first ready may bind to its original startup, or to the one
		// recovery already reserved after fencing that startup.
		if newRuntime || a.State != "ready" || !agentOneOf(old.State, "starting", "recovering") {
			return ErrBotConflict
		}
		if old.State == "starting" {
			anchor, err := w.AgentPromptByKey(a.ID, agentLaunchAnchorKey)
			if err != nil {
				return errOrConflictUnlessDB(err)
			}
			if anchor.CreatedEpoch != a.RuntimeEpoch || anchor.Kind != agentLaunchAnchorKey || anchor.State != "interrupted" {
				return ErrBotConflict
			}
		}
	}
	if rebuilt && !newRuntime && (old.SessionIncarnation > 0 || old.State == "recovering") {
		if err := w.checkAgentSessionRebuild(old, a); err != nil {
			return err
		}
	}
	active := agentOneOf(a.State, "starting", "ready", "running", "recovering")
	// Recovery admission can fence an existing logical agent while its copy
	// is reserved. The new ACP incarnation and prompt still require a mount.
	mounted := agentOneOf(copy.State, "ready", "active")
	reserved := !rebuilt && copy.State == "reserved" && (preSession && a.State == "starting" ||
		old.Version > 0 && agentOneOf(a.State, "interrupted", "recovering"))
	if (newRuntime || rebuilt || active) && (!own.Active || c.ArchivedAt != 0 || copy.RuntimeEpoch != a.RuntimeEpoch || !mounted && !reserved) {
		return ErrBotConflict
	}
	if newRuntime || rebuilt || active {
		if err := w.agentExecutionLease(a.TaskID, a.RuntimeEpoch); err != nil {
			return err
		}
		if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, ev.TS); err != nil {
			return err
		}
		// Fence the old worker before closing its intents. Replacing the ACP
		// session is separate and still requires the old turn to close.
		if rebuilt {
			var busy bool
			if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_turns WHERE agent_id=? AND `+activeAgentPrompt+`)`, a.ID).Scan(&busy); err != nil || busy {
				return errOrConflict(err)
			}
			if _, err := w.AgentInterrupt(a.ID, 0); !errors.Is(err, ErrNotFound) {
				return errOrConflict(err)
			}
		}
	}
	if old.Version == 0 {
		if preSession && a.State != "starting" || !preSession && a.SessionIncarnation != 1 {
			return ErrBotConflict
		}
		pool, err := w.QuotaPool(a.Pool.PoolID)
		if err != nil {
			return err
		}
		var poolID string
		var pin int64
		if err := w.tx.QueryRowContext(w.ctx, `SELECT pool_id,json_extract(record,'$.Pool.BindingRevision') FROM bot_work_leases
 WHERE task_id=? AND state='active'`, a.TaskID).Scan(&poolID, &pin); err != nil {
			return botNotFound(err)
		}
		if !samePoolBinding(a.Pool, pool.Binding) || a.Pool.PoolID != poolID || a.Pool.BindingRevision != pin {
			return ErrBotConflict
		}
		a.Pool = pool.Binding
	} else {
		a.Pool = old.Pool
	}
	a.Version = ev.Seq
	if err := w.agentExec(`INSERT INTO bot_agent_sessions(id,task_id,conversation_id,bot_id,copy_id,pool_id,record)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET record=excluded.record`, a.ID, a.TaskID, a.ConversationID, a.BotID, a.CopyID,
		a.Pool.PoolID, agentRecordJSON(agentSessionRecord{a, a.ACPSessionID, a.Pool.SourceRef})); err != nil {
		return err
	}
	if rebuilt && old.SessionIncarnation > 0 {
		if err := w.markAgentSessionLost(ev.TS, a, old.SessionIncarnation); err != nil {
			return err
		}
	}
	return w.agentTeamChanged(ev, a.BotID, a.TaskID, a.ConversationID, "session")
}

// Same-epoch replacement belongs to the live execution lease and the
// unconsumed recovery of this exact incarnation, not a generic session write.
func (w *Writer) checkAgentSessionRebuild(a, next AgentRef) error {
	if a.State != "recovering" || !agentOneOf(next.State, "recovering", "ready") {
		return ErrBotConflict
	}
	var valid bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_recoveries r
 JOIN bot_work_leases l ON l.task_id=? AND l.agent_id=r.agent_id AND l.kind='execution' AND l.state='active'
 WHERE r.agent_id=? AND r.state='intended' AND COALESCE(json_extract(r.record,'$.CreatedEpoch'),json_extract(r.record,'$.RuntimeEpoch'))=?
 AND json_extract(r.record,'$.SessionIncarnation')=? AND json_extract(l.record,'$.RuntimeEpoch')=?
 AND NOT EXISTS(SELECT 1 FROM bot_agent_turns t WHERE t.agent_id=r.agent_id AND json_extract(t.record,'$.InterruptionSeq')=r.interruption_seq))`,
		a.TaskID, a.ID, a.RuntimeEpoch, a.SessionIncarnation, a.RuntimeEpoch).Scan(&valid)
	if err != nil || !valid {
		return errOrConflict(err)
	}
	return nil
}

func (w *Writer) checkAgentDelegation(delegationID, botID, projectID string, at int64) error {
	for n := 0; n < 64 && delegationID != ""; n++ {
		d, err := w.BotDelegation(delegationID)
		if err != nil {
			return err
		}
		if d.BotID != botID || d.ProjectID != projectID || d.State != "active" || d.ExpiresAt <= at {
			return ErrBotConflict
		}
		if d.ParentID == "" {
			return nil
		}
		delegationID = d.ParentID
	}
	return ErrBotConflict
}

const activeAgentPrompt = `state IN ('intended','accepted','running','cancelling')`
const agentLaunchAnchorKey = "launch-anchor"

// SealAgentLaunch records the never-sent interruption anchor before the
// first mount or ACP start. It is not an active prompt or a recovery attempt.
func (w *Writer) SealAgentLaunch(agentID string, ownerEpoch int64) (int64, error) {
	if !w.botAgents {
		return 0, ErrBotAgentsDisabled
	}
	a, err := w.Agent(agentID)
	if err != nil {
		return 0, err
	}
	if a.RuntimeEpoch != ownerEpoch || a.SessionIncarnation != 0 || a.State != "starting" {
		return 0, ErrBotConflict
	}
	old, err := w.AgentPromptByKey(agentID, agentLaunchAnchorKey)
	if err == nil {
		if old.CreatedEpoch != ownerEpoch || old.Kind != agentLaunchAnchorKey || old.State != "interrupted" {
			return 0, ErrBotConflict
		}
		return old.Version, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	return w.appendAgentFact(event.BotAgentPromptState, a.TaskID, 0, agentPromptUpdate{
		AgentID: agentID, TurnNo: 1, RuntimeEpoch: ownerEpoch, State: "interrupted", LaunchAnchor: true,
	})
}

func readAgentPrompt(ctx context.Context, q botQuerier, where string, args ...any) (PromptIntent, error) {
	p, err := agentRecord[PromptIntent](ctx, q, `SELECT record FROM bot_agent_turns WHERE `+where, args...)
	if p.CreatedEpoch == 0 {
		p.CreatedEpoch = p.RuntimeEpoch // v31/v32 records.
	}
	return p, err
}

func (s *Store) ActiveAgentPrompt(ctx context.Context, agentID string) (PromptIntent, error) {
	return readAgentPrompt(ctx, s.db, `agent_id=? AND `+activeAgentPrompt, agentID)
}

func (w *Writer) ActiveAgentPrompt(agentID string) (PromptIntent, error) {
	return readAgentPrompt(w.ctx, w.tx, `agent_id=? AND `+activeAgentPrompt, agentID)
}

func (s *Store) AgentPromptByKey(ctx context.Context, agentID, key string) (PromptIntent, error) {
	return readAgentPrompt(ctx, s.db, `agent_id=? AND intent_key=?`, agentID, key)
}

func (w *Writer) AgentPromptByKey(agentID, key string) (PromptIntent, error) {
	return readAgentPrompt(w.ctx, w.tx, `agent_id=? AND intent_key=?`, agentID, key)
}

func (w *Writer) agentPrompt(agentID string, turnNo int64) (PromptIntent, error) {
	return readAgentPrompt(w.ctx, w.tx, `agent_id=? AND turn_no=?`, agentID, turnNo)
}

// BeginAgentPrompt allocates a turn and claims its inputs. Repeating the
// same key and intent returns the original turn, never another active turn.
func (w *Writer) BeginAgentPrompt(intent PromptIntent) (PromptIntent, error) {
	if !w.botAgents {
		return PromptIntent{}, ErrBotAgentsDisabled
	}
	a, err := w.Agent(intent.AgentID)
	if err != nil {
		return PromptIntent{}, err
	}
	if a.RuntimeEpoch != intent.RuntimeEpoch || a.SessionIncarnation != intent.SessionIncarnation || a.ACPSessionID == "" ||
		intent.Key == agentLaunchAnchorKey || intent.Kind == agentLaunchAnchorKey ||
		(intent.CreatedEpoch != 0 && intent.CreatedEpoch != a.RuntimeEpoch) {
		return PromptIntent{}, ErrBotConflict
	}
	lookup := func() (PromptIntent, error) {
		return w.AgentPromptByKey(intent.AgentID, intent.Key)
	}
	old, err := lookup()
	if err == nil {
		if old.IntentHash != intent.IntentHash || old.Kind != intent.Kind || !slices.Equal(old.InputIDs, intent.InputIDs) ||
			old.RuntimeEpoch != intent.RuntimeEpoch || old.SessionIncarnation != intent.SessionIncarnation ||
			old.SummarySeq != intent.SummarySeq || old.InterruptionSeq != intent.InterruptionSeq {
			return PromptIntent{}, ErrBotConflict
		}
		return old, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return PromptIntent{}, err
	}
	intent.TurnNo, intent.Version, intent.State, intent.CreatedEpoch = 0, 0, "intended", a.RuntimeEpoch
	if _, err := w.appendAgentFact(event.BotAgentPromptBegun, "", 0, intent); err != nil {
		return PromptIntent{}, err
	}
	return lookup()
}

func projectAgentPromptBegin(w *Writer, ev event.Event, p PromptIntent) error {
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return err
	}
	if !agentKey(p.Key) || !agentKey(p.Kind) || !agentKey(p.IntentHash) || p.State != "intended" || p.TurnNo != 0 || p.SummarySeq < 0 || p.InterruptionSeq < 0 ||
		p.ResultSummary != "" || p.Key == agentLaunchAnchorKey || p.Kind == agentLaunchAnchorKey || a.ACPSessionID == "" ||
		a.RuntimeEpoch != p.RuntimeEpoch || a.SessionIncarnation != p.SessionIncarnation ||
		(p.CreatedEpoch != 0 && p.CreatedEpoch != a.RuntimeEpoch) ||
		agentOneOf(a.State, "stopped", "blocked", "ended", "closed", "interrupted", "draining") {
		return ErrBotConflict
	}
	if _, err := w.AgentInterrupt(a.ID, 0); !errors.Is(err, ErrNotFound) {
		return errOrConflict(err)
	}
	if err := w.agentExecutionLease(a.TaskID, a.RuntimeEpoch); err != nil {
		return err
	}
	copy, err := readCopyLease(w.ctx, w.tx, a.CopyID)
	if err != nil {
		return err
	}
	if copy.RuntimeEpoch != a.RuntimeEpoch || !agentOneOf(copy.State, "ready", "active") {
		return ErrBotConflict
	}
	if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, ev.TS); err != nil {
		return err
	}
	if p.InterruptionSeq == 0 {
		var recoveryPending bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_recoveries WHERE agent_id=?
 AND state IN ('intended','accepted') AND json_extract(record,'$.RuntimeEpoch')=?)`, a.ID, a.RuntimeEpoch).
			Scan(&recoveryPending); err != nil || recoveryPending {
			return errOrConflict(err)
		}
	}
	if p.InterruptionSeq != 0 {
		r, err := readAgentResume(w.ctx, w.tx, a.ID, p.InterruptionSeq)
		if err != nil {
			return err
		}
		if !agentOneOf(r.State, "intended", "accepted") || r.CreatedEpoch != a.RuntimeEpoch ||
			p.SessionIncarnation < r.SessionIncarnation || p.SessionIncarnation-r.SessionIncarnation > 1 || r.SummarySeq != p.SummarySeq {
			return ErrBotConflict
		}
	}
	if err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(MAX(turn_no),0)+1 FROM bot_agent_turns WHERE agent_id=?`, p.AgentID).Scan(&p.TurnNo); err != nil {
		return err
	}
	p.CreatedEpoch, p.Version = a.RuntimeEpoch, ev.Seq
	if err := w.agentExec(`INSERT INTO bot_agent_turns(agent_id,turn_no,intent_key,record) VALUES(?,?,?,?)`, p.AgentID, p.TurnNo, p.Key, agentRecordJSON(p)); err != nil {
		return err
	}
	return w.claimAgentDeliveries(ev, a, p, "", p.InputIDs)
}

type agentPromptUpdate struct {
	AgentID                               string
	TurnNo, RuntimeEpoch, ExpectedVersion int64
	State                                 string
	Reconcile                             bool `json:",omitempty"`
	Processed                             bool `json:",omitempty"`
	LaunchAnchor                          bool `json:",omitempty"`
}

func (w *Writer) SetAgentPromptState(agentID string, turnNo, runtimeEpoch, expectedVersion int64, state string) error {
	p := agentPromptUpdate{AgentID: agentID, TurnNo: turnNo, RuntimeEpoch: runtimeEpoch, ExpectedVersion: expectedVersion, State: state}
	_, err := w.appendAgentFact(event.BotAgentPromptState, "", 0, p)
	return err
}

// CompleteProcessedAgentPrompt seals report evidence with a normal ACP terminal.
func (w *Writer) CompleteProcessedAgentPrompt(t PromptIntent) error {
	p := agentPromptUpdate{AgentID: t.AgentID, TurnNo: t.TurnNo, RuntimeEpoch: t.RuntimeEpoch, ExpectedVersion: t.Version, State: "done", Processed: true}
	_, err := w.appendAgentFact(event.BotAgentPromptState, "", 0, p)
	return err
}

// AgentResultSummary uses only the latest turn of the current execution. A
// restart/interrupt does not promote a provisional report from a prior turn.
func (w *Writer) AgentResultSummary(taskID string) (string, error) {
	a, err := w.AgentForTask(taskID)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	t, err := readAgentPrompt(w.ctx, w.tx, `agent_id=? ORDER BY turn_no DESC LIMIT 1`, a.ID)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if t.State != "done" || t.RuntimeEpoch != a.RuntimeEpoch || t.SessionIncarnation != a.SessionIncarnation {
		return "", nil
	}
	return t.ResultSummary, nil
}

// ReconcileAgentPrompt closes a turn created before the caller acquired the
// current epoch. It never rebinds the turn or authorizes another dispatch.
func (w *Writer) ReconcileAgentPrompt(agentID string, turnNo, ownerEpoch, expectedVersion int64, state string) error {
	p := agentPromptUpdate{AgentID: agentID, TurnNo: turnNo, RuntimeEpoch: ownerEpoch, ExpectedVersion: expectedVersion, State: state, Reconcile: true}
	_, err := w.appendAgentFact(event.BotAgentPromptState, "", 0, p)
	return err
}

func projectAgentLaunchAnchor(w *Writer, ev event.Event, p agentPromptUpdate) error {
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return err
	}
	if a.TaskID != ev.TaskID || a.RuntimeEpoch != p.RuntimeEpoch || a.SessionIncarnation != 0 || a.State != "starting" ||
		p.TurnNo != 1 || p.State != "interrupted" || p.Reconcile || p.Processed || p.ExpectedVersion != 0 {
		return ErrBotConflict
	}
	if err := w.agentExecutionLease(a.TaskID, a.RuntimeEpoch); err != nil {
		return err
	}
	if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, ev.TS); err != nil {
		return err
	}
	t := PromptIntent{AgentID: a.ID, TurnNo: 1, RuntimeEpoch: a.RuntimeEpoch, CreatedEpoch: a.RuntimeEpoch,
		Key: agentLaunchAnchorKey, Kind: agentLaunchAnchorKey, IntentHash: agentLaunchAnchorKey, State: "interrupted", Version: ev.Seq}
	return w.agentExec(`INSERT INTO bot_agent_turns(agent_id,turn_no,intent_key,record) VALUES(?,?,?,?)`, t.AgentID, t.TurnNo, t.Key, agentRecordJSON(t))
}

func projectAgentPromptState(w *Writer, ev event.Event, p agentPromptUpdate) error {
	if p.LaunchAnchor {
		return projectAgentLaunchAnchor(w, ev, p)
	}
	t, err := w.agentPrompt(p.AgentID, p.TurnNo)
	if err != nil {
		return err
	}
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return err
	}
	if p.Processed && (p.State != "done" || p.Reconcile) || a.RuntimeEpoch != p.RuntimeEpoch || t.Version != p.ExpectedVersion || t.Kind == agentLaunchAnchorKey {
		return ErrBotConflict
	}
	terminal := agentOneOf(p.State, "cancelled", "interrupted", "blocked", "failed", "stopped")
	if p.Reconcile {
		if t.CreatedEpoch >= p.RuntimeEpoch || !terminal && p.State != "done" {
			return ErrBotConflict
		}
	} else if t.CreatedEpoch != p.RuntimeEpoch || t.SessionIncarnation != a.SessionIncarnation {
		return ErrBotConflict
	}
	if t.State == p.State {
		return nil
	}
	var valid bool
	switch t.State {
	case "intended":
		valid = terminal || agentOneOf(p.State, "accepted", "running", "cancelling", "done")
	case "accepted", "running":
		valid = terminal || agentOneOf(p.State, "running", "cancelling", "done")
	case "cancelling":
		valid = terminal || p.State == "done"
	}
	if !valid {
		return ErrBotConflict
	}
	if p.Processed && t.State != "cancelling" {
		// Select only confirmed reports in this exact turn, in durable order.
		err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE((SELECT json_extract(record,'$.ReportSummary') FROM bot_agent_calls
 WHERE agent_id=? AND turn_no=? AND json_extract(record,'$.RuntimeEpoch')=? AND json_extract(record,'$.Tool')='report'
 AND json_extract(record,'$.State')='committed' AND json_extract(record,'$.ReportReceipt')<>''
 ORDER BY json_extract(record,'$.Version') DESC LIMIT 1),'')`, t.AgentID, t.TurnNo, t.RuntimeEpoch).Scan(&t.ResultSummary)
		if err != nil {
			return err
		}
	}
	t.State, t.Version = p.State, ev.Seq
	return w.agentExec(`UPDATE bot_agent_turns SET record=? WHERE agent_id=? AND turn_no=?`, agentRecordJSON(t), p.AgentID, p.TurnNo)
}

func (w *Writer) p3Child(conversationID string) (bool, error) {
	var p3 bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM conversations c JOIN auto_work x ON x.id=c.subject_id
 WHERE c.id=? AND c.kind='agent' AND x.execution_protocol=?)`, conversationID, BotAgentWorkProtocol).Scan(&p3)
	return p3, err
}

// A legacy inbox receipt is not evidence that a P3 ACP prompt was accepted
// or an MCP inbox returned. A first reply must also have its private proof.
func (w *Writer) checkAgentReceipt(ev event.Event, v BotInboxEntry, r event.BotReceipt) error {
	if !strings.HasPrefix(r.Recipient, "agent:") {
		return nil
	}
	p3, err := w.p3Child(v.ConversationID)
	if err != nil || !p3 {
		return err
	}
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	a, err := readAgent(w.ctx, w.tx, "conversation_id", v.ConversationID)
	if err != nil {
		return err
	}
	if r.Recipient != "agent:"+a.ID {
		return ErrBotConflict
	}
	loss := !v.Receipt.SessionLost && r.SessionLost
	if r.State == "replied" && v.Receipt.State != "replied" {
		return w.checkAgentReplyReceipt(a, v, r)
	}
	if !loss && r.State == v.Receipt.State {
		return nil
	}
	slot, err := w.agentDeliverySlot(v.MessageID, r.Recipient)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if loss {
		if err != nil || receiptRank(v.Receipt.State) < receiptRank("read") || r.State != v.Receipt.State || slot.Incarnation > a.SessionIncarnation ||
			slot.Incarnation == a.SessionIncarnation && !w.hasAgentSessionLoss(ev.TS, a, slot.Incarnation) {
			return ErrBotConflict
		}
	} else if err != nil || slot.Incarnation != a.SessionIncarnation || slot.RuntimeEpoch != a.RuntimeEpoch || slot.DeliveredSeq == 0 ||
		r.State == "read" && slot.ProcessedSeq == 0 {
		// On settlement a historical session can supply proof no longer
		// reflected in its current claim slot. Never substitute a claim.
		if r.State == "delivered" {
			if returned, err := w.hasAgentMCPReturn(a.ID, v.MessageID, r.DeliveredAt); err != nil || returned {
				return err
			}
		}
		delivered, read, err := w.agentReceiptProof(a.ID, v.MessageID)
		if err != nil {
			return err
		}
		if delivered == 0 || v.Receipt.DeliveredAt == 0 && r.DeliveredAt != delivered ||
			r.State == "read" && (read == 0 || r.ReadAt != max(read, r.DeliveredAt)) {
			return ErrBotConflict
		}
	}
	return nil
}

// An agent sender or recipient is scoped to its actual child conversation.
// Older P2 agent histories keep their original rules with P3 disabled.
func (w *Writer) checkAgentMessage(c Conversation, p event.BotMessageRoutedPayload) error {
	if c.Kind != "agent" {
		if w.botAgents && (p.Origin == "agent" || slices.ContainsFunc(p.Routes, func(r event.BotRoute) bool { return strings.HasPrefix(r.Recipient, "agent:") })) {
			return ErrBotConflict
		}
		return nil
	}
	var protocol string
	err := w.tx.QueryRowContext(w.ctx, `SELECT execution_protocol FROM auto_work WHERE id=?`, c.SubjectID).Scan(&protocol)
	if err != nil && !errors.Is(botNotFound(err), ErrNotFound) {
		return err
	}
	if protocol != BotAgentWorkProtocol {
		return nil
	}
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	a, err := readAgent(w.ctx, w.tx, "conversation_id", c.ID)
	if err != nil {
		return err
	}
	if p.Origin == "agent" && p.From != "agent:"+a.ID {
		return ErrBotConflict
	}
	for _, r := range p.Routes {
		if strings.HasPrefix(r.Recipient, "agent:") && (r.Recipient != "agent:"+a.ID || r.Copy) {
			return ErrBotConflict
		}
	}
	if p.ReplyToID != "" {
		var convID string
		if err := w.tx.QueryRowContext(w.ctx, `SELECT conversation_id FROM bot_messages WHERE id=?`, p.ReplyToID).Scan(&convID); err != nil {
			return botNotFound(err)
		}
		if convID != c.ID {
			return ErrBotConflict
		}
	}
	return nil
}
