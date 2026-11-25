package hub

import (
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestSameAgentSession(t *testing.T) {
	ref := store.AgentRef{ID: "agent", TaskID: "task", CopyID: "copy", ACPSessionID: "session", RuntimeEpoch: 2,
		SessionIncarnation: 1, State: "ready", Version: 3, Pool: store.PoolBinding{PoolID: "pool", BindingRevision: 1}}
	live := ref
	live.State, live.Version = "running", 4
	if !sameAgentSession(live, ref) {
		t.Fatal("state or version change invalidated the same session")
	}
	for _, tc := range []struct {
		name   string
		change func(*store.AgentRef)
	}{
		{"agent", func(a *store.AgentRef) { a.ID = "other" }},
		{"copy", func(a *store.AgentRef) { a.CopyID = "other" }},
		{"session", func(a *store.AgentRef) { a.ACPSessionID = "other" }},
		{"epoch", func(a *store.AgentRef) { a.RuntimeEpoch++ }},
		{"incarnation", func(a *store.AgentRef) { a.SessionIncarnation++ }},
		{"pool revision", func(a *store.AgentRef) { a.Pool.BindingRevision++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := ref
			tc.change(&stale)
			if sameAgentSession(live, stale) {
				t.Fatal("accepted a different session binding")
			}
		})
	}
}
