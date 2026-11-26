package hub

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Only an owner whose latest turn finished done, with nothing active, is idle
// at the fence. Anything else keeps the missing-evidence path.
func TestAgentIdleAtFence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		states []string
		want   bool
	}{
		{"finished turn", []string{"done", "done"}, true},
		{"no turns", nil, false},
		{"running latest", []string{"done", "running"}, false},
		{"intended latest", []string{"done", "intended"}, false},
		{"interrupted latest", []string{"done", "interrupted"}, false},
		{"failed latest", []string{"done", "failed"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "turns.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE bot_agent_turns (agent_id TEXT NOT NULL, turn_no INTEGER NOT NULL,
			 record TEXT NOT NULL, state TEXT GENERATED ALWAYS AS (json_extract(record,'$.State')) VIRTUAL NOT NULL,
			 PRIMARY KEY(agent_id,turn_no))`); err != nil {
				t.Fatal(err)
			}
			insert := func(agent string, n int, state string) {
				if _, err := db.Exec(`INSERT INTO bot_agent_turns(agent_id,turn_no,record) VALUES(?,?,json_object('State',?))`, agent, n, state); err != nil {
					t.Fatal(err)
				}
			}
			for i, s := range tc.states {
				insert("owner", i+1, s)
			}
			// Another agent's turns must not decide this owner's state.
			insert("other", 1, "done")
			insert("other", 9, "running")
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if got, err := agentIdleAtFence(ctx, tx, store.AgentRef{ID: "owner"}); err != nil || got != tc.want {
				t.Fatalf("idle = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}
