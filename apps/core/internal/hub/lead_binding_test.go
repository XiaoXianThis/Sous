package hub

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func fixtureModule(name, identity string) AgentFactory {
	return func(AgentDeps) (AgentModule, error) {
		return AgentModule{Name: name, Identity: identity, Start: func(context.Context) {}, Wait: func() {}, PauseIfIdle: func() bool { return true }, Resume: func() {}}, nil
	}
}

func TestSavedACPBindingMigratesToLead(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	saved, _ := json.Marshal(bindingState{Selection: "acp", Generation: 4, Identity: "same"})
	if err := st.SetSetting(ctx, bindingKey, string(saved)); err != nil {
		t.Fatal(err)
	}
	deps := AgentDeps{Config: config.ForLocalWorkspace(t.TempDir()), Log: eventlog.New(st, event.NewBus())}
	catalog := LocalAgents{Default: leadChoice, Choices: map[string]AgentFactory{"acp": fixtureModule("acp", "same"), leadChoice: fixtureModule(leadChoice, "same")}}
	b, err := newBindings(ctx, deps, catalog)
	if err != nil {
		t.Fatal(err)
	}
	got := b.status(ctx)
	if got.Module != leadChoice || got.Selection != leadChoice || got.Generation != 5 || got.Notice != "" || len(got.Choices) != 3 {
		t.Fatalf("after migration: %+v", got)
	}
	// The migration is stored: a restart opens the lead without a notice.
	again, err := newBindings(ctx, deps, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.status(ctx); got.Module != leadChoice || got.Generation != 5 || got.Notice != "" {
		t.Fatalf("after restart: %+v", got)
	}
}

func TestChangedProfileDoesNotMigrateSilently(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	saved, _ := json.Marshal(bindingState{Selection: "acp", Generation: 2, Identity: "applied"})
	if err := st.SetSetting(ctx, bindingKey, string(saved)); err != nil {
		t.Fatal(err)
	}
	deps := AgentDeps{Config: config.ForLocalWorkspace(t.TempDir()), Log: eventlog.New(st, event.NewBus())}
	catalog := LocalAgents{Default: leadChoice, Choices: map[string]AgentFactory{"acp": fixtureModule("acp", "edited"), leadChoice: fixtureModule(leadChoice, "edited")}}
	b, err := newBindings(ctx, deps, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.status(ctx); got.Module != "" || got.Selection != leadChoice || got.Notice == "" {
		t.Fatalf("an edited profile was connected: %+v", got)
	}
}

func TestLeadIsTheDefaultOnceAModelExists(t *testing.T) {
	ctx := context.Background()
	for _, configured := range []bool{false, true} {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		lead := fixtureModule(leadChoice, "x")
		if !configured {
			lead = func(AgentDeps) (AgentModule, error) { return AgentModule{}, errBindingUnavailable }
		}
		deps := AgentDeps{Config: config.ForLocalWorkspace(t.TempDir()), Log: eventlog.New(st, event.NewBus())}
		b, err := newBindings(ctx, deps, LocalAgents{Default: leadChoice, Choices: map[string]AgentFactory{"acp": fixtureModule("acp", "x"), leadChoice: lead}})
		if err != nil {
			t.Fatal(err)
		}
		got := b.status(ctx)
		if configured && (got.Module != leadChoice || got.State != "configured") {
			t.Errorf("configured: %+v", got)
		}
		if !configured && (got.Module != "" || got.State != "unconfigured" || got.Notice != "") {
			t.Errorf("unconfigured: %+v", got)
		}
		st.Close()
	}
}
