//go:build cgo && darwin && arm64

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

const (
	qualificationWriteCommand = `{"cmd":"printf 'hello' >> hello.txt && printf 'offline-write-witness'"}`
	qualificationFreshTask    = "qualification-fresh-task"
	qualificationFreshDone    = "QUALIFICATION-FRESH-CONTINUED"
	qualificationFreshBudget  = 10
	qualificationWriteModel   = "gpt-6.2-sol" // Incident model ID, used only as a label for scripted replies.
)

// Unlike the conversational smoke, this case uses the production driver, the
// real pinned adapter and Codex CLI, and the Hub's production provider bridge.
// Its only upstream is a local scripted Responses server with no credentials.
func TestLiveP3CodexPrivateCopyWrite(t *testing.T) {
	if os.Getenv("SOUS_TEST_P3_CODEX_WRITE_OFFLINE") != "1" {
		t.Skip("set SOUS_TEST_P3_CODEX_WRITE_OFFLINE=1 to use a real Guest and a scripted local model")
	}
	runCodexPrivateCopyQualification(t, false, false)
}

func TestLiveP3CodexFreshRecovery(t *testing.T) {
	mode := os.Getenv("SOUS_TEST_P3_CODEX_FRESH")
	switch mode {
	case "":
		t.Skip("set SOUS_TEST_P3_CODEX_FRESH=offline (or upstream with explicit model authorization)")
	case "offline":
		runCodexPrivateCopyQualification(t, true, false)
	case "upstream":
		if os.Getenv("SOUS_TEST_P3_ALLOW_UPSTREAM") != "1" {
			t.Fatal("missing explicit upstream authorization")
		}
		runCodexPrivateCopyQualification(t, true, true)
	default:
		t.Fatal("invalid SOUS_TEST_P3_CODEX_FRESH mode")
	}
}

func runCodexPrivateCopyQualification(t *testing.T, fresh, upstream bool) {
	t.Helper()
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
	relay, calls := qualificationWriteRelay(t, fresh && !upstream)
	var baseline *localrun.AgentCopyBaseline
	startGuest := func(relay qualificationRelay, start guestwork.StartSession) (*qualificationGuest, guestwork.ReadySession) {
		t.Helper()
		x, err := w.OpenAgentWorkspace(ctx, copy, baseline)
		if err != nil {
			t.Fatal(err)
		}
		if baseline == nil {
			pinned := x.Copy.Baseline()
			baseline = &pinned
		}
		g := startQualificationGuest(t, ctx, x, relay)
		ready := qualificationWait[guestwork.ReadySession](t, ctx, g, begin(t, g.peer, guestwork.SessionStart, start))
		return g, ready
	}
	a, ok := guestwork.AgentByID("codex")
	if !ok || a.Version != "2.10.0" {
		t.Fatal("fixture expects the exact Codex ACP 2.10.0 pin")
	}
	start := guestwork.StartSession{Helper: a.ID, Version: a.Version, Run: guestwork.AgentRun{Source: guestwork.SourceSous, Model: qualificationWriteModel}}
	g, ready := startGuest(relay, start)
	if ready.Code != "" || ready.Loaded || ready.SessionID == "" {
		t.Fatalf("pinned Codex did not start: %q", ready.Code)
	}
	g.checkNormal(g.prompt("Task "+qualificationFreshTask+": use the shell to append hello once to hello.txt, with no newline."), "offline-write-complete")
	g.stop()
	if calls.Load() != 2 {
		t.Fatalf("expected exactly a shell call and result round trip, got %d requests", calls.Load())
	}
	before, err := g.workspace.Copy.Checkpoint(ctx)
	if err != nil || !slices.Equal(before.Paths, []string{"hello.txt"}) {
		t.Fatalf("first session did not leave the expected checkpoint: %v", err)
	}
	if fresh {
		// This VM contains exactly one private agent. Move its entire Codex
		// state (including any CLI index) out of the path used by session/load.
		// The host copy and its checkpoint must survive independently.
		func() {
			s, err := w.Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var out bytes.Buffer
			const quarantine = `set -eu; set -- /home/sousa*/.codex-sous; [ "$#" = 1 ]; [ -d "$1/sessions" ]; mv -- "$1" "$1.qualification-old"`
			code, err := s.Stream(ctx, "root", "/", nil, []string{"/bin/sh", "-c", quarantine}, nil, &out, 30*time.Second)
			if err != nil || code != 0 {
				t.Fatalf("could not isolate old fixture session: exit=%d (%v)", code, err)
			}
		}()
		load := start
		load.LoadSessionID = ready.SessionID
		lost, refusal := startGuest(relay, load)
		lost.retire(false)
		if refusal.Code != "load_uncertain" || refusal.Loaded || refusal.SessionID != "" || lost.modelCalls != 0 ||
			!errors.Is(autowork.CheckRecoveryLoadReady(ready.SessionID, refusal), autowork.ErrRecoveryUncertain) {
			t.Fatalf("expected the pinned adapter's missing-session refusal without a model call: %+v", refusal)
		}
		freshRelay := relay
		var readProof *atomic.Bool
		if upstream {
			freshRelay, start.Run.Model, readProof = freshUpstreamRelay(t)
		}
		var next guestwork.ReadySession
		g, next = startGuest(freshRelay, start)
		if next.Code != "" || next.Loaded || next.SessionID == "" || next.SessionID == ready.SessionID {
			t.Fatalf("qualification-only fresh start did not get a distinct session: %+v", next)
		}
		// Exercise the new-session transport separately from Hub policy: an
		// uncertain load must not automatically fall back in production.
		brief := "Original session lost; resume original task " + qualificationFreshTask + ". The host checkpoint already records hello.txt with exactly hello. " +
			"Do not repeat the append or call any write tool. Use a read-only shell tool to verify hello.txt and print fresh-read-witness; then respond only " + qualificationFreshDone + "."
		g.checkNormal(g.prompt(brief), qualificationFreshDone)
		g.stop()
		if !upstream && calls.Load() != 4 {
			t.Fatalf("expected four scripted Responses requests, got %d", calls.Load())
		}
		if upstream && !readProof.Load() {
			t.Fatal("upstream did not receive the completed read-only tool result")
		}
		t.Log("old session unavailable; distinct ACP session consumed the brief; no second write")
	}
	output := t.TempDir()
	dir, point, err := g.workspace.Copy.CollectReport(ctx, output, 0, nil)
	if err != nil || point.ManifestDigest != before.ManifestDigest || !slices.Equal(point.Paths, before.Paths) {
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

type qualificationInputItem struct {
	Type, Arguments, Output string
	Content                 json.RawMessage
	CallID                  string `json:"call_id"`
}

func qualificationWriteRelay(t *testing.T, fresh bool) (qualificationRelay, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string
			Tools []struct{ Type, Name string }
			Input []qualificationInputItem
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
		text := ""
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
			text = "offline-write-complete"
		case 3:
			if !fresh || !slices.ContainsFunc(request.Input, func(i qualificationInputItem) bool {
				return bytes.Contains(i.Content, []byte(qualificationFreshTask)) && bytes.Contains(i.Content, []byte("Do not repeat the append"))
			}) {
				t.Error("fresh session did not receive the original task and no-replay brief")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			item = map[string]any{"type": "function_call", "id": "fc_fresh", "call_id": "read_fresh", "name": "exec_command", "arguments": `{"cmd":"test \"$(cat hello.txt)\" = hello && printf fresh-read-witness"}`, "status": "completed"}
		case 4:
			var read bool
			for _, i := range request.Input {
				read = read || i.CallID == "read_fresh" && i.Type == "function_call_output" && strings.Contains(i.Output, "fresh-read-witness")
			}
			if !fresh || !read {
				t.Error("fresh session did not read the retained private copy")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			text = qualificationFreshDone
		default:
			t.Error("offline Responses fixture exceeded its scripted budget")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(event map[string]any) { b, _ := json.Marshal(event); fmt.Fprintf(w, "data: %s\n\n", b) }
		if text != "" {
			item = map[string]any{"type": "message", "id": "msg_offline", "role": "assistant", "status": "completed", "content": []map[string]any{{"type": "output_text", "text": text, "annotations": []any{}}}}
			send(map[string]any{"type": "response.output_text.delta", "delta": text})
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

// Only the recovered turn uses a real model. Count at the HTTP transport,
// including failures and retries. Models enumeration is served locally.
func freshUpstreamRelay(t *testing.T) (qualificationRelay, string, *atomic.Bool) {
	t.Helper()
	const prefix = "SOUS_TEST_P3_CODEX_"
	base, err := url.Parse(os.Getenv(prefix + "BASE_URL"))
	key, model := os.Getenv(prefix+"API_KEY"), os.Getenv(prefix+"MODEL")
	if err != nil || !validQualificationEndpoint(base) || !guestwork.ValidKey(key) || model == "" {
		t.Fatal("set the authorized Codex endpoint, key and model in the qualification environment")
	}
	transport := &http.Transport{DisableKeepAlives: true, TLSHandshakeTimeout: 10 * time.Second}
	t.Cleanup(transport.CloseIdleConnections)
	var attempts, requests, inputTokens, outputTokens, cachedTokens atomic.Int32
	var readProof atomic.Bool
	client := &http.Client{Timeout: 80 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: qualificationTransport(func(req *http.Request) (*http.Response, error) {
			if attempts.Add(1) > qualificationFreshBudget {
				return nil, errors.New("fresh qualification HTTP budget exhausted")
			}
			requests.Add(1)
			return transport.RoundTrip(req)
		})}
	p, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: strings.TrimRight(base.String(), "/"), APIKey: key, Client: client})
	if err != nil {
		t.Fatal("could not configure authorized Codex qualification client")
	}
	t.Cleanup(func() {
		t.Logf("upstream HTTP attempts=%d/%d; reported input=%d output=%d cached=%d tokens", requests.Load(), qualificationFreshBudget,
			inputTokens.Load(), outputTokens.Load(), cachedTokens.Load())
	})
	return func(ctx context.Context, req guestwork.ModelInput) guestwork.ModelOutput {
		var transcript struct{ Input []qualificationInputItem }
		if json.Unmarshal([]byte(req.Body), &transcript) == nil {
			for _, i := range transcript.Input {
				if i.Type == "function_call_output" && strings.Contains(i.Output, "fresh-read-witness") {
					readProof.Store(true)
				}
			}
		}
		out := provider.ServeHTTPBody(ctx, p, model, "", req.Path, []byte(req.Body), provider.ServeLimits{MaxTokens: 1024})
		inputTokens.Add(int32(out.Usage.InputTokens))
		outputTokens.Add(int32(out.Usage.OutputTokens))
		cachedTokens.Add(int32(out.Usage.CachedTokens))
		if bytes.Contains(out.Body, []byte(key)) {
			return guestwork.ModelOutput{Status: 502, Type: "application/json", Body: `{"error":"unsafe qualification reply"}`}
		}
		return guestwork.ModelOutput{Status: out.Status, Type: out.ContentType, Body: string(out.Body)}
	}, model, &readProof
}

type qualificationTransport func(*http.Request) (*http.Response, error)

func (f qualificationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
