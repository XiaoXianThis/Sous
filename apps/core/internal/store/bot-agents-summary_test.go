package store

import (
	"errors"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestBotAgentSummaryWatermarksUseScopedDurableFacts(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "other", "b", true))
	sibling := f.task(t, "p", "sibling", true)
	advance := func(w *Writer, seq int64) error {
		old, err := readAgentSummary(w.ctx, w.tx, a.ConversationID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		return w.PutAgentSummary(AgentSummary{ConversationID: a.ConversationID, ThroughSeq: seq, PreviousSeq: old.ThroughSeq,
			SourceHash: "summary-hash", Summary: "scoped progress"}, old.Version)
	}
	botWrite(t, f.st, func(w *Writer) error { return advance(w, a.Version) }) // Session state, not a bot message.
	var verified, expired int64
	botWrite(t, f.st, func(w *Writer) error {
		review := event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: true})
		review.TaskID = a.TaskID
		stored, err := w.Append(review)
		if err != nil {
			return err
		}
		verified = stored.Seq
		return advance(w, verified) // Reads the review appended in this same writer.
	})
	botWrite(t, f.st, func(w *Writer) error {
		turn, err := w.BeginAgentPrompt(messagingPrompt(a, "summary-prompt"))
		if err != nil {
			return err
		}
		if err := w.SetAgentPromptState(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "blocked"); err != nil {
			return err
		}
		turn, err = w.AgentPromptByKey(a.ID, turn.Key)
		if err != nil {
			return err
		}
		return advance(w, turn.Version)
	})
	botWrite(t, f.st, func(w *Writer) error {
		thread := a.ConversationID + "-thread"
		ask := AskState{AgentID: a.ID, MessageID: "summary-ask", Wait: true, Deadline: f.now + 60000, OnExpire: "close", State: "open"}
		base := botEvent(event.MessageAssistant, event.ActorSystem, thread, f.now, event.MessagePayload{MessageID: ask.MessageID, Content: "question"})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{ConversationID: a.ConversationID, MessageID: ask.MessageID,
			From: "agent:" + a.ID, Origin: "agent", Kind: "ask", Wait: true, Deadline: ask.Deadline, ExpiresAction: ask.OnExpire,
			Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}}}); err != nil {
			return err
		}
		if err := w.PutAgentAsk(ask, 0); err != nil {
			return err
		}
		ask, err := w.AgentAsk(ask.MessageID)
		if err != nil {
			return err
		}
		ask.State = "expired"
		expired, err = w.appendAgentFact(event.BotAgentAskPut, "", ask.Deadline, agentChange[AskState]{ask, ask.Version})
		if err != nil {
			return err
		}
		return advance(w, expired)
	})
	old, err := f.st.LatestAgentSummary(t.Context(), a.ConversationID)
	if err != nil || old.ThroughSeq != expired || old.PreviousSeq <= verified || old.Version <= expired {
		t.Fatalf("summary did not advance through verified/blocked/expired facts: %+v %v", old, err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		foreign := []event.Event{
			event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: true}),
			event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: true}),
			event.New(event.TaskReviewed, event.ActorSupervisor, b.ConversationID+"-thread", event.TaskReviewedPayload{Pass: true}),
			event.New(event.BotTeamChanged, event.ActorSystem, "", event.BotTeamChangedPayload{BotID: a.BotID, TaskID: a.TaskID, ConversationID: b.ConversationID}),
			event.New(event.BotQuotaChanged, event.ActorSystem, "", event.BotQuotaChangedPayload{PoolID: a.Pool.PoolID, Reason: "available"}),
		}
		foreign[0].TaskID, foreign[1].TaskID, foreign[2].TaskID = b.TaskID, sibling.TaskID, a.TaskID
		for _, ev := range foreign {
			stored, err := w.Append(ev)
			if err != nil {
				return err
			}
			if err := advance(w, stored.Seq); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("out-of-scope event %s at %d became an anchor: %v", stored.Type, stored.Seq, err)
			}
		}
		for _, seq := range []int64{verified, expired, old.Version} {
			if err := advance(w, seq); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("regressing, unchanged, or self-generated watermark %d accepted: %v", seq, err)
			}
		}
		return nil
	})
	if got, err := f.st.LatestAgentSummary(t.Context(), a.ConversationID); err != nil || got != old {
		t.Fatalf("rejected anchors changed the summary: %+v %v", got, err)
	}
}
