package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/leadagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestDesktopBotSwitches(t *testing.T) {
	for _, tc := range []struct {
		name, chat, agents   string
		wantChat, wantAgents bool
	}{
		{name: "unset", wantChat: true, wantAgents: true},
		{name: "explicitly enabled", chat: "1", agents: "1", wantChat: true, wantAgents: true},
		{name: "explicitly disabled", chat: "0", agents: "0"},
		{name: "only chat disabled", chat: "0", agents: "other", wantAgents: true},
		{name: "only agents disabled", chat: "other", agents: "0", wantChat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for key, value := range map[string]string{"SOUS_BOT_CHAT": tc.chat, "SOUS_BOT_AGENTS": tc.agents} {
				t.Setenv(key, value)
				if value == "" {
					if err := os.Unsetenv(key); err != nil {
						t.Fatal(err)
					}
				}
			}
			if chat, agents := desktopBotChatEnabled(true), desktopBotAgentsEnabled(true); chat != tc.wantChat || agents != tc.wantAgents {
				t.Errorf("native auth: chat = %t, agents = %t; want %t, %t", chat, agents, tc.wantChat, tc.wantAgents)
			}
			if chat, agents := desktopBotChatEnabled(false), desktopBotAgentsEnabled(false); chat || agents {
				t.Errorf("without native auth: chat = %t, agents = %t; want both off", chat, agents)
			}
		})
	}
}

const botE2EReply = "负责人已收到这条消息。"

type botE2EScript struct {
	calls atomic.Int32
	good  atomic.Bool
}

func (*botE2EScript) Name() string { return "bot-e2e" }
func (s *botE2EScript) Stream(_ context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	bad := func(msg string) (provider.Response, error) { return provider.Response{}, errors.New(msg) }
	if slices.ContainsFunc(req.Tools, func(t provider.ToolSpec) bool {
		return t.Name == "delegate" || t.Name == "plan_start" || t.Name == "task_execute"
	}) {
		return bad("unwired execution tool was exposed")
	}
	if len(req.Messages) == 0 || !slices.ContainsFunc(req.Messages, func(m provider.Message) bool {
		return m.Role == provider.RoleUser && strings.Contains(m.PlainText(), "lead-only message")
	}) {
		return bad("expected only the lead to receive the test input")
	}
	switch s.calls.Add(1) {
	case 1:
		if !slices.ContainsFunc(req.Tools, func(t provider.ToolSpec) bool { return t.Name == "project_list" }) {
			return bad("C tool registry was not connected")
		}
		return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
			ToolCall: &provider.ToolCall{ID: "projects", Name: "project_list", Args: json.RawMessage(`{}`)},
		}}}}, nil
	case 2:
		raw, _ := json.Marshal(req.Messages[len(req.Messages)-1])
		if !strings.Contains(string(raw), "project-one") || strings.Contains(string(raw), "project-two") {
			return bad("tool ran outside the lead's project scope")
		}
		if emit == nil {
			return bad("delta callback was not connected")
		}
		emit(provider.Delta{Text: botE2EReply})
		s.good.Store(true)
		return provider.Response{Message: provider.Text(provider.RoleAssistant, botE2EReply)}, nil
	default:
		return bad("a second bot or the old loop also received the direct message")
	}
}

type botE2EHub struct {
	*hub.Hub
	ctx  context.Context
	call func(method, path, payload string, status int, result any)
	ws   *websocket.Conn
	lead store.Conversation
}

func newBotE2EHub(t *testing.T, script provider.Provider, auto func(home string) *autowork.Config, setup func(context.Context, *hub.Hub) error, configure ...func(*hub.LocalAgents)) botE2EHub {
	t.Helper()
	return newBotE2EHubWithTimeout(t, 12*time.Second, script, auto, setup, configure...)
}

func newBotE2EHubWithTimeout(t *testing.T, timeout time.Duration, script provider.Provider, auto func(home string) *autowork.Config, setup func(context.Context, *hub.Hub) error, configure ...func(*hub.LocalAgents)) botE2EHub {
	t.Helper()
	t.Setenv("SOUS_BOT_CHAT", "1")
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	home := t.TempDir()
	t.Setenv("SOUS_HOME", home)
	cfg := config.ForLocalWorkspace(home)
	cfg.LocalDesktopAuth = true
	cfg.Listen = ln.Addr().String()
	cfg.PublicURL = "http://localhost:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	var work *autowork.Config
	if auto != nil {
		work = auto(home)
	}
	catalog := hub.LocalAgents{Default: leadagent.Name, BotChat: desktopBotChatEnabled(cfg.LocalDesktopAuth), BotAgents: desktopBotAgentsEnabled(cfg.LocalDesktopAuth), AutoWork: work,
		AgentProbeTimeout: timeout,
		AutoModel: func(identity string) (autowork.Model, bool) {
			return autowork.Model{Identity: identity, ID: "scripted-helper", Provider: script}, identity != ""
		},
		Choices: map[string]hub.AgentFactory{leadagent.Name: func(d hub.AgentDeps) (hub.AgentModule, error) {
			return desktopLead(d, leadagent.Options{Model: leadagent.Model{ID: "scripted", Identity: "scripted-v1", Provider: script}})
		}},
	}
	for _, apply := range configure {
		apply(&catalog)
	}
	h, err := hub.OpenLocalWithAgents(cfg, catalog)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	for _, id := range []string{"project-one", "project-two"} {
		if _, err := h.Log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: id, Name: id})); err != nil {
			h.Close()
			t.Fatal(err)
		}
	}
	if setup != nil {
		if err := setup(ctx, h); err != nil {
			h.Close()
			t.Fatal(err)
		}
	}
	h.Started = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- h.RunOn(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	select {
	case <-h.Started:
	case <-ctx.Done():
		t.Fatal("Hub did not start")
	}

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	t.Cleanup(client.CloseIdleConnections)
	origin, _ := url.Parse(cfg.PublicURL)
	call := func(method, path, payload string, status int, result any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, cfg.PublicURL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", cfg.PublicURL)
		req.Header.Set("Content-Type", "application/json")
		for _, c := range jar.Cookies(origin) {
			if c.Name == auth.CSRFCookie {
				req.Header.Set(auth.CSRFHeader, c.Value)
			}
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			raw, _ := io.ReadAll(res.Body)
			t.Fatalf("%s %s = %d, want %d: %s", method, path, res.StatusCode, status, raw)
		}
		if result != nil {
			if err := json.NewDecoder(res.Body).Decode(result); err != nil {
				t.Fatal(err)
			}
		}
	}
	grant, err := h.Auth.DesktopGrant(true)
	if err != nil {
		t.Fatal(err)
	}
	call("POST", "/api/v1/auth/desktop", `{"grant":`+strconv.Quote(grant)+`}`, 200, nil)
	var list struct {
		Conversations []struct {
			store.Conversation
			ProjectID string `json:"project_id"`
		}
		LastSeq int64 `json:"last_seq"`
	}
	call("GET", "/api/v1/conversations?q=project-one", "", 200, &list)
	if len(list.Conversations) != 1 || list.Conversations[0].ProjectID != "project-one" {
		t.Fatalf("unexpected conversation list: %+v", list)
	}
	lead := list.Conversations[0]
	wsHeader := http.Header{"Origin": {cfg.PublicURL}}
	for _, c := range jar.Cookies(origin) {
		wsHeader.Add("Cookie", c.Name+"="+c.Value)
	}
	wsURL := "ws" + strings.TrimPrefix(cfg.PublicURL, "http") + "/ws?since=" + strconv.FormatInt(list.LastSeq, 10)
	ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: wsHeader})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	return botE2EHub{Hub: h, ctx: ctx, call: call, ws: ws, lead: lead.Conversation}
}

func TestDesktopBotChatCoreE2E(t *testing.T) {
	script := &botE2EScript{}
	f := newBotE2EHub(t, script, nil, nil)
	ctx, h, call, ws, lead := f.ctx, f.Hub, f.call, f.ws, f.lead
	path := "/api/v1/conversations/" + lead.ID + "/messages"
	var accepted botchat.PostedMessage
	call("POST", path, `{"client_message_id":"e2e-user-1","body":"lead-only message"}`, 202, &accepted)
	if accepted.ConversationID != lead.ID || accepted.ReceiptState != "sending" {
		t.Fatalf("unexpected acceptance: %+v", accepted)
	}
	topics, err := h.Store.ProjectTopics(ctx, "project-one")
	if err != nil || !slices.ContainsFunc(topics, func(topic store.ProjectTopic) bool {
		return topic.ID == accepted.MessageID
	}) {
		t.Fatalf("auto-created lead topic missing from project: %+v (%v)", topics, err)
	}
	var replyID, receiptReplyID string
	var delivered, doneTurn bool
	for replyID == "" || receiptReplyID == "" || !delivered || !doneTurn {
		_, raw, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for reply=%q receipt=%q delivered=%t done=%t calls=%d: %v", replyID, receiptReplyID, delivered, doneTurn, script.calls.Load(), err)
		}
		var ev event.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type.IsBot() && !ev.Type.BotPublic() || ev.Type == event.MessageUser || ev.Type == event.MessageAssistant {
			t.Fatalf("private WS frame: %s", raw)
		}
		switch ev.Type {
		case event.BotMessageCreated:
			var p event.BotMessageCreatedPayload
			if ev.Decode(&p) == nil && p.ConversationID == lead.ID && p.From == "bot:"+lead.BotID {
				replyID = p.MessageID
			}
		case event.BotMessageReceipt:
			var p event.BotMessageReceiptPayload
			if ev.Decode(&p) == nil && p.MessageID == accepted.MessageID && p.Receipt.Recipient == "bot:"+lead.BotID {
				delivered = delivered || p.Receipt.State == "delivered"
				if p.Receipt.State == "replied" {
					receiptReplyID = p.Receipt.ReplyMessageID
				}
			}
		case event.BotTurnState:
			var p event.BotTurnStatePayload
			if ev.Decode(&p) == nil && p.ConversationID == lead.ID && p.State == "done" {
				doneTurn = true
			}
		}
	}
	if replyID != receiptReplyID || script.calls.Load() != 2 || !script.good.Load() {
		t.Fatalf("incorrect reply wiring: reply=%q receipt=%q calls=%d", replyID, receiptReplyID, script.calls.Load())
	}
	var page struct {
		Messages []struct {
			ID        string
			Body      string
			ReplyToID string `json:"reply_to_id"`
			Receipts  []event.BotReceipt
		}
	}
	call("GET", path, "", 200, &page)
	if len(page.Messages) != 2 || page.Messages[0].ID != accepted.MessageID || len(page.Messages[0].Receipts) != 1 ||
		page.Messages[0].Receipts[0].State != "replied" || page.Messages[1].ID != replyID || page.Messages[1].Body != botE2EReply ||
		page.Messages[1].ReplyToID != accepted.MessageID {
		t.Fatalf("unexpected final timeline: %+v", page)
	}
	if turn, err := h.Store.LatestBotTurn(ctx, event.BotSupervisorID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("direct send started a supervisor turn: %+v %v", turn, err)
	}
}
