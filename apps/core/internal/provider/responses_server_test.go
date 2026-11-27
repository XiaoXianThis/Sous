package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type scripted struct {
	got  []Request
	resp []Message
}

func (s *scripted) Name() string { return "scripted" }
func (s *scripted) Stream(_ context.Context, req Request, _ func(Delta)) (Response, error) {
	s.got = append(s.got, req)
	m := s.resp[0]
	s.resp = s.resp[1:]
	return Response{Message: m, Usage: Usage{InputTokens: 10, OutputTokens: 3}}, nil
}

func TestResponsesRoundTripsToolCalls(t *testing.T) {
	p := &scripted{resp: []Message{{Role: RoleAssistant, Parts: []Part{{Text: "Running tests."}, {ToolCall: &ToolCall{ID: "c1", Name: "shell", Args: json.RawMessage(`{"command":["bash","-lc","make test"]}`)}}, {ToolCall: &ToolCall{ID: "c2", Name: "apply_patch", Args: json.RawMessage(`{"input":"*** Begin Patch"}`)}}}}}}
	body := `{"model":"x","instructions":"be brief","stream":true,
	 "input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"dev note"}]},
	  {"type":"message","role":"user","content":[{"type":"input_text","text":"fix it"}]},
	  {"type":"reasoning","summary":[]},
	  {"type":"function_call","call_id":"a","name":"shell","arguments":"{\"command\":[\"ls\"]}"},
	  {"type":"function_call_output","call_id":"a","output":"main.go"}],
	 "tools":[{"type":"function","name":"shell","parameters":{"type":"object"}},{"type":"custom","name":"apply_patch","format":{"type":"grammar"}},{"type":"web_search"}]}`
	out := ServeHTTPBody(context.Background(), p, "host-model", "", "/v1/responses", []byte(body), ServeLimits{})
	if out.Status != 200 || out.ContentType != "text/event-stream" {
		t.Fatalf("status %d %s: %s", out.Status, out.ContentType, out.Body)
	}
	req := p.got[0]
	if req.Model != "host-model" || !strings.Contains(req.System, "be brief") || !strings.Contains(req.System, "dev note") {
		t.Fatalf("request %+v", req)
	}
	if len(req.Tools) != 2 || len(req.Messages) != 3 || req.Messages[1].ToolCalls()[0].ID != "a" || req.Messages[2].Parts[0].ToolResult.Content != "main.go" {
		t.Fatalf("translated %+v", req)
	}
	s := string(out.Body)
	for _, want := range []string{"response.created", `"delta":"Running tests."`, `"type":"function_call"`, `"call_id":"c1"`, `"type":"custom_tool_call"`, `"input":"*** Begin Patch"`, "response.completed", `"output_tokens":3`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, s)
		}
	}
}

func TestResponsesBotNamespaceKeepsReplayAndRejectsNativeTools(t *testing.T) {
	p := &scripted{resp: []Message{
		{Role: RoleAssistant, Parts: []Part{{ToolCall: &ToolCall{Name: "mcp__sous__reply", ID: "new", Args: json.RawMessage(`{}`)}}}},
		{Role: RoleAssistant, Parts: []Part{{ToolCall: &ToolCall{Name: "native", ID: "bad", Args: json.RawMessage(`{}`)}}}},
	}}
	body := []byte(`{"stream":true,"input":[{"role":"user","content":"message"},
		{"type":"function_call","namespace":"mcp__sous","name":"reply","call_id":"old","arguments":"{}"},
		{"type":"function_call_output","call_id":"old","output":"receipt"}],
		"tools":[{"type":"function","name":"native"},
		{"type":"namespace","name":"mcp__other","tools":[{"type":"function","name":"reply"}]},
		{"type":"namespace","name":"mcp__sous","tools":[{"type":"function","name":"reply","parameters":{"type":"object"}}]}]}`)
	limits := ServeLimits{OnlyFunctionNamespace: "mcp__sous"}
	out := ServeHTTPBody(t.Context(), p, "fixture", "", "/v1/responses", body, limits)
	if out.Status != 200 || !strings.Contains(string(out.Body), `"namespace":"mcp__sous"`) || !strings.Contains(string(out.Body), `"name":"reply"`) {
		t.Fatalf("namespaced call: %d %s", out.Status, out.Body)
	}
	req := p.got[0]
	if len(req.Tools) != 1 || req.Tools[0].Name != "mcp__sous__reply" || req.Messages[1].ToolCalls()[0].Name != req.Tools[0].Name || req.Messages[2].Parts[0].ToolResult.CallID != "old" {
		t.Fatalf("scoped catalog/history: %+v", req)
	}
	if bad := ServeHTTPBody(t.Context(), p, "fixture", "", "/v1/responses", body, limits); bad.Status != 502 || strings.Contains(string(bad.Body), `"call_id":"bad"`) {
		t.Fatalf("native tool escaped adapter: %d %s", bad.Status, bad.Body)
	}
}

func TestResponsesNativeCustomToolRoundTrip(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools []struct {
				Type, Name, Description string
				Format                  struct{ Type, Definition string }
			}
			Input []struct {
				Type, Input, Output string
				CallID              string `json:"call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if len(body.Tools) != 1 || body.Tools[0].Type != "custom" || body.Tools[0].Name != "apply_patch" || body.Tools[0].Description != "Edit the copy" ||
			body.Tools[0].Format.Type != "grammar" || body.Tools[0].Format.Definition != "patch grammar" {
			t.Error("native patch declaration or grammar was lost")
		}
		if len(body.Input) != 3 || body.Input[1].Type != "custom_tool_call" || body.Input[1].Input != "old patch" || body.Input[1].CallID != "old" ||
			body.Input[2].Type != "custom_tool_call_output" || body.Input[2].Output != "applied" || body.Input[2].CallID != "old" {
			t.Error("native patch call or result was flattened in follow-up history")
		}
		fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"custom_tool_call\",\"name\":\"apply_patch\",\"call_id\":\"new\",\"input\":\"new patch\"}}\n\n")
	}))
	defer upstream.Close()
	p, err := New(Config{Kind: "openai-responses", BaseURL: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"stream":true,"input":[{"role":"user","content":"edit"},
	{"type":"custom_tool_call","call_id":"old","name":"apply_patch","input":"old patch"},
	{"type":"custom_tool_call_output","call_id":"old","output":"applied"}],
	"tools":[{"type":"custom","name":"apply_patch","description":"Edit the copy","format":{"type":"grammar","definition":"patch grammar"}}]}`
	out := ServeHTTPBody(context.Background(), p, "fixture", "", "/v1/responses", []byte(body), ServeLimits{})
	if out.Status != 200 || !strings.Contains(string(out.Body), `"type":"custom_tool_call"`) ||
		!strings.Contains(string(out.Body), `"call_id":"new"`) || !strings.Contains(string(out.Body), `"input":"new patch"`) {
		t.Fatalf("upstream patch call was lost: %d %s", out.Status, out.Body)
	}
}

func TestChatCompletionsStreamAndPlain(t *testing.T) {
	p := &scripted{resp: []Message{{Role: RoleAssistant, Parts: []Part{{ToolCall: &ToolCall{ID: "t", Name: "read", Args: json.RawMessage(`{}`)}}}}, Text(RoleAssistant, "ok")}}
	body := `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}],"stream":true}`
	out := ServeHTTPBody(context.Background(), p, "m", "", "/v1/chat/completions", []byte(body), ServeLimits{})
	if !strings.Contains(string(out.Body), `"finish_reason":"tool_calls"`) || !strings.HasSuffix(string(out.Body), "data: [DONE]\n\n") {
		t.Fatalf("%s", out.Body)
	}
	out = ServeHTTPBody(context.Background(), p, "m", "", "/v1/chat/completions", []byte(`{"messages":[{"role":"user","content":"hi"}]}`), ServeLimits{})
	var v struct {
		Choices []struct{ Message struct{ Content string } } `json:"choices"`
	}
	if json.Unmarshal(out.Body, &v) != nil || v.Choices[0].Message.Content != "ok" {
		t.Fatalf("%s", out.Body)
	}
	if ServeHTTPBody(context.Background(), p, "m", "", "/v1/files", nil, ServeLimits{}).Status != 404 {
		t.Fatal("unknown path must be refused")
	}
}
