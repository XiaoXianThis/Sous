package hub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestDesktopBotChatStartupFence(t *testing.T) {
	for _, tc := range []struct {
		name, selection string
		desktop, optIn  bool
		want            bool
	}{
		{"default off", "none", true, false, false},
		{"not desktop", "none", false, true, false},
		{"ACP unchanged", "acp", true, true, false},
		{"desktop without model", "none", true, true, true},
		{"desktop lead", leadChoice, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.ForLocalWorkspace(t.TempDir())
			cfg.LocalDesktopAuth = tc.desktop
			started := false
			catalog := LocalAgents{BotChat: tc.optIn, Default: tc.selection, Choices: map[string]AgentFactory{}}
			if tc.selection != "none" {
				catalog.Choices[tc.selection] = func(AgentDeps) (AgentModule, error) {
					return AgentModule{Name: tc.selection, Start: func(context.Context) { started = true },
						Wait: func() {}, PauseIfIdle: func() bool { return true }, Resume: func() {}}, nil
				}
			}
			h, err := OpenLocalWithAgents(cfg, catalog)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			if got := h.Store.BotChatEnabled(); got != tc.want {
				t.Fatalf("bot chat = %v, want %v", got, tc.want)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.want {
				if _, err := h.Store.MainThreadID(ctx); err != nil {
					t.Fatalf("old main was not initialized: %v", err)
				}
				if _, err := h.Store.Project(ctx, "misc"); err != nil {
					t.Fatalf("projects were not seeded: %v", err)
				}
				if _, err := h.Store.BotMainConversation(ctx, event.BotSupervisorID); err != nil {
					t.Fatalf("bot main was not backfilled: %v", err)
				}
				if _, err := h.bindings.selectAgent(ctx, bindingRequest{Selection: "acp", Generation: 1}); !errors.Is(err, errBindingUnavailable) {
					t.Fatalf("ACP selection: %v", err)
				}
			}
			h.module.Start(ctx)
			defer h.module.Wait()
			if want := tc.selection != "none" && !tc.want; started != want {
				t.Fatalf("legacy listener started=%t, want %t", started, want)
			}
		})
	}
}

func TestHostedIgnoresBotChatEnv(t *testing.T) {
	t.Setenv("SOUS_BOT_CHAT", "1")
	h, err := Open(hostedFixture(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.Store.BotChatEnabled() {
		t.Fatal("enabled desktop bot chat in hosted mode")
	}
}

func TestBotChatDeliversWithoutBoundModel(t *testing.T) {
	cfg := config.ForLocalWorkspace(t.TempDir())
	cfg.LocalDesktopAuth = true
	h, err := OpenLocalWithAgents(cfg, LocalAgents{BotChat: true, Default: "none"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := h.Store.BotMainConversation(ctx, event.BotSupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	router := botchat.Router{Log: h.Log}
	posted, err := router.PostUser(ctx, c.ID, botchat.UserMessage{ClientMessageID: "no-model", Body: "persist first"})
	if err != nil || posted.ReceiptState != "sending" {
		t.Fatalf("post without model: %+v %v", posted, err)
	}
	delivered := make(chan struct{}, 1)
	unlisten := h.Log.Listen(func(ev event.Event) {
		if ev.Type != event.BotMessageReceipt {
			return
		}
		var receipt event.BotMessageReceiptPayload
		if ev.Decode(&receipt) == nil && receipt.MessageID == posted.MessageID && receipt.Receipt.State == "delivered" {
			select {
			case delivered <- struct{}{}:
			default:
			}
		}
	})
	defer unlisten()
	done := make(chan struct{})
	go func() { defer close(done); h.runBotDelivery(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-delivered:
	case <-ctx.Done():
		t.Fatal("startup sweep did not deliver the committed message")
	}
	entries, err := h.Store.BotInbox(ctx, "bot:sup", 0, 10)
	if err != nil || len(entries) != 1 || entries[0].ProcessedAt != 0 || entries[0].Receipt.State != "delivered" {
		t.Fatalf("delivery pump consumed an input: %+v %v", entries, err)
	}
}
