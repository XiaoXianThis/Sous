package store

import (
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestAgentProgressIsDurableAndDoesNotSettleThePrompt(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "review", true))
	var turn PromptIntent
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		turn, err = w.BeginAgentPrompt(messagingPrompt(a, "observed"))
		return err
	})
	var last int64
	for _, step := range []struct {
		stage string
		at    int64
	}{{AgentProgressStarted, 100}, {AgentProgressWorking, 200}, {AgentProgressStalled, 300}, {AgentProgressWorking, 400}, {AgentProgressTerminal, 500}} {
		botWrite(t, f.st, func(w *Writer) error {
			_, err := w.appendAgentFact(event.BotAgentProgress, a.TaskID, step.at, agentProgress{a.ID, turn.TurnNo, a.RuntimeEpoch, a.SessionIncarnation, step.stage})
			return err
		})
		if step.stage == AgentProgressWorking || step.stage == AgentProgressStarted {
			last = step.at
		}
		var stage string
		var at int64
		if err := f.st.db.QueryRow(`SELECT stage,last_activity_at FROM bot_agent_progress WHERE task_id=?`, a.TaskID).Scan(&stage, &at); err != nil || stage != step.stage || at != last {
			t.Fatalf("progress: %s at %d, want %s at %d: %v", stage, at, step.stage, last, err)
		}
	}
	var state string
	if err := f.st.db.QueryRow(`SELECT state FROM bot_agent_turns WHERE agent_id=? AND turn_no=?`, a.ID, turn.TurnNo).Scan(&state); err != nil || state != "intended" {
		t.Fatalf("telemetry mutated the actual prompt: %s %v", state, err)
	}
	if live, err := f.st.ActiveResourceLeases(t.Context()); err != nil || len(live) != 1 {
		t.Fatalf("telemetry changed execution capacity: %+v %v", live, err)
	}
}
