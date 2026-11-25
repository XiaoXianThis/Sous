//go:build darwin && arm64 && cgo

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/leadagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

const (
	leadAgentSteerFixture = "请向助手转告：仍然只检查 README"
	leadAgentStopFixture  = "请叫停正在检查 README 的助手"
)

type leadAgentControlScript struct {
	botWorkScript
	target           atomic.Pointer[string]
	steered, stopped atomic.Bool
}

func (s *leadAgentControlScript) Stream(ctx context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	for _, m := range slices.Backward(req.Messages) {
		if m.Role != provider.RoleUser {
			continue
		}
		name, marker, called := "steer", leadAgentSteerFixture, &s.steered
		if strings.Contains(m.PlainText(), leadAgentStopFixture) {
			name, marker, called = "stop", leadAgentStopFixture, &s.stopped
		}
		if !strings.Contains(m.PlainText(), marker) {
			continue
		}
		if called.Load() {
			return provider.Response{Message: provider.Text(provider.RoleAssistant, "已处理。")}, nil
		}
		target := s.target.Load()
		if target == nil || !slices.ContainsFunc(req.Tools, func(spec provider.ToolSpec) bool { return spec.Name == name }) {
			return provider.Response{}, fmt.Errorf("lead tool %s was not published for the fixture", name)
		}
		var args any = botchat.SteerArgs{DelegationID: *target, Body: marker}
		if name == "stop" {
			args = botchat.StopArgs{DelegationID: *target, Reason: marker}
		}
		raw, err := json.Marshal(args)
		if err != nil {
			return provider.Response{}, err
		}
		called.Store(true)
		return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
			ToolCall: &provider.ToolCall{ID: "fixture-" + name, Name: name, Args: raw},
		}}}}, nil
	}
	// The common launch script asserts the normal, unqualified tool set.
	req.Tools = slices.DeleteFunc(slices.Clone(req.Tools), func(spec provider.ToolSpec) bool {
		return spec.Name == "steer" || spec.Name == "stop"
	})
	return s.botWorkScript.Stream(ctx, req, emit)
}

func TestDesktopLeadControlsAgentE2E(t *testing.T) {
	t.Setenv("SOUS_BOT_AGENTS", "1")
	script := &leadAgentControlScript{botWorkScript: botWorkScript{p3: true}}
	project := botAgentGitFixture(t)
	f := newBotE2EHubWithTimeout(t, 25*time.Second, script, func(home string) *autowork.Config {
		return botAgentAskRunner(t, home, project)
	}, func(ctx context.Context, h *hub.Hub) error {
		if !h.Store.BotAgentsEnabled() {
			return fmt.Errorf("synthetic P3 profile did not enable the Hub")
		}
		return h.AutoWork.Bind(ctx, "project-one", project)
	}, func(c *hub.LocalAgents) {
		helper, ok := guestwork.AgentByID(guestwork.HelperCodex)
		if !ok {
			t.Fatal("missing Codex fixture helper")
		}
		c.AgentProfiles = func(id, version, source string) (guestwork.SessionCapabilities, bool) {
			return guestwork.SessionCapabilities{MCP: true, MultiTurn: true, Cancel: true, AcceptResponse: true, FreshRecovery: true},
				id == helper.ID && version == helper.Version && source == guestwork.SourceSous
		}
		c.AgentModels = func(identity, id string) (hub.DesktopAgentModel, bool) {
			return hub.DesktopAgentModel{SlotID: "scripted-slot", SlotRevision: 1,
				Model: autowork.Model{ID: "scripted-helper", Identity: identity, Provider: &script.botWorkScript}}, identity != "" && id == helper.ID
		}
		lead := c.Choices[leadagent.Name]
		c.Choices[leadagent.Name] = func(d hub.AgentDeps) (hub.AgentModule, error) {
			if d.BotRouter.Agents.ToolProfiles != nil {
				return hub.AgentModule{}, fmt.Errorf("production assembly installed a test lookup")
			}
			d.BotRouter.Agents.ToolProfiles = c.AgentProfiles
			return lead(d)
		}
	})
	post := func(key, text string) {
		t.Helper()
		raw, err := json.Marshal(botchat.UserMessage{ClientMessageID: key, Body: text})
		if err != nil {
			t.Fatal(err)
		}
		f.call("POST", "/api/v1/conversations/"+f.lead.ID+"/messages", string(raw), 202, nil)
	}
	wait := func(what string, check func() bool) {
		t.Helper()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for !check() {
			select {
			case <-f.ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-tick.C:
			}
		}
	}
	post("control-launch", botAgentCheck)
	var a httpapi.AgentTeamItem
	wait("the original live agent", func() bool {
		var team httpapi.AgentTeamView
		f.call("GET", "/api/v1/bots/"+f.lead.BotID+"/team", "", 200, &team)
		if len(team.Items) != 1 || team.Items[0].State != autowork.StateRunning || team.Items[0].Phase != "waiting_answer" {
			return false
		}
		a = team.Items[0]
		return true
	})
	script.target.Store(&a.DelegationID)
	checkStep := func(tool string) bool {
		var matches int
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_turn_steps s
		 JOIN bot_messages m ON m.id=s.effect_ref AND m.kind=s.tool
		 WHERE s.conversation_id=? AND s.tool=? AND s.state='committed'
		 AND m.conversation_id=? AND m.origin='bot' AND m.sender=?
		 AND (s.tool<>'steer' OR EXISTS(SELECT 1 FROM bot_inbox i WHERE i.message_id=m.id AND i.recipient=? AND i.copy=0 AND i.authority='instruction'))`,
			f.lead.ID, tool, a.ConversationID, "bot:"+f.lead.BotID, "agent:"+a.AgentID).Scan(&matches)
		if err != nil || matches > 1 {
			t.Fatalf("invalid committed %s effect: %d (%v)", tool, matches, err)
		}
		return matches == 1
	}
	post("control-steer", leadAgentSteerFixture)
	wait("lead steer with a child message", func() bool { return checkStep("steer") })
	post("control-stop", leadAgentStopFixture)
	wait("lead stop with a child message", func() bool { return checkStep("stop") })
	wait("host-fenced cancellation", func() bool {
		var state string
		err := f.Store.DB().QueryRowContext(f.ctx, `SELECT state FROM auto_work WHERE id=?`, a.TaskID).Scan(&state)
		return err == nil && state == autowork.StateCancelled
	})
	d, err := f.Store.BotDelegation(f.ctx, a.DelegationID)
	if err != nil || d.State != "stopped" {
		t.Fatalf("lead stop did not revoke the delegation: %+v (%v)", d, err)
	}
	live, err := f.Store.ActiveResourceLeases(f.ctx)
	if err != nil || len(live) != 0 {
		t.Fatalf("host-fenced stop kept live leases: %+v (%v)", live, err)
	}
	if _, err := os.Stat(filepath.Join(f.Cfg.DataDir, "fenced")); err != nil {
		t.Fatalf("lead stop did not use the host fence: %v", err)
	}
}
