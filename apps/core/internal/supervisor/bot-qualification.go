//go:build sous_bot_live_test

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// QualifyCodexTurn is compiled only for the local qualification harness. It
// attempts exactly one turn on an isolated ledger, with one harmless reply
// tool and no dispatch loop, real workspace bindings, or allowlist changes.
func QualifyCodexTurn(ctx context.Context, log *eventlog.Log, p provider.Provider, model string, role botchat.Role, guest botdriver.Guest, allowModel func() bool) error {
	f, err := seedCodexQualification(ctx, log, role)
	if err != nil {
		return err
	}
	s := f.supervisor(p, model, qualificationCodex{guest, allowModel})
	s.ctx = ctx
	if ran, _, err := s.nextBotTurn(ctx, f.botID); err != nil || !ran {
		return errors.New("qualification turn did not run to completion")
	}
	turn, err := log.Store.LatestBotTurn(ctx, f.botID)
	if err != nil {
		return errors.New("qualification turn missing from ledger")
	}
	if turn.State != "done" {
		return fmt.Errorf("qualification turn did not finish: %s", turn.Reason)
	}
	messages, err := log.Store.ConversationMessagesAfter(ctx, f.convID, 0, 0)
	if err != nil || len(messages) != 2 || messages[0].ID != f.messageID || messages[1].ReplyToID != f.messageID {
		return errors.New("expected exactly one linked MCP reply and no published tail")
	}
	return nil
}

type codexQualificationFixture struct {
	router                   *botchat.Router
	botID, convID, messageID string
}

func seedCodexQualification(ctx context.Context, log *eventlog.Log, role botchat.Role) (codexQualificationFixture, error) {
	return seedCodexQualificationInput(ctx, log, role, "Use the Sous MCP reply tool exactly once. Set ref to the exact current inbox item ID and body to 'qualification ok'. Do not call other tools. Then finish.")
}

func seedCodexQualificationInput(ctx context.Context, log *eventlog.Log, role botchat.Role, body string) (codexQualificationFixture, error) {
	var f codexQualificationFixture
	projectID := ""
	switch role {
	case botchat.RoleSupervisor:
	case botchat.RoleLead:
		projectID = "qualification"
		if _, err := log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: projectID, Name: "Qualification fixture"})); err != nil {
			return f, errors.New("could not seed qualification project")
		}
	default:
		return f, errors.New("unsupported qualification role")
	}
	if err := log.EnableBotChat(ctx); err != nil {
		return f, errors.New("could not enable fixture bot chat")
	}
	bot, err := log.Store.BotForProject(ctx, projectID)
	if err != nil {
		return f, errors.New("qualification bot not found")
	}
	conv, err := log.Store.BotMainConversation(ctx, bot.ID)
	if err != nil {
		return f, errors.New("qualification conversation not found")
	}
	// This synthetic store is never shared with the app. Select the real
	// registry key so ProxyModel applies the production namespace restriction.
	if _, err := log.Store.DB().ExecContext(ctx, `UPDATE bots SET driver=? WHERE id=?`, botdriver.DriverCodex, bot.ID); err != nil {
		return f, errors.New("could not set fixture driver")
	}
	router := &botchat.Router{Log: log, Now: time.Now}
	msg, err := router.PostUser(ctx, conv.ID, botchat.UserMessage{ClientMessageID: "qualification-once", Body: body})
	if err != nil {
		return f, errors.New("could not post fixture inbox item")
	}
	return codexQualificationFixture{router, bot.ID, conv.ID, msg.MessageID}, nil
}

func (f codexQualificationFixture) supervisor(p provider.Provider, model string, driver TurnDriver) *Supervisor {
	return New(Options{Log: f.router.Log, Provider: p, Model: model, Bot: &BotOptions{
		BindingVersion: "codex-qualification", Gather: -1, Tools: qualificationReply{f.router, f.messageID},
		Permissions: func(_ context.Context, b store.Bot) (botchat.BotPerms, error) {
			p := botchat.BotPerms{BotID: b.ID, ProjectID: b.ProjectID, Active: b.ArchivedAt == 0, Version: b.PermVersion, Tools: []string{"reply"}}
			if b.ProjectID != "" {
				p.Projects = []string{b.ProjectID}
			}
			return p, nil
		},
		Drivers: map[string]TurnDriver{botdriver.DriverCodex: driver},
	}})
}

type qualificationCodex struct {
	guest      botdriver.Guest
	allowModel func() bool
}

func (q qualificationCodex) RunTurn(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor) TurnResult {
	d := CodexDriver{Guest: func(string) botdriver.Guest { return q.guest }}
	return d.run(ctx, in, catalog, qualificationExecutor{executor, q.allowModel}, botdriver.Probe)
}

type qualificationExecutor struct {
	ToolExecutor
	allowModel func() bool
}

func (q qualificationExecutor) ProxyModel(ctx context.Context, path string, body []byte) provider.Served {
	// Fail before reservation, so the ledger still equals actual forwards
	// when a model asks for an eleventh invocation.
	if path == "/v1/responses" && !q.allowModel() {
		return stoppedBotProxy(errBotBudget)
	}
	return q.ToolExecutor.ProxyModel(ctx, path, body)
}

const qualificationReceipt = "accepted; now end the turn"

type qualificationReply struct {
	router    *botchat.Router
	messageID string
}

func (q qualificationReply) Specs(_ context.Context, b store.Bot, mode botchat.TurnMode) ([]provider.ToolSpec, error) {
	for _, spec := range botchat.ToolSpecs(botchat.Role(b.Kind), mode) {
		if spec.Name == "reply" {
			return []provider.ToolSpec{{Name: spec.Name, Description: "Reply to the current inbox item using its exact ID.", Schema: spec.Schema}}, nil
		}
	}
	return nil, errors.New("reply missing from role catalog")
}

func (q qualificationReply) Check(_ context.Context, _ *store.Writer, t BotTurnContext, call provider.ToolCall) error {
	var a botchat.ReplyArgs
	if call.Name != "reply" || json.Unmarshal(call.Args, &a) != nil || a.Ref != q.messageID || !slices.Contains(t.MessageIDs, a.Ref) || a.Body != "qualification ok" {
		return botchat.ErrDenied
	}
	return nil
}

func (q qualificationReply) Execute(ctx context.Context, w *store.Writer, t BotTurnContext, _ BotStepKey, call provider.ToolCall) (BotToolOutcome, error) {
	out, err := q.router.AppendOutput(ctx, w, botchat.Output{ConversationID: t.Conversation.ID,
		Actor: botchat.Actor{Kind: botchat.ActorBot, ID: t.Authorization.BotID}, To: "user",
		Kind: botchat.KindChat, ReplyToID: q.messageID, Body: "qualification ok"})
	return BotToolOutcome{Content: qualificationReceipt, EffectRef: out.MessageID}, err
}
