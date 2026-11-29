package acp_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
)

const replaySession = "original-session"

type replayChunk struct {
	Session, Kind, Text string
}

func TestLoadSessionOrderedReplayWitness(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		accept bool
	}{
		{"ordered", true}, {"empty", false}, {"wrong-id", false}, {"reversed", false}, {"late", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			// Seed the synthetic agent's retained history out of band. The
			// verifier knows the witness; the client never sends it on ACP.
			want := []replayChunk{
				{replaySession, "user_message_chunk", rand.Text()},
				{replaySession, "agent_message_chunk", rand.Text()},
			}
			dir := t.TempDir()
			raw, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "retained-history.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var mu sync.Mutex
			var observed []replayChunk
			snapshot := func() []replayChunk {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(observed)
			}
			c, err := acp.Start(ctx, acp.Command{
				Path: exe, Dir: dir, Args: []string{"-test.run=^TestLoadReplaySyntheticProcess$"},
				Env: []string{"SOUS_TEST_ACP_LOAD_REPLAY=" + tc.mode}, IsolatedEnv: true, Lifetime: ctx,
			}, acp.Callbacks{OnUpdate: func(id string, u acp.Update) {
				mu.Lock()
				observed = append(observed, replayChunk{id, u.Kind, u.Text})
				mu.Unlock()
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			session, err := c.LoadSession(ctx, replaySession, dir)
			if err != nil || session.ID != replaySession {
				t.Fatalf("load acknowledgement: session=%q error=%v", session.ID, err)
			}
			atLoad := snapshot()
			if got := slices.Equal(atLoad, want); got != tc.accept {
				t.Fatalf("history witness accepted=%t, want %t: %+v", got, tc.accept, atLoad)
			}
			// This RPC is a deterministic barrier, not a delay. The late peer
			// waits for it before sending the very same witness, so the parent
			// cannot accidentally count the notifications at load completion.
			if err := c.SetMode(ctx, replaySession, "replay-test-barrier"); err != nil {
				t.Fatal(err)
			}
			after := snapshot()
			if tc.mode == "late" {
				if len(atLoad) != 0 || !slices.Equal(after, want) {
					t.Fatalf("late history was not observed solely after load: before=%+v after=%+v", atLoad, after)
				}
			} else if !slices.Equal(after, atLoad) {
				t.Fatalf("unexpected history after load: %+v", after)
			}
		})
	}
}

func TestLoadReplaySyntheticProcess(t *testing.T) {
	mode := os.Getenv("SOUS_TEST_ACP_LOAD_REPLAY")
	if mode == "" {
		t.Skip("synthetic ACP subprocess only")
	}
	if err := serveLoadReplayFixture(mode); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0) // Do not emit the test runner's PASS line onto ACP stdout.
}

func serveLoadReplayFixture(mode string) error {
	raw, err := os.ReadFile("retained-history.json")
	if err != nil {
		return err
	}
	var history []replayChunk
	if err := json.Unmarshal(raw, &history); err != nil {
		return err
	}
	if len(history) != 2 {
		return fmt.Errorf("expected two stored history chunks, got %d", len(history))
	}
	out := json.NewEncoder(os.Stdout)
	emit := func() error {
		for _, h := range history {
			params := map[string]any{"sessionId": h.Session, "update": map[string]any{
				"sessionUpdate": h.Kind, "content": map[string]string{"type": "text", "text": h.Text},
			}}
			if err := out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": params}); err != nil {
				return err
			}
		}
		return nil
	}
	// Only this ordered transcript is allowed. A second load, session/new,
	// or a prompt is an unexpected request, not another source of evidence.
	methods := []string{"initialize", "session/load", "session/set_mode"}
	in := bufio.NewScanner(os.Stdin)
	for _, method := range methods {
		if !in.Scan() {
			return fmt.Errorf("missing %s request: %v", method, in.Err())
		}
		var req struct {
			Method string
			ID     json.RawMessage
			Params map[string]json.RawMessage
		}
		if err := json.Unmarshal(in.Bytes(), &req); err != nil {
			return err
		}
		if req.Method != method || len(req.ID) == 0 {
			return fmt.Errorf("expected %s, got %s", method, req.Method)
		}
		respond := func(result any) error {
			return out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch method {
		case "initialize":
			if err := respond(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]bool{"loadSession": true}}); err != nil {
				return err
			}
		case "session/load":
			var cwd, id string
			var servers []json.RawMessage
			if len(req.Params) != 3 || json.Unmarshal(req.Params["sessionId"], &id) != nil || id != replaySession ||
				json.Unmarshal(req.Params["cwd"], &cwd) != nil || !filepath.IsAbs(cwd) ||
				json.Unmarshal(req.Params["mcpServers"], &servers) != nil || servers == nil || len(servers) != 0 {
				return fmt.Errorf("invalid session/load arguments")
			}
			switch mode {
			case "empty", "late":
			case "wrong-id":
				for i := range history {
					history[i].Session = "other-session"
				}
			case "reversed":
				slices.Reverse(history)
			case "ordered":
			default:
				return fmt.Errorf("unknown replay fixture mode %q", mode)
			}
			if mode != "empty" && mode != "late" {
				if err := emit(); err != nil {
					return err
				}
			}
			// A successful response contains no session ID or history.
			if err := respond(struct{}{}); err != nil {
				return err
			}
		case "session/set_mode":
			if mode == "late" {
				if err := emit(); err != nil {
					return err
				}
			}
			if err := respond(struct{}{}); err != nil {
				return err
			}
		}
	}
	if in.Scan() {
		return fmt.Errorf("unexpected ACP request after barrier")
	}
	return in.Err()
}
