package store

import "github.com/XiaoXianThis/Sous/apps/core/internal/event"

const agentProgressSchema = `CREATE TABLE bot_agent_progress (
 task_id TEXT PRIMARY KEY REFERENCES auto_work(id),
 agent_id TEXT NOT NULL REFERENCES bot_agent_sessions(id),
 turn_no INTEGER NOT NULL,
 stage TEXT NOT NULL CHECK(stage IN ('agent_started','agent_working','terminal_wait_timeout','agent_terminal')),
 last_activity_at INTEGER NOT NULL
);`

const (
	AgentProgressStarted  = "agent_started"
	AgentProgressWorking  = "agent_working"
	AgentProgressStalled  = "terminal_wait_timeout"
	AgentProgressTerminal = "agent_terminal"
)

type agentProgress struct {
	AgentID                    string
	TurnNo, Epoch, Incarnation int64
	Stage                      string
}

// RecordAgentProgress records telemetry only. It cannot accept a delivery,
// release a lease, or change the execution or approval state.
func (w *Writer) RecordAgentProgress(ref AgentRef, turn PromptIntent, stage string) error {
	_, err := w.appendAgentFact(event.BotAgentProgress, ref.TaskID, 0, agentProgress{ref.ID, turn.TurnNo, ref.RuntimeEpoch, ref.SessionIncarnation, stage})
	return err
}

func projectAgentProgress(w *Writer, ev event.Event, p agentProgress) error {
	switch p.Stage {
	case AgentProgressStarted, AgentProgressWorking, AgentProgressStalled, AgentProgressTerminal:
	default:
		return ErrBotConflict
	}
	var matches bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_sessions a JOIN bot_agent_turns t ON t.agent_id=a.id
	 WHERE a.task_id=? AND a.id=? AND t.turn_no=? AND t.intent_key<>'launch-anchor'
	 AND json_extract(a.record,'$.RuntimeEpoch')=? AND json_extract(a.record,'$.SessionIncarnation')=?
	 AND json_extract(t.record,'$.RuntimeEpoch')=? AND json_extract(t.record,'$.SessionIncarnation')=?)`,
		ev.TaskID, p.AgentID, p.TurnNo, p.Epoch, p.Incarnation, p.Epoch, p.Incarnation).Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return ErrBotConflict
	}
	at := ev.TS
	if p.Stage != AgentProgressStarted && p.Stage != AgentProgressWorking {
		at = 0
	}
	_, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_agent_progress(task_id,agent_id,turn_no,stage,last_activity_at) VALUES(?,?,?,?,?)
	 ON CONFLICT(task_id) DO UPDATE SET agent_id=excluded.agent_id,turn_no=excluded.turn_no,stage=excluded.stage,
	 last_activity_at=CASE WHEN excluded.last_activity_at>0 THEN excluded.last_activity_at
	 WHEN excluded.turn_no=bot_agent_progress.turn_no AND excluded.agent_id=bot_agent_progress.agent_id THEN bot_agent_progress.last_activity_at ELSE 0 END
	 WHERE excluded.agent_id=bot_agent_progress.agent_id AND (excluded.turn_no>bot_agent_progress.turn_no OR
	 (excluded.turn_no=bot_agent_progress.turn_no AND bot_agent_progress.stage<>'agent_terminal'))`, ev.TaskID, p.AgentID, p.TurnNo, p.Stage, at)
	return err
}
