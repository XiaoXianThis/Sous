package botchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// ErrAskAnswered also classifies as a stale mutation for HTTP callers that
// have not been wired to expose the more precise code yet.
var ErrAskAnswered = fmt.Errorf("ask_already_answered: %w", ErrStaleVersion)

func checkAgentAskOpen(ask store.AskState, now time.Time) error {
	if ask.State == "answered" {
		return ErrAskAnswered
	}
	if ask.State != "open" || ask.Deadline <= now.UnixMilli() {
		return ErrStaleVersion
	}
	return nil
}

// ReplyAgentAsk is the narrow P3 arm of the lead's reply tool. The bot and
// source are the authenticated active turn, not tool arguments. The ref must
// point to its actual delivered notice, not a guessed child message ID.
// The P2 reply handler remains responsible for references not handled here.
func (r *Router) ReplyAgentAsk(ctx context.Context, w *store.Writer, botID, conversationID string, args ReplyArgs, execute bool) (PostedMessage, bool, error) {
	var out PostedMessage
	if !r.agentMessagingEnabled() || botID == SupervisorID {
		return out, false, nil
	}
	notice, err := w.ResolveMessage(conversationID, args.Ref)
	if errors.Is(err, store.ErrNotFound) {
		return out, false, nil
	}
	if err != nil {
		return out, true, err
	}
	var f MessageFlags
	if len(notice.Flags) > 0 {
		if err := json.Unmarshal(notice.Flags, &f); err != nil {
			return out, true, err
		}
	}
	if !f.AgentAskNotice {
		return out, false, nil
	}
	if !validText(args.Body, maxMessageRunes) || notice.Legacy || notice.From != "system" || notice.BotKind != string(KindInfo) || !slices.Equal(notice.Refs, []string{f.AgentAskID}) ||
		!f.AgentAskRemind && notice.Content != AgentAskNoticeText || f.AgentAskRemind && notice.Content != AgentAskRemindText {
		return out, true, ErrDenied
	}
	main, err := w.BotMainConversation(botID)
	if err != nil {
		return out, true, err
	}
	if main.ID != conversationID {
		return out, true, store.ErrNotFound
	}
	bot := Actor{Kind: ActorBot, ID: botID}
	if err := requireRow(ctx, w, `SELECT EXISTS(SELECT 1 FROM bot_inbox WHERE message_id=? AND recipient=? AND copy=0
		AND authority='data' AND state IN ('delivered','read','replied'))`, notice.ID, participant(bot)); err != nil {
		return out, true, err
	}
	if f.AgentAskRemind {
		return out, true, ErrStaleVersion
	}
	db, err := r.agentLedger(w)
	if err != nil {
		return out, true, err
	}
	ask, err := db.AgentAsk(f.AgentAskID)
	if err != nil {
		return out, true, err
	}
	a, err := db.Agent(ask.AgentID)
	if err != nil {
		return out, true, err
	}
	if a.BotID != botID {
		return out, true, store.ErrNotFound
	}
	c, err := r.agentConversation(w, a)
	if err != nil {
		return out, true, err
	}
	q, err := w.ResolveMessage(c.ID, ask.MessageID)
	if err != nil {
		return out, true, err
	}
	agent := Actor{Kind: ActorAgent, ID: a.ID}
	if q.Legacy || q.From != participant(agent) || q.BotKind != string(KindAsk) {
		return out, true, ErrDenied
	}
	now := r.now()
	if q, err := w.CollaborationQuestion(ask.MessageID); err == nil {
		if q.Holder != botID || q.State != "open" || q.Deadline != nil && *q.Deadline <= now.UnixMilli() {
			return out, true, ErrStaleVersion
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return out, true, err
	}
	if err := checkAgentAskOpen(ask, now); err != nil {
		return out, true, err
	}
	if _, err := r.authorizeAgent(ctx, w, a, AgentSend, now); err != nil {
		return out, true, err
	}
	mode := r.Agents.defaultDelivery(a)
	if mode == "" {
		return out, true, ErrUnsupportedDelivery
	}
	if !execute {
		return out, true, nil
	}

	// The child ask's bot route is a copy, so this narrower answer association
	// does not use the P2 reply_to receipt path for actual incoming messages.
	out, err = appendMessage(ctx, w, now, c, bot, event.MessagePayload{Content: args.Body}, event.BotMessageRoutedPayload{
		MessageID: ids.New(), Kind: string(KindChat), Refs: []string{ask.MessageID}, Delivery: string(mode),
		Flags:  encodeFlags(MessageFlags{AgentAskID: ask.MessageID}),
		Routes: []event.BotRoute{inboxRoute(bot, agent, RouteDirect, KindChat, false, now, bot)},
	})
	if err != nil {
		return out, true, err
	}
	if err := r.commitAgentAnswer(ctx, w, db, ask, out.MessageID, now); err != nil {
		return out, true, err
	}
	return out, true, nil
}

func (r *Router) commitAgentAnswer(ctx context.Context, w *store.Writer, db AgentLedger, ask store.AskState, answerID string, now time.Time) error {
	ask.State, ask.AnswerMessageID = "answered", answerID
	if err := db.PutAgentAsk(ask, ask.Version); err != nil {
		return err
	}
	if q, err := w.CollaborationQuestion(ask.MessageID); err == nil {
		if err := w.FinishCollaborationQuestion(q.SourceID, q.Holder, "answered", now); err != nil {
			return err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return closeTodo(ctx, w, now, TodoAsk, ask.MessageID)
}
