package provider

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMessagesRoundTripsToolUse(t *testing.T) {
	p := &scripted{resp: []Message{{Role: RoleAssistant, Parts: []Part{{Text: "Reading."}, {ToolCall: &ToolCall{ID: "toolu_1", Name: "Read", Args: json.RawMessage(`{"file_path":"/w/a.go"}`)}}}}}}
	body := `{"model":"claude-sonnet","max_tokens":32000,"stream":true,
	 "system":[{"type":"text","text":"You are Claude Code."},{"type":"text","text":"Be brief."}],
	 "messages":[
	  {"role":"user","content":[{"type":"text","text":"fix it"}]},
	  {"role":"assistant","content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"Listing."},{"type":"tool_use","id":"toolu_0","name":"Bash","input":{"command":"ls"}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_0","content":[{"type":"text","text":"a.go"}]},{"type":"text","text":"go on"}]}],
	 "tools":[{"name":"Bash","description":"run","input_schema":{"type":"object"}},{"type":"web_search_20250305","name":"web_search"}]}`
	out := ServeHTTPBody(context.Background(), p, "host-model", "", "/v1/messages", []byte(body), ServeLimits{})
	if out.Status != 200 || out.ContentType != "text/event-stream" {
		t.Fatalf("status %d %s: %s", out.Status, out.ContentType, out.Body)
	}
	req := p.got[0]
	if req.Model != "host-model" || req.System != "You are Claude Code.\nBe brief." || len(req.Tools) != 1 || req.MaxTokens != 16384 {
		t.Fatalf("request %+v", req)
	}
	if len(req.Messages) != 4 || req.Messages[1].ToolCalls()[0].ID != "toolu_0" || req.Messages[2].Parts[0].ToolResult.Content != "a.go" || req.Messages[3].PlainText() != "go on" {
		t.Fatalf("translated %+v", req.Messages)
	}
	s := string(out.Body)
	for _, want := range []string{"event: message_start", `"text":"Reading."`, `"id":"toolu_1"`, `"type":"tool_use"`, `"partial_json":"{\"file_path\":\"/w/a.go\"}"`, `"stop_reason":"tool_use"`, "event: message_stop"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, s)
		}
	}
}

func TestMessagesPlainAndCountTokens(t *testing.T) {
	p := &scripted{resp: []Message{Text(RoleAssistant, "hello")}}
	out := ServeHTTPBody(context.Background(), p, "m", "", "/v1/messages", []byte(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":100}`), ServeLimits{})
	var v struct {
		Type       string `json:"type"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type, Text string
		} `json:"content"`
	}
	if err := json.Unmarshal(out.Body, &v); err != nil || v.Type != "message" || v.StopReason != "end_turn" || v.Content[0].Text != "hello" || p.got[0].MaxTokens != 100 {
		t.Fatalf("%v %s", err, out.Body)
	}
	out = ServeHTTPBody(context.Background(), p, "m", "", "/v1/messages/count_tokens", []byte(`{"messages":[{"role":"user","content":"hello world"}]}`), ServeLimits{})
	if out.Status != 200 || !strings.Contains(string(out.Body), `"input_tokens":`) {
		t.Fatalf("%d %s", out.Status, out.Body)
	}
	out = ServeHTTPBody(context.Background(), p, "m", "", "/v1/messages", []byte(`{`), ServeLimits{})
	if out.Status != 400 || !strings.Contains(string(out.Body), `"type":"error"`) {
		t.Fatalf("%d %s", out.Status, out.Body)
	}
}
