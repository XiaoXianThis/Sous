package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"slices"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

const (
	handoffRequest       = "请用委派工具把这句话转给 project-one 的负责人：21 加 17 等于多少？只用阿拉伯数字回复结果。这是给负责人的问题，不需要修改文件。"
	handoffAnswer        = "38"
	handoffQueuedReceipt = "移交的消息已加入投递队列。"
)

type botHandoffScript struct{}

func (botHandoffScript) Name() string { return "bot-handoff-e2e" }

func (botHandoffScript) Stream(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	respond := func(text string) (provider.Response, error) {
		return provider.Response{Message: provider.Text(provider.RoleAssistant, text)}, nil
	}
	call := func(name string, args any) (provider.Response, error) {
		raw, err := json.Marshal(args)
		return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
			ToolCall: &provider.ToolCall{ID: name, Name: name, Args: raw},
		}}}}, err
	}
	var id string
	for _, m := range slices.Backward(req.Messages) {
		if len(m.Parts) < 2 || m.Parts[0].Text != handoffRequest {
			continue
		}
		label, _, _ := strings.Cut(m.Parts[1].Text, "</data>")
		_, id, _ = strings.Cut(label, " · ")
		if strings.Contains(id, " · 原话 ") {
			if !strings.Contains(req.System, "你就是收件人") || !strings.Contains(req.System, "不复述原话或只说收到") {
				return provider.Response{}, fmt.Errorf("missing guidance to answer the transferred request")
			}
			return respond(handoffAnswer)
		}
		break
	}
	if id == "" {
		return provider.Response{}, fmt.Errorf("missing current user instruction ID")
	}
	var names []string
	for _, spec := range req.Tools {
		names = append(names, spec.Name)
	}
	if !slices.Contains(names, "handoff") || slices.Contains(names, "delegate") || !strings.Contains(req.System, "lead_to") {
		return provider.Response{}, fmt.Errorf("missing desktop handoff guidance or unexpected delegate: %v", names)
	}
	for _, p := range req.Messages[len(req.Messages)-1].Parts {
		if r := p.ToolResult; r != nil {
			if r.IsError {
				return provider.Response{}, fmt.Errorf("tool %s: %s", r.CallID, r.Content)
			}
			if r.CallID == "handoff" {
				if !strings.HasPrefix(r.Content, botchat.RenderData("tool:handoff", handoffQueuedReceipt)) {
					return provider.Response{}, fmt.Errorf("unexpected handoff receipt: %s", r.Content)
				}
				return respond("已移交原话。")
			}
			_, data, _ := strings.Cut(r.Content, ">")
			data, _, _ = strings.Cut(data, "</data>")
			var projects []struct {
				ID     string `json:"id"`
				LeadTo string `json:"lead_to"`
			}
			if err := json.Unmarshal([]byte(html.UnescapeString(data)), &projects); err != nil {
				return provider.Response{}, err
			}
			for _, project := range projects {
				if project.ID == "project-one" && project.LeadTo != "" {
					return call("handoff", botchat.HandoffArgs{MessageID: id, To: project.LeadTo})
				}
			}
			return provider.Response{}, fmt.Errorf("project_list did not provide a lead destination: %v", projects)
		}
	}
	return call("project_list", struct{}{})
}

func TestDesktopSupervisorHandoffE2E(t *testing.T) {
	f := newBotE2EHub(t, botHandoffScript{}, nil, nil)
	sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	var posted botchat.PostedMessage
	f.call("POST", "/api/v1/conversations/"+sup.ID+"/messages", `{"client_message_id":"handoff-e2e","body":"`+handoffRequest+`"}`, 202, &posted)
	if posted.ConversationID != sup.ID || posted.MarkerID != "" {
		t.Fatalf("unexpected direct routing: %+v", posted)
	}
	for {
		_, raw, err := f.ws.Read(f.ctx)
		if err != nil {
			t.Fatalf("waiting for the lead's reply to the handoff: %v", err)
		}
		var ev event.Event
		var p event.BotMessageReceiptPayload
		if json.Unmarshal(raw, &ev) != nil || ev.Type != event.BotMessageReceipt || ev.Decode(&p) != nil ||
			p.Receipt.Recipient != "bot:"+f.lead.BotID || p.Receipt.State != "replied" {
			continue
		}
		alias, err := f.Store.ResolveMessage(f.ctx, f.lead.ID, p.MessageID)
		if err != nil || alias.OriginalMessageID != posted.MessageID || alias.HandoffBy != event.BotSupervisorID ||
			alias.From != "user" || alias.Content != handoffRequest || p.Receipt.Authority != "instruction" {
			t.Fatalf("invalid handoff alias: %+v (%v)", alias, err)
		}
		turn, err := f.Store.LatestBotTurn(f.ctx, sup.BotID)
		if err != nil {
			t.Fatal(err)
		}
		step, err := f.Store.BotTurnStep(f.ctx, sup.ID, turn.TurnNo, 1) // after project_list
		if err != nil || step.Tool != "handoff" || step.State != "committed" || step.EffectRef != alias.ID ||
			!strings.Contains(step.Result, `"content":"`+handoffQueuedReceipt+`"`) {
			t.Fatalf("handoff ledger did not retain the alias effect: %+v (%v)", step, err)
		}
		var marker botchat.MessageFlags
		if err := json.Unmarshal(alias.Flags, &marker); err != nil || marker.MarkerID == "" {
			t.Fatalf("missing handoff marker: %+v (%v)", marker, err)
		}
		wantSummary := string([]rune(handoffRequest)[:60]) + "…"
		for _, tc := range []struct{ conversation, id string }{{sup.ID, marker.MarkerID}, {f.lead.ID, alias.ID}} {
			var page struct {
				Messages []struct {
					ID      string `json:"id"`
					Summary string `json:"summary"`
				}
			}
			f.call("GET", "/api/v1/conversations/"+tc.conversation+"/messages", "", 200, &page)
			found := false
			for _, m := range page.Messages {
				found = found || m.ID == tc.id && m.Summary == wantSummary
			}
			if !found {
				t.Fatalf("HTTP message %s lacks the handoff summary: %+v", tc.id, page)
			}
		}
		reply, err := f.Store.ResolveMessage(f.ctx, f.lead.ID, p.Receipt.ReplyMessageID)
		if err != nil || reply.ReplyToID != alias.ID || reply.From != "bot:"+f.lead.BotID || reply.Content != handoffAnswer {
			t.Fatalf("reply not linked to lead handoff: %+v (%v)", reply, err)
		}
		return
	}
}
