//go:build cgo && darwin && arm64

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

const (
	qualificationWriteCommand = `{"cmd":"printf 'hello' > hello.txt && printf 'offline-write-witness'"}`
	qualificationWriteModel   = "gpt-6.2-sol" // Incident model ID, used only as a label for scripted replies.
)

// Unlike the conversational smoke, this case uses the production driver, the
// real pinned adapter and Codex CLI, and the Hub's production provider bridge.
// Its only upstream is a local scripted Responses server with no credentials.
func TestLiveP3CodexPrivateCopyWrite(t *testing.T) {
	if os.Getenv("SOUS_TEST_P3_CODEX_WRITE_OFFLINE") != "1" {
		t.Skip("set SOUS_TEST_P3_CODEX_WRITE_OFFLINE=1 to use a real Guest and a scripted local model")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	driver := buildProductionGuest(t, filepath.Join(t.TempDir(), "production-linux-arm64"))
	w, home := qualificationWorkstation(t, qualificationPaths(t), driver)
	s, err := w.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer s.Close()
		checkPreinstalledCodex(t, ctx, s)
	}()
	source := filepath.Join(home, "fixture")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "readme.txt"), []byte("qualification source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "readme.txt"},
		{"-c", "user.name=Sous Qualification", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "base"}} {
		if err := exec.CommandContext(ctx, "git", append([]string{"-C", source}, args...)...).Run(); err != nil {
			t.Fatalf("could not initialize Git qualification fixture: %v", err)
		}
	}
	identity, err := localrun.IdentifySource(source)
	if err != nil {
		t.Fatal(err)
	}
	copy, _, err := localrun.ResolveInitialAgentCopyPin(ctx, localrun.AgentCopySpec{Home: home, Project: ids.New(), Agent: ids.New(), Source: source, SourceIdentity: identity}, true)
	if err != nil || copy.Mode != localrun.AgentCopyGitWrite {
		t.Fatalf("could not pin Git private copy: %v", err)
	}
	x, err := w.OpenAgentWorkspace(ctx, copy, nil)
	if err != nil {
		t.Fatal(err)
	}
	relay, calls := qualificationWriteRelay(t)
	g := startQualificationGuest(t, ctx, x, relay)
	a, _ := guestwork.AgentByID("codex")
	ready := qualificationWait[guestwork.ReadySession](t, ctx, g, begin(t, g.peer, guestwork.SessionStart,
		guestwork.StartSession{Helper: a.ID, Version: a.Version, Run: guestwork.AgentRun{Source: guestwork.SourceSous, Model: qualificationWriteModel}}))
	if ready.Code != "" || ready.SessionID == "" {
		t.Fatalf("pinned Codex did not start: %q", ready.Code)
	}
	g.checkNormal(g.prompt("Use the shell to add hello.txt containing exactly hello, with no newline."), "offline-write-complete")
	g.stop()
	if calls.Load() != 2 {
		t.Fatalf("expected exactly a shell call and result round trip, got %d requests", calls.Load())
	}
	output := t.TempDir()
	dir, point, err := x.Copy.CollectReport(ctx, output, 0, nil)
	if err != nil || !slices.Equal(point.Paths, []string{"hello.txt"}) {
		t.Fatalf("host did not see the one expected private copy change: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(output, dir, "change-0001-after"))
	if err != nil || string(data) != "hello" {
		t.Fatalf("host artifact did not contain the exact fixture bytes: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(source, "hello.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private copy write was not isolated from the source: %v", err)
	}
}

func qualificationWriteRelay(t *testing.T) (qualificationRelay, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string
			Tools []struct{ Type, Name string }
			Input []struct {
				Type, Arguments, Output string
				CallID                  string `json:"call_id"`
			}
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("unexpected request to offline Responses fixture")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Model != qualificationWriteModel {
			t.Error("local tool profile replaced the authoritative upstream model")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var item any
		switch calls.Add(1) {
		case 1:
			if !slices.ContainsFunc(request.Tools, func(tool struct{ Type, Name string }) bool {
				return tool.Type == "function" && tool.Name == "exec_command"
			}) {
				t.Error("Codex exec_command did not reach the Responses upstream")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			item = map[string]any{"type": "function_call", "id": "fc_offline", "call_id": "write_offline", "name": "exec_command", "arguments": qualificationWriteCommand, "status": "completed"}
		case 2:
			var call, result bool
			for _, i := range request.Input {
				if i.CallID != "write_offline" {
					continue
				}
				call = call || i.Type == "function_call" && i.Arguments == qualificationWriteCommand
				result = result || i.Type == "function_call_output" && strings.Contains(i.Output, "offline-write-witness")
			}
			if !call || !result {
				t.Error("no successful shell execution in the follow-up request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			item = map[string]any{"type": "message", "id": "msg_offline", "role": "assistant", "status": "completed", "content": []map[string]any{{"type": "output_text", "text": "offline-write-complete", "annotations": []any{}}}}
		default:
			t.Error("offline Responses fixture exceeded its two-call budget")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(event map[string]any) { b, _ := json.Marshal(event); fmt.Fprintf(w, "data: %s\n\n", b) }
		if calls.Load() == 2 {
			send(map[string]any{"type": "response.output_text.delta", "delta": "offline-write-complete"})
		}
		send(map[string]any{"type": "response.output_item.done", "item": item})
		send(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_offline", "usage": map[string]int{"input_tokens": 10, "output_tokens": 2}}})
	}))
	t.Cleanup(upstream.Close)
	p, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: upstream.URL + "/v1", Client: upstream.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, input guestwork.ModelInput) guestwork.ModelOutput {
		if input.Path == "/v1/responses" {
			var wire struct{ Model string }
			if err := json.Unmarshal([]byte(input.Body), &wire); err != nil || wire.Model != "sous" {
				t.Error("Guest did not use the direct-tool relay alias")
				return guestwork.ModelOutput{Status: 400, Type: "application/json", Body: `{"error":"invalid local tool profile"}`}
			}
		}
		out := provider.ServeHTTPBody(ctx, p, qualificationWriteModel, "", input.Path, []byte(input.Body), provider.ServeLimits{})
		return guestwork.ModelOutput{Status: out.Status, Type: out.ContentType, Body: string(out.Body)}
	}, &calls
}
