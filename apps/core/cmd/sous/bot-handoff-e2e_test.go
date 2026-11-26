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

const handoffRequest = "请用委派工具给 project-one 的负责人发一条消息，请负责人回复确认 hello.txt 已合并。不需要修改文件。"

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
			return respond("收到原话，我会核对合并状态。")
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
		reply, err := f.Store.ResolveMessage(f.ctx, f.lead.ID, p.Receipt.ReplyMessageID)
		if err != nil || reply.ReplyToID != alias.ID || reply.From != "bot:"+f.lead.BotID {
			t.Fatalf("reply not linked to lead handoff: %+v (%v)", reply, err)
		}
		return
	}
}
