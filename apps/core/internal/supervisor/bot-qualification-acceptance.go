//go:build sous_bot_live_test

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// CodexSilenceObservation distinguishes client requests from model admissions.
// Discovery is not counted; no follow-up request is required of the client.
type CodexSilenceObservation struct {
	Responses, Fenced int
	DriverErr         error
}

func QualifyCodexSilence(ctx context.Context, log *eventlog.Log, role botchat.Role, guest botdriver.Guest) (CodexSilenceObservation, error) {
	var obs CodexSilenceObservation
	f, err := seedCodexQualificationInput(ctx, log, role, "End the turn silently; do not send a reply.")
	if err != nil {
		return obs, err
	}
	calls := 0
	model := acceptanceModel(func(req provider.Request) (provider.Response, error) {
		calls++
		if calls != 1 || !acceptanceHasTool(req, "stay_silent") || !strings.Contains(acceptanceText(req), f.messageID) {
			return provider.Response{}, errors.New("unexpected silence model request")
		}
		return acceptanceCall("stay_silent", json.RawMessage(`{}`)), nil
	})
	d := acceptanceDriver{guest: guest, wrap: func(e ToolExecutor) ToolExecutor { return silenceExecutor{e, &obs} }, result: func(r TurnResult) { obs.DriverErr = r.Err }}
	s := f.acceptanceSupervisor(ctx, model, d, nil, "stay_silent")
	turn, err := f.runAcceptanceTurn(ctx, s)
	if err != nil {
		return obs, err
	}
	if calls != 1 || obs.Responses < 1 || obs.Fenced != obs.Responses-1 || turn.IsAuto {
		return obs, fmt.Errorf("silence: model calls=%d Responses=%d fenced=%d auto=%t", calls, obs.Responses, obs.Fenced, turn.IsAuto)
	}
	step, err := f.acceptanceStep(ctx, turn, "stay_silent", 1)
	if err != nil {
		return obs, err
	}
	if step.EffectRef != "" {
		return obs, errors.New("silence unexpectedly published an effect")
	}
	if err := f.checkAcceptanceReceipt(ctx, f.messageID, "instruction", true); err != nil {
		return obs, err
	}
	messages, err := log.Store.ConversationMessagesAfter(ctx, f.convID, 0, 0)
	if err != nil || len(messages) != 1 || messages[0].ID != f.messageID {
		return obs, fmt.Errorf("silence must leave only the original input; messages=%d: %v", len(messages), err)
	}
	return obs, nil
}

type silenceExecutor struct {
	ToolExecutor
	obs *CodexSilenceObservation
}

func (e silenceExecutor) ProxyModel(ctx context.Context, path string, body []byte) provider.Served {
	out := e.ToolExecutor.ProxyModel(ctx, path, body)
	if path == "/v1/responses" {
		e.obs.Responses++
		if out.Status == http.StatusConflict && strings.Contains(string(out.Body), `"code":"turn_closed"`) {
			e.obs.Fenced++
		}
	}
	return out
}

const (
	acceptancePrivate = "private peer body: "
	acceptanceHuman   = "ordinary human instruction: please keep this pending"
	acceptanceTool    = "collaboration_send"
	acceptanceReply   = "scripted collaboration progress"
	acceptanceTail    = "unpublished collaboration end_turn text"
	acceptanceCallID  = "call_acceptance"
)

// Peer rooms are lead-only. The supervisor boundary is checked against the
// real writer; a supervisor is never inserted into a peer room for a test.
func QualifyCodexCollaboration(ctx context.Context, log *eventlog.Log, guest botdriver.Guest) error {
	f, err := seedCodexQualificationInput(ctx, log, botchat.RoleLead, acceptanceHuman)
	if err != nil {
		return err
	}
	if _, err := log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "qualification-peer", Name: "Qualification peer"})); err != nil {
		return err
	}
	peer, err := log.Store.BotForProject(ctx, "qualification-peer")
	if err != nil {
		return err
	}
	now := time.Now().Truncate(time.Millisecond)
	f.router.Now = func() time.Time { return now }
	var room store.Collaboration
	var normal, expired, urgent string
	_, err = log.Write(ctx, func(w *store.Writer) error {
		if _, err := w.CreateCollaboration(event.BotSupervisorID, f.botID, "not a peer room", now); !errors.Is(err, store.ErrCollaborationDenied) {
			return fmt.Errorf("supervisor unexpectedly eligible for a peer room: %v", err)
		}
		room, err = w.CreateCollaboration(peer.ID, f.botID, "offline acceptance", now)
		if err != nil {
			return err
		}
		for _, item := range []struct {
			priority, summary string
			ttl               int64
			id                *string
		}{
			{"normal", "keep normal summary", 0, &normal}, {"low", "expired summary", 1, &expired}, {"interrupt", "keep urgent summary", 0, &urgent},
		} {
			_, id, err := f.router.RunCollaborationTool(ctx, w, peer, &botchat.CollaborationSendArgs{ID: room.ID, To: f.botID, Intent: "tell", Priority: item.priority, Body: acceptancePrivate + item.summary, Summary: item.summary, TTLSeconds: item.ttl}, true)
			if err != nil {
				return err
			}
			*item.id = id
		}
		return nil
	})
	if err != nil {
		return err
	}
	now = now.Add(time.Second)
	preview, err := log.Store.CollaborationQueueFor(ctx, f.botID, room.ID, now)
	if err != nil || preview.Total != 3 || len(preview.Pending) != 2 || preview.Pending[0].ID != urgent || preview.Pending[1].ID != normal || !slices.Equal(preview.Expired, []string{expired}) {
		return fmt.Errorf("unexpected queue preview: %+v (%v)", preview, err)
	}
	for _, item := range preview.Pending {
		if item.Body != "" || item.Authority != "data" || item.Actor != peer.ID {
			return errors.New("queue preview exposed unsafe content or authority")
		}
	}
	want := CollaborationQueueSnapshot(preview)
	summary := botchat.FormatCollaborationInbox(preview)
	// Emit precisely one valid production collaboration action, then a private tail.
	args, err := json.Marshal(map[string]string{"collaboration_id": room.ID, "to": "bot:" + peer.ID, "intent": "tell", "priority": "normal", "body": acceptanceReply, "summary": acceptanceReply})
	if err != nil {
		return err
	}
	calls := 0
	var gotEffect string
	model := acceptanceModel(func(req provider.Request) (provider.Response, error) {
		calls++
		switch calls {
		case 1:
			if err := checkAcceptanceEnvelope(acceptanceText(req), room.ID, summary, want); err != nil {
				return provider.Response{}, err
			}
			if len(req.Tools) != 1 || !acceptanceHasTool(req, acceptanceTool) {
				return provider.Response{}, errors.New("wrong collaboration tool scope in the model request")
			}
			return acceptanceCall(acceptanceTool, args), nil
		case 2:
			for _, m := range req.Messages {
				for _, part := range m.Parts {
					if r := part.ToolResult; r != nil && r.CallID == acceptanceCallID {
						var receipt struct {
							ID string `json:"id"`
						}
						if json.Unmarshal([]byte(r.Content), &receipt) == nil && receipt.ID != "" {
							gotEffect = receipt.ID
							return provider.Response{Message: provider.Text(provider.RoleAssistant, acceptanceTail)}, nil
						}
					}
				}
			}
		}
		return provider.Response{}, errors.New("expected the accepted collaboration receipt in the next model request")
	})
	s := f.acceptanceSupervisor(ctx, model, acceptanceDriver{guest: guest}, acceptanceCollaborationTools{f.router, room.ID, peer.ID}, acceptanceTool)
	turn, err := f.runAcceptanceTurn(ctx, s)
	if err != nil {
		return err
	}
	var snapshot botSnapshot
	if !turn.IsAuto || json.Unmarshal(turn.Snapshot, &snapshot) != nil || snapshot.Collaboration != room.ID || snapshot.CollaborationInboxItem == nil || snapshot.CollaborationInboxItem.Body != summary || snapshot.CollaborationInboxItem.Authority != "data" || snapshot.Environment == nil || !reflect.DeepEqual(snapshot.Environment.CollaborationQueue, &want) {
		return errors.New("durable claim did not retain the frozen collaboration envelope")
	}
	if err := f.checkAcceptanceReceipt(ctx, f.messageID, "instruction", false); err != nil {
		return err
	}
	var inputs []botInput
	if json.Unmarshal(turn.Inputs, &inputs) != nil || len(inputs) == 0 {
		return errors.New("collaboration did not claim its wake input")
	}
	for i, item := range inputs {
		if item.ID == f.messageID || item.Authority != "data" || i > 0 && item.Seq <= inputs[i-1].Seq {
			return errors.New("wrong claimed collaboration input or ordering")
		}
		if err := f.checkAcceptanceReceipt(ctx, item.ID, "data", true); err != nil {
			return err
		}
	}
	step, err := f.acceptanceStep(ctx, turn, acceptanceTool, 2)
	if err != nil {
		return err
	}
	if calls != 2 || gotEffect == "" || step.EffectRef != gotEffect {
		return errors.New("MCP and durable collaboration receipt did not agree")
	}
	messages, err := log.Store.CollaborationMessages(ctx, room.ID, 0)
	if err != nil || len(messages) != 4 || messages[3].ID != gotEffect || messages[3].Sender != f.botID || messages[3].Recipient != peer.ID || messages[3].Body != acceptanceReply {
		return fmt.Errorf("expected one persisted peer effect: messages=%d (%v)", len(messages), err)
	}
	var finished bool
	if err := log.Store.DB().QueryRowContext(ctx, `SELECT finished_at IS NOT NULL FROM bot_collaboration_turns WHERE id=?`, store.CollaborationTurnKey(f.convID, turn.TurnNo)).Scan(&finished); err != nil || !finished {
		return fmt.Errorf("collaboration claim not finished: %v", err)
	}
	room, err = log.Store.Collaboration(ctx, room.ID)
	if err != nil || room.Rounds != 1 || room.NoProgress != 0 {
		return fmt.Errorf("expected one completed collaboration round with progress: %+v (%v)", room, err)
	}
	chat, err := log.Store.ConversationMessagesAfter(ctx, f.convID, 0, 0)
	if err != nil {
		return err
	}
	for _, msg := range chat {
		if strings.Contains(msg.Content, acceptanceTail) || strings.Contains(msg.Content, acceptanceReply) {
			return errors.New("private turn text or peer effect reached human chat")
		}
	}
	return nil
}

func checkAcceptanceEnvelope(text, room, summary string, want CollaborationQueueSnapshot) error {
	if strings.Contains(text, acceptancePrivate) || strings.Contains(text, acceptanceHuman) {
		return errors.New("unexpected raw peer body or ordinary human instruction in collaboration model input")
	}
	const marker = "Hub turn envelope:\n"
	_, wire, found := strings.Cut(text, marker)
	if !found {
		return errors.New("model input is missing the Guest's Hub envelope")
	}
	var envelope struct {
		Inbox struct {
			Items []store.InboxItem `json:"items"`
		} `json:"inbox"`
		Environment EnvironmentSnapshot `json:"environment"`
	}
	if err := json.NewDecoder(strings.NewReader(wire)).Decode(&envelope); err != nil {
		return fmt.Errorf("decode Guest Hub envelope: %w", err)
	}
	if len(envelope.Inbox.Items) != 1 || !reflect.DeepEqual(envelope.Environment.CollaborationQueue, &want) {
		return errors.New("model did not receive the frozen queue")
	}
	item := envelope.Inbox.Items[0]
	if item.CollaborationID != room || item.Actor != "system" || item.Authority != "data" || item.Body != summary {
		return errors.New("model did not receive the frozen summary with data authority")
	}
	return nil
}

type acceptanceCollaborationTools struct {
	router     *botchat.Router
	room, peer string
}

func (a acceptanceCollaborationTools) Specs(context.Context, store.Bot, botchat.TurnMode) ([]provider.ToolSpec, error) {
	// The Hub replaces the schema with the production role/mode schema and
	// applies its usual catalog and invocation permission checks.
	return []provider.ToolSpec{{Name: acceptanceTool}, {Name: "steer"}}, nil
}

func (a acceptanceCollaborationTools) Check(_ context.Context, _ *store.Writer, t BotTurnContext, c provider.ToolCall) error {
	_, err := a.checkedArgs(t, c)
	return err
}

func (a acceptanceCollaborationTools) checkedArgs(t BotTurnContext, c provider.ToolCall) (*botchat.CollaborationSendArgs, error) {
	var args botchat.CollaborationSendArgs
	if c.Name != acceptanceTool || t.Authorization.ProjectID != "qualification" || t.Authorization.Mode != botchat.ModeChat || json.Unmarshal(c.Args, &args) != nil || args.ID != a.room || args.To != "bot:"+a.peer || args.Intent != "tell" || args.Body != acceptanceReply || args.Summary != acceptanceReply {
		return nil, botchat.ErrDenied
	}
	return &args, nil
}

func (a acceptanceCollaborationTools) Execute(ctx context.Context, w *store.Writer, t BotTurnContext, _ BotStepKey, c provider.ToolCall) (BotToolOutcome, error) {
	args, err := a.checkedArgs(t, c)
	if err != nil {
		return BotToolOutcome{}, err
	}
	b, err := w.Bot(t.Authorization.BotID)
	if err != nil {
		return BotToolOutcome{}, err
	}
	content, effect, err := a.router.RunCollaborationTool(ctx, w, b, args, true)
	return BotToolOutcome{Content: content, EffectRef: effect}, err
}

type acceptanceDriver struct {
	guest  botdriver.Guest
	wrap   func(ToolExecutor) ToolExecutor
	result func(TurnResult)
}

func (d acceptanceDriver) RunTurn(ctx context.Context, in TurnInput, c ToolCatalog, e ToolExecutor) TurnResult {
	if d.wrap != nil {
		e = d.wrap(e)
	}
	driver := CodexDriver{Guest: func(string) botdriver.Guest { return d.guest }}
	r := driver.run(ctx, in, c, e, botdriver.Probe)
	if d.result != nil {
		d.result(r)
	}
	return r
}

type acceptanceModel func(provider.Request) (provider.Response, error)

func (acceptanceModel) Name() string { return "offline-codex-acceptance" }
func (m acceptanceModel) Stream(_ context.Context, r provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	return m(r)
}

func acceptanceHasTool(r provider.Request, name string) bool {
	return slices.ContainsFunc(r.Tools, func(s provider.ToolSpec) bool { return s.Name == "mcp__sous__"+name })
}

func acceptanceText(r provider.Request) string {
	var b strings.Builder
	for _, m := range r.Messages {
		b.WriteString(m.PlainText())
		b.WriteByte('\n')
	}
	return b.String()
}

func acceptanceCall(name string, args json.RawMessage) provider.Response {
	return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{ToolCall: &provider.ToolCall{ID: acceptanceCallID, Name: "mcp__sous__" + name, Args: args}}}}, Usage: provider.Usage{InputTokens: 8, OutputTokens: 3}}
}

func (f codexQualificationFixture) acceptanceSupervisor(ctx context.Context, p provider.Provider, d TurnDriver, tools BotTools, allowed string) *Supervisor {
	s := New(Options{Log: f.router.Log, Provider: p, Model: p.Name(), Now: f.router.Now, Bot: &BotOptions{
		BindingVersion: "codex-acceptance", Gather: -1, Inbox: f.router, Tools: tools,
		Permissions: func(_ context.Context, b store.Bot) (botchat.BotPerms, error) {
			p := botchat.BotPerms{BotID: b.ID, ProjectID: b.ProjectID, Active: b.ArchivedAt == 0, Version: b.PermVersion, Tools: []string{allowed}}
			if b.ProjectID != "" {
				p.Projects = []string{b.ProjectID}
			}
			return p, nil
		}, Drivers: map[string]TurnDriver{botdriver.DriverCodex: d},
	}})
	s.ctx = ctx
	return s
}

func (f codexQualificationFixture) runAcceptanceTurn(ctx context.Context, s *Supervisor) (store.BotTurn, error) {
	stream, unsubscribe := f.router.Log.Bus.Subscribe(256)
	defer unsubscribe()
	if ran, _, err := s.nextBotTurn(ctx, f.botID); err != nil || !ran {
		return store.BotTurn{}, fmt.Errorf("Hub did not run acceptance turn: ran=%t (%v)", ran, err)
	}
	for {
		select {
		case ev := <-stream:
			if ev.Type == event.BotMessageDelta {
				return store.BotTurn{}, errors.New("external driver produced a chat draft")
			}
		default:
			turn, err := f.router.Log.Store.LatestBotTurn(ctx, f.botID)
			if err != nil || turn.State != "done" {
				return turn, fmt.Errorf("Hub did not complete acceptance turn: %s/%s (%v)", turn.State, turn.Reason, err)
			}
			return turn, nil
		}
	}
}

func (f codexQualificationFixture) checkAcceptanceReceipt(ctx context.Context, id, authority string, processed bool) error {
	routes, err := f.router.Log.Store.BotMessageRoutes(ctx, id)
	if err != nil {
		return err
	}
	for _, r := range routes {
		if r.Receipt.Recipient != "bot:"+f.botID {
			continue
		}
		if r.Receipt.Authority == authority && (r.ProcessedAt != 0) == processed && r.Receipt.ReplyMessageID == "" {
			return nil
		}
		break
	}
	return fmt.Errorf("wrong %s receipt settlement for %s (want processed=%t)", authority, id, processed)
}

func (f codexQualificationFixture) acceptanceStep(ctx context.Context, turn store.BotTurn, tool string, models int) (store.BotTurnStep, error) {
	st := f.router.Log.Store
	step, err := st.BotTurnStep(ctx, f.convID, turn.TurnNo, 0)
	var result botResult
	if err != nil || step.State != "committed" || step.Tool != tool || json.Unmarshal([]byte(step.Result), &result) != nil || result.IsError {
		return step, fmt.Errorf("expected committed %s step: %+v (%v)", tool, step, err)
	}
	var n int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM bot_turn_steps WHERE conversation_id=? AND turn_no=?`, f.convID, turn.TurnNo).Scan(&n); err != nil || n != models+1 {
		return step, fmt.Errorf("unexpected turn ledger size %d (%v)", n, err)
	}
	for i := 0; i < models; i++ {
		m, err := st.BotTurnStep(ctx, f.convID, turn.TurnNo, store.BotModelOrdinal+i)
		if err != nil || m.State != "committed" || m.Tool != "@model" {
			return step, fmt.Errorf("missing model reservation %d (%v)", i+1, err)
		}
	}
	events, err := st.AuditEventsSince(ctx, 0, 1000)
	if err != nil {
		return step, err
	}
	usage := 0
	for _, ev := range events {
		if ev.Type != event.UsageRecorded {
			continue
		}
		usage++
		var u event.UsagePayload
		if ev.Decode(&u) != nil || u.BotID != f.botID || u.ConversationID != f.convID || u.TurnNo != turn.TurnNo || u.RequestNo != usage {
			return step, errors.New("unexpected model usage attribution")
		}
	}
	if usage != models {
		return step, fmt.Errorf("expected %d usage records, got %d", models, usage)
	}
	return step, nil
}
