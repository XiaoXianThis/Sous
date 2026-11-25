package main

import (
	"context"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acpagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/leadagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// desktopAgents is the desktop catalog: the resident lead ("Sous", the
// default), the ACP supervisor (advanced) and none. The desktop shell still
// passes --agent acp; both mean "the first-party default" here.
func desktopAgents(profile acpagent.DesktopProfile, agent string, auto *autowork.Config) hub.LocalAgents {
	def := agent
	if def == "acp" || def == "lead" {
		def = leadagent.Name
	}
	return hub.LocalAgents{
		Default:   def,
		Choices:   map[string]hub.AgentFactory{leadagent.Name: leadFactory(profile), "acp": profile.Module},
		Models:    profile,
		AutoWork:  auto,
		AutoModel: helperModel(profile),
		AgentModels: func(identity, _ string) (hub.DesktopAgentModel, bool) {
			return desktopHelperSlot(profile, identity)
		},
	}
}

// leadFactory assembles the lead from the desktop model profile.
func leadFactory(profile acpagent.DesktopProfile) hub.AgentFactory {
	return func(d hub.AgentDeps) (hub.AgentModule, error) {
		m, prov, identity, ok, err := profile.LeadModel()
		if err != nil {
			return hub.AgentModule{}, err
		}
		if !ok {
			return hub.AgentModule{}, errors.New("还没有配置负责人的模型")
		}
		var compactor store.PoolBinding
		if m.KeyEnv == "" {
			compactor = (hub.DesktopAgentModel{SlotID: m.SlotID, SlotRevision: m.SlotRevision}).PoolBinding()
		}
		return desktopLead(d, leadagent.Options{
			Model: leadagent.Model{ID: m.ID, Effort: m.Effort, Identity: identity, Provider: prov},
			Probe: func(ctx context.Context) error { return acpagent.ProbeModel(ctx, prov, m) },
		}, compactor)
	}
}

func desktopHelperSlot(profile acpagent.DesktopProfile, identity string) (hub.DesktopAgentModel, bool) {
	m, prov, ok := profile.AgentHelperModel(identity)
	if !ok {
		return hub.DesktopAgentModel{}, false
	}
	return hub.DesktopAgentModel{SlotID: m.SlotID, SlotRevision: m.SlotRevision,
		Model: autowork.Model{Identity: identity, ID: m.ID, Effort: m.Effort, Provider: prov}}, true
}

// helperModel gives local helpers the profile's helper model (the lead's
// model unless a separate one is set), only while the profile still is
// the one the bound lead was assembled from.
func helperModel(profile acpagent.DesktopProfile) func(string) (autowork.Model, bool) {
	return func(identity string) (autowork.Model, bool) {
		_, _, lead, ok, err := profile.LeadModel()
		if err != nil || !ok || lead != identity {
			return autowork.Model{}, false
		}
		m, prov, _, ok, err := profile.HelperModel()
		if err != nil || !ok {
			return autowork.Model{}, false
		}
		return autowork.Model{Identity: identity, ID: m.ID, Effort: m.Effort, Provider: prov}, true
	}
}
