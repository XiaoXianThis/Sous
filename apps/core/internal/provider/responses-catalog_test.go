package provider_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

func TestResponsesLeadDelegateGoCLI(t *testing.T) {
	var delegate provider.ToolSpec
	for _, spec := range botchat.ToolSpecs(botchat.RoleLead, botchat.ModeChat) {
		if spec.Name == "delegate" {
			delegate = provider.ToolSpec(spec)
		}
	}
	now := time.Unix(1_800_000_000, 0)
	deadline := fmt.Sprint(now.Add(time.Hour).UnixMilli())
	const scope = `"paths":["main.go"]`
	dev := func(title, brief, paths string) string {
		return fmt.Sprintf(`{"helper":"codex","authorization_id":"grant-1","title":%q,"brief":%q,"kind":"dev","scope":{"objects":[{"type":"project","id":"go-cli"}],"operations":["execute"],%s},"deadline":%s,"acceptance":"go test ./... passes","verify":"go test ./..."}`, title, brief, paths, deadline)
	}
	valid := dev("Implement CLI", "Implement the CLI in main.go", scope)
	second := dev("Test CLI", "Add independent CLI tests in main_test.go", `"paths":["main_test.go"]`)
	for _, tc := range []struct {
		name, args, pointer, rule string
		wireOK, parserOK          bool
	}{
		{"independent parallel Codex dev calls", valid, "", "", true, true},
		{"unknown kind", strings.Replace(valid, `"kind":"dev"`, `"kind":"private-marker"`, 1), "/kind", "enum", false, false},
		{"empty title", strings.Replace(valid, `"title":"Implement CLI"`, `"title":""`, 1), "/title", "minLength", false, false},
		{"long title", strings.Replace(valid, "Implement CLI", strings.Repeat("中", 321), 1), "/title", "maxLength", false, false},
		{"empty operations", strings.Replace(valid, `["execute"]`, `[]`, 1), "/scope/operations", "minItems", false, false},
		{"too many paths", strings.Replace(valid, scope, `"paths":[`+strings.Repeat(`"p",`, 32)+`"last"]`, 1), "/scope/paths", "maxItems", false, false},
		{"undeclared scope field", strings.Replace(valid, scope, scope+`,"private-marker":"private-value-marker"`, 1), "/scope", "additionalProperties", false, false},
		{"null optional list", strings.TrimSuffix(valid, "}") + `,"depends_on":null}`, "/depends_on", "type", false, false},
		{"non-lexical integer", strings.Replace(valid, deadline, deadline+".0", 1), "", "", true, false},
		{"seconds", strings.Replace(valid, deadline, fmt.Sprint(now.Add(time.Hour).Unix()), 1), "", "", true, false},
		{"duplicate paths", strings.Replace(valid, scope, `"paths":["main.go","main.go"]`, 1), "/scope/paths", "uniqueItems", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argsList := []string{tc.args}
			if tc.parserOK {
				argsList = append(argsList, second)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input struct {
					Tools []struct {
						Parameters json.RawMessage `json:"parameters"`
					} `json:"tools"`
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Tools) != 1 {
					t.Errorf("wrong request tool catalog: %v", err)
					w.WriteHeader(400)
					return
				}
				wire := input.Tools[0].Parameters
				assertDelegateSchemaCompatibility(t, delegate.Schema, wire)
				var schema jsonschema.Schema
				if err := json.Unmarshal(wire, &schema); err != nil {
					t.Errorf("invalid wire schema: %v", err)
					return
				}
				resolved, err := schema.Resolve(nil)
				if err != nil {
					t.Errorf("unresolvable wire schema: %v", err)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for i, raw := range argsList {
					var args any
					if err := json.Unmarshal([]byte(raw), &args); err != nil || (resolved.Validate(args) == nil) != tc.wireOK {
						t.Errorf("wrong wire validation for call %d: %v", i, err)
					}
					fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"d%d\",\"name\":\"delegate\",\"arguments\":%q}}\n\n", i, raw)
				}
			}))
			defer server.Close()
			p, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			out, err := p.Stream(t.Context(), (provider.Request{Model: "fixture", Tools: []provider.ToolSpec{delegate}}).WithToolArgumentErrors(), nil)
			calls := out.Message.ToolCalls()
			if err != nil || len(calls) != len(argsList) {
				t.Fatalf("got %d calls, want %d: %v", len(calls), len(argsList), err)
			}
			for i, call := range calls {
				issue, invalid := call.ArgumentIssue()
				if invalid != (tc.rule != "") || issue.Pointer != tc.pointer || issue.Rule != tc.rule ||
					invalid && issue.Expectation == "" || strings.Contains(fmt.Sprint(issue), "private-") {
					t.Fatalf("wrong original-schema validation for call %d: %+v", i, issue)
				}
				parsed, err := botchat.ParseTool(botchat.RoleLead, botchat.ModeChat, "delegate", call.Args, now)
				if (err == nil) != tc.parserOK || err != nil && !errors.Is(err, botchat.ErrInvalid) {
					t.Fatalf("wrong Bot parser validation for call %d: %v", i, err)
				}
				if tc.parserOK {
					dev := parsed.(*botchat.DelegateArgs)
					if wantPath := []string{"main.go", "main_test.go"}[i]; !reflect.DeepEqual(dev.Scope.Paths, []string{wantPath}) ||
						dev.Kind != "dev" || dev.Helper != "codex" || dev.Verify != "go test ./..." || len(dev.DependsOn) != 0 {
						t.Fatalf("call %d is not an independent Go CLI task: %+v", i, dev)
					}
				}
			}
		})
	}
}

func assertDelegateSchemaCompatibility(t *testing.T, original, sent json.RawMessage) {
	t.Helper()
	var want, got map[string]any
	if json.Unmarshal(original, &want) != nil || json.Unmarshal(sent, &got) != nil {
		t.Error("invalid delegate schema")
		return
	}
	var adjust func(map[string]any)
	adjust = func(node map[string]any) {
		if unique, ok := node["uniqueItems"].(bool); ok {
			delete(node, "uniqueItems")
			if unique {
				description, _ := node["description"].(string)
				node["description"] = strings.TrimSpace(description + " Array items must be unique; do not include duplicates.")
			}
		}
		if props, ok := node["properties"].(map[string]any); ok {
			for _, p := range props {
				adjust(p.(map[string]any))
			}
		}
		if items, ok := node["items"].(map[string]any); ok {
			adjust(items)
		}
	}
	adjust(want)
	if !reflect.DeepEqual(got, want) {
		t.Error("wire schema changed outside the uniqueness compatibility rule")
	}
}

func TestResponsesBuiltInToolCatalogsSerialize(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil || !json.Valid(raw) || r.URL.Path != "/responses" {
			t.Errorf("not a Responses JSON request: %s (%v)", r.URL.Path, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer server.Close()
	p, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []botchat.Role{botchat.RoleLead, botchat.RoleSupervisor} {
		for _, mode := range []botchat.TurnMode{botchat.ModeChat, botchat.ModeTriage} {
			var tools []provider.ToolSpec
			for _, spec := range botchat.ToolSpecs(role, mode) {
				tools = append(tools, provider.ToolSpec(spec))
			}
			if _, err := p.Stream(t.Context(), provider.Request{Model: "fixture", Tools: tools}, nil); err != nil {
				t.Fatalf("%s/%s tool catalog rejected: %v", role, mode, err)
			}
		}
	}
	var guest []provider.ToolSpec
	for _, tool := range guestwork.GuestTools() {
		schema, err := json.Marshal(tool["inputSchema"])
		if err != nil {
			t.Fatal(err)
		}
		guest = append(guest, provider.ToolSpec{Name: tool["name"].(string), Schema: schema})
	}
	if _, err := p.Stream(t.Context(), provider.Request{Model: "fixture", Tools: guest}, nil); err != nil {
		t.Fatalf("guest tool catalog rejected: %v", err)
	}
}
