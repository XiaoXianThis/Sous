package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const desktopAgentFixtureProbeTimeout = 30 * time.Second

func TestDesktopAgentStartupGate(t *testing.T) {
	if nativeAgentDeliveryLock == nil {
		t.Skip("native agent delivery requires Apple Silicon with cgo")
	}
	helper, ok := guestwork.AgentByID(guestwork.HelperCodex)
	if !ok {
		t.Fatal("missing Codex fixture")
	}
	qualify := func(id, version, source string) (guestwork.SessionCapabilities, bool) {
		return guestwork.SessionCapabilities{MCP: true, MultiTurn: true, AcceptResponse: true, Cancel: true, FreshRecovery: true},
			id == helper.ID && version == helper.Version && source == guestwork.SourceSous
	}
	mock, err := provider.New(provider.Config{Kind: "mock", Name: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                      string
		desktop, optIn, qualified bool
		protocol                  int
		probed, enabled           bool
	}{
		{"off", true, false, true, guestwork.SessionVersion, false, false},
		{"not native", false, true, true, guestwork.SessionVersion, false, false},
		{"production registered", true, true, false, guestwork.SessionVersion, true, true},
		{"wrong protocol", true, true, true, guestwork.SessionVersion + 1, true, false},
		{"first probe succeeds", true, true, true, guestwork.SessionVersion, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cfg := config.ForLocalWorkspace(home)
			cfg.LocalDesktopAuth = tc.desktop
			runner := filepath.Join(home, "runner")
			script := fmt.Sprintf("#!/bin/sh\n[ \"$*\" = agent-protocol ] || exit 2\n: > probed\nprintf '%%s\\n' '{\"version\":%d}'\n", tc.protocol)
			if err := os.WriteFile(runner, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			var leadDeps AgentDeps
			catalog := LocalAgents{BotChat: true, BotAgents: tc.optIn, Default: leadChoice,
				AutoWork: &autowork.Config{Home: home, RuntimeHome: filepath.Join(home, "runtime"), Runner: runner},
				Choices: map[string]AgentFactory{leadChoice: func(deps AgentDeps) (AgentModule, error) {
					leadDeps = deps
					m, err := fixtureModule(leadChoice, "lead-fixture")(deps)
					m.BotChat = deps.Log.Store.BotChatEnabled()
					return m, err
				}},
				AgentModels: func(identity, id string) (DesktopAgentModel, bool) {
					return DesktopAgentModel{SlotID: "fixture", SlotRevision: 1,
						Model: autowork.Model{ID: "fixture", Identity: identity, Provider: mock}}, id == helper.ID
				}}
			catalog.AgentProbeTimeout = desktopAgentFixtureProbeTimeout
			if tc.qualified {
				catalog.AgentProfiles = qualify
			}
			h, err := OpenLocalWithAgents(cfg, catalog)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			if tc.enabled {
				if h.botRouter.Agents.ToolProfiles != nil {
					t.Fatal("production assembly installed a fixture tool profile")
				}
				if tc.qualified {
					h.botRouter.Agents.ToolProfiles = qualify
				}
			}
			_, err = os.Stat(filepath.Join(home, "probed"))
			if tc.probed && err != nil || !tc.probed && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("runner probe = %v, expected invocation %t", err, tc.probed)
			}
			if h.Store.BotAgentsEnabled() != tc.enabled || (h.botAgents != nil) != tc.probed {
				t.Fatalf("P3 enabled = %t, expected %t", h.Store.BotAgentsEnabled(), tc.enabled)
			}
			ports := h.HTTP.BotAgents
			if tc.probed && !tc.enabled {
				if !h.botAgents.probePending || ports.Quota == nil || leadDeps.AgentTools == nil {
					t.Fatal("failed attestation must leave only dormant sources for retry")
				}
				return
			}
			if !tc.enabled {
				if ports != (httpapi.BotAgentSources{}) || leadDeps.AgentTools != nil {
					t.Fatal("unqualified startup exposed agent ports or tools")
				}
				return
			}
			if ports.Messages != h.botRouter || leadDeps.BotRouter != h.botRouter || h.botRouter.Agents == nil ||
				ports.Team == nil || ports.Quota == nil || ports.Warnings == nil || ports.Conversations == nil || ports.Merge == nil || leadDeps.AgentTools == nil {
				t.Fatal("agent runtime is not using the shared Router and all six ports")
			}
			profiles := h.botRouter.Agents.ToolProfiles
			if !tc.qualified {
				profiles = guestwork.SessionProfile
			} else if profiles == nil {
				t.Fatal("fixture did not share its trusted profile with tool routing")
			}
			if _, ok := profiles(helper.ID, helper.Version, guestwork.SourceSous); !ok {
				t.Fatal("exact Sous fixture profile was rejected")
			}
			if _, ok := profiles(helper.ID, helper.Version+"-other", guestwork.SourceSous); ok {
				t.Fatal("tool routing accepted another adapter version")
			}
			if _, ok := profiles(helper.ID, helper.Version, guestwork.SourceAccount); ok {
				t.Fatal("tool routing accepted the account source")
			}
			ctx, cancel := context.WithTimeout(t.Context(), desktopAgentFixtureProbeTimeout)
			defer cancel()
			specs, err := leadDeps.AgentTools.Specs(ctx, store.Bot{Kind: string(botchat.RoleLead)}, botchat.ModeChat)
			if err != nil || len(specs) != len(botchat.P3ToolNames()) {
				t.Fatalf("unexpected qualified lead tools: %v %v", specs, err)
			}
			for _, name := range botchat.P3ToolNames() {
				if !slices.ContainsFunc(specs, func(spec provider.ToolSpec) bool { return spec.Name == name }) {
					t.Fatalf("missing qualified lead tool %s", name)
				}
			}
			tx, err := h.Store.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			pools, poolErr := ports.Quota.QuotaPools(ctx, tx)
			_ = tx.Rollback()
			if poolErr != nil || len(pools) != 1 || pools[0].ID == "" || pools[0].State != "normal" {
				t.Fatalf("startup pool snapshot: %+v %v", pools, poolErr)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- h.RunOn(ctx, ln) }()
			select {
			case <-h.botAgents.startupFenced:
			case <-ctx.Done():
				t.Error("scheduler did not confirm startup reconciliation")
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}
