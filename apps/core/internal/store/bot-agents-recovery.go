package store

import (
	"context"
	"errors"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func readAgentResume(ctx context.Context, q botQuerier, agentID string, seq int64) (ResumeIntent, error) {
	r, err := agentRecord[ResumeIntent](ctx, q, `SELECT record FROM bot_agent_recoveries WHERE agent_id=? AND interruption_seq=?`, agentID, seq)
	if r.CreatedEpoch == 0 {
		r.CreatedEpoch = r.RuntimeEpoch // v31/v32 records.
	}
	return r, err
}

func (s *Store) AgentResume(ctx context.Context, agentID string, interruptionSeq int64) (ResumeIntent, error) {
	return readAgentResume(ctx, s.db, agentID, interruptionSeq)
}

func (w *Writer) BeginAgentResume(p ResumeIntent) (ResumeIntent, bool, error) {
	if !w.botAgents {
		return ResumeIntent{}, false, ErrBotAgentsDisabled
	}
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return ResumeIntent{}, false, err
	}
	if a.RuntimeEpoch != p.RuntimeEpoch || (p.CreatedEpoch != 0 && p.CreatedEpoch != a.RuntimeEpoch) {
		return ResumeIntent{}, false, ErrBotConflict
	}
	old, err := readAgentResume(w.ctx, w.tx, p.AgentID, p.InterruptionSeq)
	if err == nil {
		if old.RuntimeEpoch != p.RuntimeEpoch || old.SessionIncarnation != p.SessionIncarnation || old.Strategy != p.Strategy ||
			old.SummarySeq != p.SummarySeq || old.IntentHash != p.IntentHash || !slices.Equal(old.InputIDs, p.InputIDs) {
			return ResumeIntent{}, false, ErrBotConflict
		}
		return old, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return ResumeIntent{}, false, err
	}
	p.State, p.Version, p.CreatedEpoch = "intended", 0, a.RuntimeEpoch
	seq, err := w.appendAgentFact(event.BotAgentResumeBegun, "", 0, p)
	if err != nil {
		return ResumeIntent{}, false, err
	}
	p.Version = seq
	return p, true, nil
}

func projectAgentResumeBegin(w *Writer, ev event.Event, p ResumeIntent) error {
	if p.InterruptionSeq <= 0 || p.InterruptionSeq >= ev.Seq || p.State != "intended" || !agentKey(p.IntentHash) ||
		!agentOneOf(p.Strategy, "load", "brief") || len(p.InputIDs) > 200 || p.SummarySeq < 0 || p.SummarySeq >= ev.Seq {
		return ErrBotConflict
	}
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return err
	}
	if a.RuntimeEpoch != p.RuntimeEpoch || a.SessionIncarnation != p.SessionIncarnation || (p.CreatedEpoch != 0 && p.CreatedEpoch != a.RuntimeEpoch) ||
		(a.SessionIncarnation == 0 && (a.State != "recovering" || p.Strategy != "brief")) {
		return ErrBotConflict
	}
	if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, ev.TS); err != nil {
		return err
	}
	var valid bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN bot_agent_turns t
 ON t.agent_id=json_extract(e.payload,'$.AgentID') AND t.turn_no=json_extract(e.payload,'$.TurnNo')
 WHERE e.seq=? AND e.type=? AND t.agent_id=? AND t.state='interrupted'
 AND t.turn_no=(SELECT MAX(turn_no) FROM bot_agent_turns WHERE agent_id=t.agent_id)
 AND json_extract(e.payload,'$.State')='interrupted'
 AND (t.intent_key<>? OR (json_extract(e.payload,'$.LaunchAnchor')=1 AND ?=0 AND json_extract(e.payload,'$.RuntimeEpoch')<?))
 AND (COALESCE(json_extract(t.record,'$.InterruptionSeq'),0)=0 OR EXISTS(
 SELECT 1 FROM bot_agent_recoveries r WHERE r.agent_id=t.agent_id AND r.interruption_seq=json_extract(t.record,'$.InterruptionSeq') AND r.state='done')))`,
		p.InterruptionSeq, event.BotAgentPromptState, a.ID, agentLaunchAnchorKey, a.SessionIncarnation, a.RuntimeEpoch).Scan(&valid); err != nil || !valid {
		return errOrConflict(err)
	}
	if p.SummarySeq != 0 {
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_summaries WHERE conversation_id=? AND through_seq=?)`,
			a.ConversationID, p.SummarySeq).Scan(&valid); err != nil || !valid {
			return errOrConflict(err)
		}
	}
	seen := make(map[string]bool, len(p.InputIDs))
	for _, id := range p.InputIDs {
		row, err := w.agentInboxEntry(id, "agent:"+a.ID)
		if err != nil {
			return err
		}
		if row.Copy || row.ConversationID != a.ConversationID || seen[id] {
			return ErrBotConflict
		}
		seen[id] = true
	}
	p.CreatedEpoch, p.Version = a.RuntimeEpoch, ev.Seq
	return w.agentExec(`INSERT INTO bot_agent_recoveries(agent_id,interruption_seq,record) VALUES(?,?,?)`, p.AgentID, p.InterruptionSeq, agentRecordJSON(p))
}

type agentResumeUpdate struct {
	AgentID                          string
	InterruptionSeq, ExpectedVersion int64
	OwnerEpoch                       int64 `json:"RuntimeEpoch"` // Preserve the v1 event field.
	State                            string
	Reconcile                        bool `json:",omitempty"`
}

// SetAgentResumeState advances an intent created by the current owner.
// ownerEpoch is the caller's runtime epoch, not an epoch read from the intent.
func (w *Writer) SetAgentResumeState(agentID string, interruptionSeq, ownerEpoch, expectedVersion int64, state string) error {
	p := agentResumeUpdate{AgentID: agentID, InterruptionSeq: interruptionSeq, OwnerEpoch: ownerEpoch, ExpectedVersion: expectedVersion, State: state}
	_, err := w.appendAgentFact(event.BotAgentResumeState, "", 0, p)
	return err
}

// ReconcileAgentResume closes an older recovery without granting a second
// attempt at the same interruption. Only the current owner may reconcile it.
func (w *Writer) ReconcileAgentResume(agentID string, interruptionSeq, ownerEpoch, expectedVersion int64, state string) error {
	p := agentResumeUpdate{AgentID: agentID, InterruptionSeq: interruptionSeq, OwnerEpoch: ownerEpoch, ExpectedVersion: expectedVersion, State: state, Reconcile: true}
	_, err := w.appendAgentFact(event.BotAgentResumeState, "", 0, p)
	return err
}

func projectAgentResumeState(w *Writer, ev event.Event, p agentResumeUpdate) error {
	old, err := readAgentResume(w.ctx, w.tx, p.AgentID, p.InterruptionSeq)
	if err != nil {
		return err
	}
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return err
	}
	if a.RuntimeEpoch != p.OwnerEpoch { // Includes terminal changes on both paths.
		return ErrBotConflict
	}
	if old.Version != p.ExpectedVersion || !agentOneOf(old.State, "intended", "accepted") ||
		!agentOneOf(p.State, "accepted", "done", "blocked") || p.State == "accepted" && old.State != "intended" {
		return ErrBotConflict
	}
	if p.Reconcile {
		if old.CreatedEpoch >= p.OwnerEpoch || p.State == "accepted" {
			return ErrBotConflict
		}
	} else if old.CreatedEpoch != p.OwnerEpoch {
		return ErrBotConflict
	}
	old.State, old.Version = p.State, ev.Seq
	return w.agentExec(`UPDATE bot_agent_recoveries SET record=? WHERE agent_id=? AND interruption_seq=?`, agentRecordJSON(old), p.AgentID, p.InterruptionSeq)
}

func readAgentSummary(ctx context.Context, q botQuerier, conversationID string) (AgentSummary, error) {
	return agentRecord[AgentSummary](ctx, q, `SELECT record FROM bot_agent_summaries WHERE conversation_id=? ORDER BY through_seq DESC LIMIT 1`, conversationID)
}

func (s *Store) LatestAgentSummary(ctx context.Context, conversationID string) (AgentSummary, error) {
	return readAgentSummary(ctx, s.db, conversationID)
}

func (w *Writer) PutAgentSummary(summary AgentSummary, expectedVersion int64) error {
	_, err := w.appendAgentFact(event.BotAgentSummaryPut, "", 0, agentChange[AgentSummary]{summary, expectedVersion})
	return err
}

func projectAgentSummary(w *Writer, ev event.Event, p agentChange[AgentSummary]) error {
	s := p.Value
	if s.ThroughSeq <= 0 || s.ThroughSeq >= ev.Seq || !agentKey(s.SourceHash) || len(s.Summary) > 32*1024 || len(s.Structured) > 64*1024 {
		return ErrBotConflict
	}
	old, err := readAgentSummary(w.ctx, w.tx, s.ConversationID)
	if err := agentVersion(p.ExpectedVersion, old.Version, err); err != nil {
		return err
	}
	if s.PreviousSeq != old.ThroughSeq || s.ThroughSeq <= old.ThroughSeq {
		return ErrBotConflict
	}
	valid, err := w.validAgentSummaryAnchor(s.ConversationID, s.ThroughSeq)
	if err != nil || !valid {
		return errOrConflict(err)
	}
	s.Version = ev.Seq
	return w.agentExec(`INSERT INTO bot_agent_summaries(conversation_id,through_seq,record) VALUES(?,?,?)`, s.ConversationID, s.ThroughSeq, agentRecordJSON(s))
}

// Only durable facts bound to this P3 child can advance the watermark. Each
// event kind uses its own projected scope instead of trusting an arbitrary
// task ID on the event envelope or a sequence supplied by the summarizer.
func (w *Writer) validAgentSummaryAnchor(conversationID string, seq int64) (bool, error) {
	var valid bool
	err := w.tx.QueryRowContext(w.ctx, `WITH scope AS (
 SELECT a.id AS agent, a.task_id AS task, a.bot_id AS bot, a.copy_id AS copy, c.id AS child,
        c.thread_id AS child_thread, x.thread_id AS work_thread, x.project_id AS project
 FROM bot_agent_sessions a JOIN conversations c ON c.id=a.conversation_id
 JOIN auto_work x ON x.id=a.task_id
 WHERE c.id=? AND c.kind='agent' AND c.subject_id=a.task_id AND c.bot_id=a.bot_id AND x.bot_id=a.bot_id
 AND x.execution_protocol=? AND x.project_id=json_extract(a.record,'$.ProjectID')
 )
 SELECT EXISTS(SELECT 1 FROM scope s JOIN bot_messages m ON m.conversation_id=s.child WHERE m.message_seq=?)
 OR EXISTS(SELECT 1 FROM scope s JOIN events e ON e.seq=? WHERE CASE
 WHEN e.type IN (?,?) THEN e.task_id=s.task AND (e.thread_id IS NULL OR e.thread_id IN (s.child_thread,s.work_thread))
 WHEN e.type IN (?,?) THEN e.task_id=s.task AND json_extract(e.payload,'$.value.TaskID')=s.task AND json_extract(e.payload,'$.value.ProjectID')=s.project
 WHEN e.type=? THEN e.task_id=s.task AND json_extract(e.payload,'$.TaskID')=s.task
 WHEN e.type=? THEN EXISTS(SELECT 1 FROM bot_agent_checkpoints p WHERE p.seq=e.seq AND p.copy_id=s.copy)
 WHEN e.type=? THEN json_extract(e.payload,'$.value.ProjectID')=s.project
  AND s.task IN (json_extract(e.payload,'$.value.TaskLo'),json_extract(e.payload,'$.value.TaskHi'))
 WHEN e.type=? THEN e.task_id=s.task AND json_extract(e.payload,'$.value.ID')=s.agent AND json_extract(e.payload,'$.value.ConversationID')=s.child
 WHEN e.type IN (?,?,?,?) THEN json_extract(e.payload,'$.AgentID')=s.agent
 WHEN e.type=? THEN EXISTS(SELECT 1 FROM bot_agent_asks q JOIN bot_messages m ON m.id=q.message_id
  WHERE q.agent_id=s.agent AND m.conversation_id=s.child AND q.message_id=json_extract(e.payload,'$.value.MessageID')
  AND json_extract(e.payload,'$.value.AgentID')=s.agent)
 WHEN e.type=? THEN json_extract(e.payload,'$.bot_id')=s.bot AND json_extract(e.payload,'$.task_id')=s.task
  AND json_extract(e.payload,'$.conversation_id')=s.child
 ELSE 0 END)`, conversationID, BotAgentWorkProtocol, seq, seq,
		event.TaskStatus, event.TaskReviewed, event.BotAgentMergePut, event.BotAgentCopyPut, event.BotAgentPublishSeen,
		event.BotAgentCheckpoint, event.BotAgentWarningPut, event.BotAgentSessionPut,
		event.BotAgentPromptBegun, event.BotAgentPromptState, event.BotAgentResumeBegun, event.BotAgentResumeState,
		event.BotAgentAskPut, event.BotTeamChanged).Scan(&valid)
	return valid, err
}
