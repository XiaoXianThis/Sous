package provider

import (
	"context"
	"encoding/json"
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
