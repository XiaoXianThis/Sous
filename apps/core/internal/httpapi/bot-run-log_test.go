package httpapi_test

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestRunLogStaysInChildTimeline(t *testing.T) {
	f := newP3Fixture(t, filepath.Join(t.TempDir(), "hub.db"), true)
	ctx := t.Context()
	b := botchat.AgentBinding{AgentID: testAgentID, RuntimeEpoch: 1, SessionIncarnation: 1}
	p, _, err := f.router.PrepareAgentLaunchPrompt(ctx, b, "Go ahead")
	if err != nil {
		t.Fatal(err)
	}
	mcp := botwork.AgentMCP{Router: f.router, Binding: b}
	out := guestwork.TurnOutput{Outcome: guestwork.TurnNormalEnd, Summary: "Warning: fixture diagnostic\n## Changed the login page\n2026-11-26T12:34:56Z ERROR API_KEY=fixture-secret", StopReason: "end_turn", Evidence: "acp_response"}
	clean, err := mcp.ObserveTurn(ctx, p.Intent.TurnNo, 1, out)
	if err != nil || clean != "## Changed the login page" {
		t.Fatalf("turn output: %q, %v", clean, err)
	}

	f.login(t)
	childPath := "/api/v1/conversations/" + testChildID + "/messages"
	var page struct{ Messages []map[string]any }
	if code := f.do(t, http.MethodGet, childPath, nil, &page); code != 200 {
		t.Fatalf("child messages: %d %+v", code, page)
	}
	idx := slices.IndexFunc(page.Messages, func(m map[string]any) bool { return m["presentation"] == "run_log" })
	if idx < 0 {
		t.Fatalf("missing child log: %+v", page)
	}
	row := page.Messages[idx]
	if row["run_log"] != "Warning: fixture diagnostic\n2026-11-26T12:34:56Z ERROR API_KEY=***" || row["body"] != "" || row["summary"] != nil ||
		len(row["to"].([]any)) != 0 || len(row["receipts"].([]any)) != 0 {
		t.Fatalf("unexpected child log: %+v", row)
	}
	if _, err := f.log.Store.ResolveMessage(ctx, f.main.ID, row["id"].(string)); err == nil {
		t.Fatal("parent can resolve a child-only log")
	}
	for _, path := range []string{"/api/v1/conversations", "/api/v1/conversations/" + testChildID, "/api/v1/conversations/" + f.main.ID + "/messages"} {
		var data json.RawMessage
		if code := f.do(t, http.MethodGet, path, nil, &data); code != 200 || strings.Contains(string(data), "fixture diagnostic") {
			t.Fatalf("unexpected response on %s: %d %s", path, code, data)
		}
	}
}

func TestHistoricalBotTaskSummariesExcludeDiagnostics(t *testing.T) {
	f := newP3Fixture(t, filepath.Join(t.TempDir(), "hub.db"), true)
	f.write(t, func(w *store.Writer) error {
		// Reproduce an older task whose stored summary was raw Codex output.
		if _, err := w.Tx().Exec(`UPDATE auto_work SET state='done',result=? WHERE id=?`, `{"summary":"Warning: old result log\nError: old error"}`, testTaskID); err != nil {
			return err
		}
		return w.AppendTaskReport(f.main, testTaskID, "done", "Warning: old report body", "Warning: old report label", "done", false)
	})
	f.login(t)
	for _, path := range []string{"/api/v1/auto-tasks/" + testTaskID, "/api/v1/conversations", "/api/v1/conversations/" + f.main.ID, "/api/v1/conversations/" + f.main.ID + "/messages"} {
		var data json.RawMessage
		if code := f.do(t, http.MethodGet, path, nil, &data); code != 200 || strings.Contains(string(data), "Warning:") || strings.Contains(string(data), "Error:") {
			t.Fatalf("expected category-only historical report on %s: %d %s", path, code, data)
		}
	}
}
