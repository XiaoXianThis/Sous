package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/leadagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

func desktopBotChatEnabled(nativeAuth bool) bool {
	return nativeAuth && os.Getenv("SOUS_BOT_CHAT") != "0"
}

func desktopBotAgentsEnabled(nativeAuth bool) bool {
	return nativeAuth && os.Getenv("SOUS_BOT_AGENTS") != "0"
}

func desktopLead(d hub.AgentDeps, options leadagent.Options, slots ...store.PoolBinding) (hub.AgentModule, error) {
	if !d.Log.Store.BotChatEnabled() {
		return leadagent.New(d, options)
	}
	if d.BotPermissions == nil {
		return hub.AgentModule{}, botchat.ErrDenied
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	router := &botchat.Router{Log: d.Log, Now: now}
	if d.AgentTools != nil && d.BotRouter != nil {
		router = d.BotRouter
	}
	toolOptions := leadagent.BotToolOptions{
		Permissions: d.BotPermissions, Now: now, Handlers: botRoutingTools(router, d.BotPermissions),
	}
	if d.AgentTools != nil {
		toolOptions.AgentQuestions = d.BotRouter
	}
	if d.BotBridge != nil {
		toolOptions.Handlers["delegate"] = botwork.DelegateHandler(d.BotBridge)
		toolOptions.AuthorizeDelegate = d.BotBridge.AuthorizeDelegate
		toolOptions.Plan.Start = d.BotBridge.StartPlan
	}
	tools := leadagent.NewBotTools(d, toolOptions)
	if _, ok := tools.(supervisor.BotReplayChecker); !ok {
		return hub.AgentModule{}, errors.New("bot tools must revalidate committed steps")
	}
	var summaryLoop func(context.Context, *supervisor.Supervisor)
	if len(slots) > 0 {
		summaryLoop = d.AgentSummaryLoop(slots[0])
	}
	drivers := make(map[string]supervisor.TurnDriver)
	if d.AutoWork != nil {
		drivers[botdriver.DriverCodex] = supervisor.CodexDriver{Guest: d.AutoWork.BotGuest}
	}
	m, err := leadagent.NewBot(d, options, supervisor.BotOptions{
		CollaborationHourlyLimit: d.Config.CollaborationHourlyLimit,
		// Claim from the same router that delivers agent asks so both sides
		// apply the current holder and agent-messaging gates.
		Inbox: router,
		Tools: tools, AgentTools: d.AgentTools, AgentSummaries: summaryLoop, Permissions: d.BotPermissions, Drivers: drivers,
		Roots: func(ctx context.Context, t supervisor.BotTurnContext) (supervisor.BotRoots, error) {
			var roots supervisor.BotRoots
			if d.BotBridge != nil && t.Authorization.ProjectID != "" {
				epoch, err := d.AutoWork.BotDirectoryEpoch(ctx, t.Authorization.ProjectID)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return roots, err
				}
				roots.DirectoryEpoch = epoch
				if epoch != 0 {
					// These IDs come from B's claimed instruction deliveries. E
					// revalidates author, route and scope in the tool's writer.
					roots.GrantIDs = slices.Clone(t.Authorization.InstructionIDs)
				}
			}
			return roots, nil
		},
		Replies: supervisor.BotReplyFunc(func(ctx context.Context, w *store.Writer, r supervisor.BotReply) error {
			conv, err := botOutputConversation(w, r.Turn.Conversation, r.To)
			if err != nil {
				return err
			}
			at := *router
			at.Now = func() time.Time { return time.UnixMilli(r.At) }
			_, err = at.AppendOutput(ctx, w, botchat.Output{MessageID: r.MessageID, ConversationID: conv.ID,
				Actor: botActor(r.Turn), To: r.To, ReplyToID: r.ReplyToID, Kind: botchat.KindChat, Body: r.Text})
			return err
		}),
	})
	m.BotChat = err == nil
	return m, err
}

func botActor(t supervisor.BotTurnContext) botchat.Actor {
	return botchat.Actor{Kind: botchat.ActorBot, ID: t.Authorization.BotID}
}

func botOutputConversation(w *store.Writer, own store.Conversation, to string) (store.Conversation, error) {
	if to == "user" {
		return own, nil
	}
	id, ok := strings.CutPrefix(to, "bot:")
	if !ok || id == own.BotID || (id != event.BotSupervisorID && own.BotID != event.BotSupervisorID) {
		return store.Conversation{}, botchat.ErrDenied
	}
	c, err := w.BotMainConversation(id)
	if err != nil {
		return c, err
	}
	b, err := w.Bot(c.BotID)
	if err != nil {
		return c, err
	}
	if c.ArchivedAt != 0 || b.ArchivedAt != 0 {
		return c, botchat.ErrArchived
	}
	return c, nil
}

type botRouteWrite func() (botchat.PostedMessage, error)

// Resolve preflights the business target without writing. D revalidates it
// when executing, inside the same writer as the durable tool-step ledger.
func botRoutingHandler[T any](receipt func(context.Context, *store.Writer, botchat.PostedMessage) (string, error), resolve func(context.Context, *store.Writer, supervisor.BotTurnContext, *T, bool) (botRouteWrite, error)) leadagent.BotToolHandler {
	prepare := func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, v any, replay bool) (botRouteWrite, error) {
		args, ok := v.(*T)
		if !ok {
			return nil, botchat.ErrInvalid
		}
		return resolve(ctx, w, t, args, replay)
	}
	return leadagent.BotToolHandler{
		Check: func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, v any) error {
			_, err := prepare(ctx, w, t, v, false)
			return err
		},
		CheckReplay: func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, _ supervisor.BotStepKey, v any) error {
			_, err := prepare(ctx, w, t, v, true)
			return err
		},
		Execute: func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, _ supervisor.BotStepKey, v any) (supervisor.BotToolOutcome, error) {
			write, err := prepare(ctx, w, t, v, false)
			if err != nil {
				return supervisor.BotToolOutcome{}, err
			}
			posted, err := write()
			if err != nil {
				return supervisor.BotToolOutcome{}, err
			}
			out := supervisor.BotToolOutcome{EffectRef: posted.MessageID}
			if receipt != nil {
				out.Content, err = receipt(ctx, w, posted)
			} else {
				var raw []byte
				raw, err = json.Marshal(posted)
				out.Content = string(raw)
			}
			return out, err
		},
	}
}

func botRoutingTools(r *botchat.Router, permissions func(context.Context, store.Bot) (botchat.BotPerms, error)) map[string]leadagent.BotToolHandler {
	output := func(ctx context.Context, w *store.Writer, out botchat.Output) botRouteWrite {
		return func() (botchat.PostedMessage, error) { return r.AppendOutput(ctx, w, out) }
	}
	resolveControl := func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, req botchat.ControlRequest, replay bool) (botRouteWrite, error) {
		d, err := w.BotDelegation(req.DelegationID)
		if err != nil {
			return nil, err
		}
		if t.Authorization.BotID != event.BotSupervisorID || d.Issuer != "bot:"+t.Authorization.BotID || d.Assignee != "bot:"+d.BotID {
			return nil, botchat.ErrDenied
		}
		if _, err := botOutputConversation(w, t.Conversation, d.Assignee); err != nil {
			return nil, err
		}
		state := string(botchat.DelegationActive)
		if replay && req.Kind == botchat.KindStop {
			state = string(botchat.DelegationStopped)
		}
		if d.State != state || d.ExpiresAt <= r.Now().UnixMilli() {
			return nil, botchat.ErrStaleVersion
		}
		if err := checkBotToolRefs(w, t.Conversation.ID, req.Refs); err != nil {
			return nil, err
		}
		req.Actor, req.ExpectedRevision = botActor(t), d.Revision
		return func() (botchat.PostedMessage, error) { return r.AppendControl(ctx, w, req) }, nil
	}
	return map[string]leadagent.BotToolHandler{
		"send": botRoutingHandler(r.SendReceipt, func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, a *botchat.SendArgs, _ bool) (botRouteWrite, error) {
			c, err := botOutputConversation(w, t.Conversation, a.To)
			if errors.Is(err, botchat.ErrDenied) || errors.Is(err, botchat.ErrArchived) || errors.Is(err, store.ErrNotFound) {
				return nil, botchat.RefuseTool(botchat.RefusalRecipientUnavailable, err)
			}
			if err != nil {
				return nil, err
			}
			if c.BotID != t.Authorization.BotID {
				// Cross-bot sends cannot expose a reference private to either timeline.
				if len(a.Refs) != 0 || len(a.About) != 0 {
					return nil, botchat.ErrScopeConflict
				}
				if t.Authorization.BotID == event.BotSupervisorID {
					var allowed bool
					if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_delegations
						WHERE bot_id=? AND issuer=? AND assignee=? AND state='active' AND expires_at>?)`, c.BotID, "bot:sup", a.To, r.Now().UnixMilli()).Scan(&allowed); err != nil {
						return nil, err
					}
					if !allowed {
						return nil, botchat.RefuseTool(botchat.RefusalNoActiveDelegation, botchat.ErrDenied)
					}
				}
			}
			if err := checkBotToolRefs(w, c.ID, a.Refs); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil, botchat.RefuseTool(botchat.RefusalInvalidReference, err)
				}
				return nil, err
			}
			about := make([]event.BotObject, len(a.About))
			for i, ref := range a.About {
				about[i] = event.BotObject{Type: string(ref.Type), ID: ref.ID}
			}
			return output(ctx, w, botchat.Output{ConversationID: c.ID, Actor: botActor(t), To: a.To, Kind: a.Kind, Body: a.Body,
				Refs: a.Refs, About: about, Urgent: a.Urgent, Notify: a.To == "user"}), nil
		}),
		"ask": botRoutingHandler(nil, func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, a *botchat.AskArgs, _ bool) (botRouteWrite, error) {
			if err := checkBotToolRefs(w, t.Conversation.ID, a.Refs); err != nil {
				return nil, err
			}
			return output(ctx, w, botchat.Output{ConversationID: t.Conversation.ID, Actor: botActor(t), To: a.To, Kind: botchat.KindAsk,
				Body: a.Question, Options: a.Options, Refs: a.Refs, Urgent: a.Urgent, Wait: a.Wait, Deadline: a.Deadline, OnExpire: a.OnExpire, Notify: true}), nil
		}),
		"reply": botRoutingHandler(nil, func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, a *botchat.ReplyArgs, replay bool) (botRouteWrite, error) {
			m, err := w.ResolveMessage(t.Conversation.ID, a.Ref)
			if err != nil {
				return nil, err
			}
			var received bool
			if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_inbox WHERE message_id=? AND recipient=? AND copy=0)`, m.ID, "bot:"+t.Authorization.BotID).Scan(&received); err != nil || !received {
				return nil, botchat.ErrDenied
			}
			if !replay && m.BotKind == string(botchat.KindAsk) && m.Deadline <= r.Now().UnixMilli() {
				return nil, botchat.ErrStaleVersion
			}
			c, err := botOutputConversation(w, t.Conversation, m.From)
			if err != nil {
				return nil, err
			}
			return output(ctx, w, botchat.Output{ConversationID: c.ID, Actor: botActor(t), To: m.From, Kind: botchat.KindChat, Body: a.Body, ReplyToID: m.ID}), nil
		}),
		"handoff": botRoutingHandler(r.HandoffReceipt, func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, a *botchat.HandoffArgs, _ bool) (botRouteWrite, error) {
			if t.Authorization.BotID != event.BotSupervisorID {
				return nil, botchat.ErrDenied
			}
			c, err := botOutputConversation(w, t.Conversation, a.To)
			if err != nil || c.ID == t.Conversation.ID {
				return nil, botchat.ErrDenied
			}
			b, err := w.Bot(t.Authorization.BotID)
			if err != nil {
				return nil, err
			}
			p, err := permissions(ctx, b)
			target, targetErr := w.Bot(c.BotID)
			if err != nil || targetErr != nil || !slices.Contains(p.Projects, target.ProjectID) {
				return nil, botchat.ErrDenied
			}
			m, err := w.ResolveMessage(t.Conversation.ID, a.MessageID)
			if err != nil || m.Legacy || m.From != "user" || m.Origin != "user" || m.OriginalMessageID != "" || m.BotKind == "steer" || m.BotKind == "stop" {
				return nil, botchat.ErrDenied
			}
			var instruction bool
			if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_inbox i JOIN events e ON e.seq=i.message_seq
				WHERE i.message_id=? AND i.recipient='bot:sup' AND i.copy=0 AND i.authority='instruction' AND e.actor='user' AND e.type='message.user')`, m.ID).Scan(&instruction); err != nil || !instruction {
				return nil, botchat.ErrDenied
			}
			return func() (botchat.PostedMessage, error) {
				return r.AppendHandoff(ctx, w, t.Conversation.ID, botActor(t), *a)
			}, nil
		}),
		"steer": botRoutingHandler(nil, func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, a *botchat.SteerArgs, replay bool) (botRouteWrite, error) {
			var deadline time.Time
			if a.Deadline != nil {
				deadline = time.UnixMilli(*a.Deadline)
			}
			return resolveControl(ctx, w, t, botchat.ControlRequest{Kind: botchat.KindSteer, DelegationID: a.DelegationID, Body: a.Body,
				Refs: a.Refs, Scope: a.Scope, Deadline: deadline}, replay)
		}),
		"stop": botRoutingHandler(nil, func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, a *botchat.StopArgs, replay bool) (botRouteWrite, error) {
			return resolveControl(ctx, w, t, botchat.ControlRequest{Kind: botchat.KindStop, DelegationID: a.DelegationID, Body: a.Reason}, replay)
		}),
	}
}

func checkBotToolRefs(w *store.Writer, conversationID string, refs []string) error {
	for _, id := range refs {
		if _, err := w.ResolveMessage(conversationID, id); err != nil {
			return err
		}
	}
	return nil
}
