package botchat

import (
	"context"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (r *Router) appendAgentAsk(ctx context.Context, w *store.Writer, db AgentLedger, c store.Conversation, a store.AgentRef, args mcpArgs, now, grantDeadline time.Time) (string, error) {
	deadline := min(args.Deadline, grantDeadline.UnixMilli(), now.Add(MaxAgentAskWait).UnixMilli())
	if !validExpiry(deadline, args.OnExpire, now.UnixMilli()) {
		return "", ErrInvalid
	}
	p4 := r.CollaborationQuestions
	if p4 {
		deadline = grantDeadline.UnixMilli()
	}
	if args.Wait {
		var blocked bool
		if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b
   WHERE b.conversation_id=? AND b.sender=? AND b.kind='ask' AND b.wait=1 AND (
   EXISTS(SELECT 1 FROM bot_todos t WHERE t.source_id=b.id AND t.kind='ask' AND t.closed_at=0) OR
   EXISTS(SELECT 1 FROM bot_collaboration_questions q WHERE q.source_id=b.id AND q.state='open')))`, c.ID, "agent:"+a.ID).Scan(&blocked); err != nil {
			return "", err
		}
		if blocked {
			return "", ErrAskPending
		}
	}
	agent, owner, bot := Actor{Kind: ActorAgent, ID: a.ID}, Actor{Kind: ActorUser, ID: "user"}, Actor{Kind: ActorBot, ID: a.BotID}
	routes := []event.BotRoute{inboxRoute(agent, bot, RouteCC, KindAsk, false, now, Actor{})}
	if !p4 {
		routes = append(routes, inboxRoute(agent, owner, RouteDirect, KindAsk, false, now, Actor{}))
	}
	out, err := appendMessage(ctx, w, now, c, agent, event.MessagePayload{Content: args.Question, Options: args.Options, Notify: true}, event.BotMessageRoutedPayload{
		MessageID: ids.New(), Kind: string(KindAsk), Refs: args.Refs, Wait: args.Wait, Deadline: deadline, ExpiresAction: args.OnExpire,
		Flags: encodeFlags(MessageFlags{Presentation: "todo"}), Routes: routes,
	})
	if err != nil {
		return "", err
	}
	if p4 {
		if _, err := w.BeginCollaborationQuestion(out.MessageID, c, "", participant(agent), true, now); err != nil {
			return "", err
		}
	}
	ask := store.AskState{AgentID: a.ID, MessageID: out.MessageID, Wait: args.Wait, Deadline: deadline, OnExpire: args.OnExpire, State: "open"}
	if err := db.PutAgentAsk(ask, 0); err != nil {
		return "", err
	}

	return out.MessageID, notifyAgentAsk(ctx, w, now, c, out.MessageID, false)
}

const (
	AgentAskNoticeText = "子 agent 提问，待回答"
	AgentAskRemindText = "子 agent 提问仍待回答"
)

// The wake anchors the real question. The bot context resolves the ref and
// supplies a bounded data part; the main timeline never stores the wording.
func notifyAgentAsk(ctx context.Context, w *store.Writer, now time.Time, c store.Conversation, ref string, expired bool) error {
	main, err := w.BotMainConversation(c.BotID)
	if err != nil {
		return err
	}
	if err := activeConversation(w, main); err != nil {
		return err
	}
	body := AgentAskNoticeText
	if expired {
		body = AgentAskRemindText
	}
	system, bot := Actor{Kind: ActorSystem, ID: "system"}, Actor{Kind: ActorBot, ID: c.BotID}
	_, err = appendMessage(ctx, w, now, main, system, event.MessagePayload{Content: body}, event.BotMessageRoutedPayload{
		MessageID: ids.New(), Kind: string(KindInfo), Refs: []string{ref}, Urgent: true,
		Flags:  encodeFlags(MessageFlags{Presentation: "event", AgentAskID: ref, AgentAskNotice: true, AgentAskRemind: expired}),
		Routes: []event.BotRoute{inboxRoute(system, bot, RouteDirect, KindInfo, true, now, Actor{})},
	})
	return err
}

func (r *Router) finishAgentAsk(ctx context.Context, w *store.Writer, db AgentLedger, c store.Conversation, ask store.AskState, state, reason string, now time.Time) error {
	if ask.State != "open" {
		return nil
	}
	ask.State = state
	if err := db.PutAgentAsk(ask, ask.Version); err != nil {
		return err
	}
	if q, err := w.CollaborationQuestion(ask.MessageID); err == nil {
		if q.State == "open" {
			if err := w.FinishCollaborationQuestion(q.SourceID, q.OwnerBot, "closed", now); err != nil {
				return err
			}
		}
		return closeTodoWithReason(ctx, w, now, TodoAsk, ask.MessageID, reason)
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := closeTodoWithReason(ctx, w, now, TodoAsk, ask.MessageID, reason); err != nil {
		return err
	}
	if state != "expired" || ask.OnExpire != "remind_once" {
		return nil
	}
	err := notifyAgentAsk(ctx, w, now, c, ask.MessageID, true)
	if errors.Is(err, ErrArchived) {
		return nil
	}
	return err
}

// closeAgentAsks is for a stop/revocation, not a transient disconnection.
func (r *Router) closeAgentAsks(ctx context.Context, w *store.Writer, db AgentLedger, c store.Conversation, agentID, reason string, now time.Time) error {
	rows, err := w.Tx().QueryContext(ctx, `SELECT source_id FROM bot_todos WHERE conversation_id=? AND kind='ask' AND closed_at=0 UNION SELECT source_id FROM bot_collaboration_questions WHERE conversation_id=? AND state='open' ORDER BY source_id`, c.ID, c.ID)
	if err != nil {
		return err
	}
	ids, err := readIDs(rows)
	if err != nil {
		return err
	}
	for _, id := range ids {
		ask, err := db.AgentAsk(id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if ask.AgentID != agentID {
			return ErrDenied
		}
		state, code := "closed", reason
		if ask.Deadline <= now.UnixMilli() {
			state, code = "expired", ""
		}
		if err := r.finishAgentAsk(ctx, w, db, c, ask, state, code, now); err != nil {
			return err
		}
	}
	return nil
}

// CloseAgentQuestions is a trusted terminal/revocation signal from the task
// owner, bound to the exact runtime. Do not call it for a dropped RPC.
func (r *Router) CloseAgentQuestions(ctx context.Context, b AgentBinding) error {
	_, err := r.Log.Write(ctx, func(w *store.Writer) error {
		db, err := r.agentLedger(w)
		if err != nil {
			return err
		}
		a, err := boundAgent(db, b)
		if err != nil {
			return err
		}
		c, err := w.Conversation(a.ConversationID)
		if err != nil {
			return err
		}
		return r.closeAgentAsks(ctx, w, db, c, a.ID, "", r.now())
	})
	return err
}
