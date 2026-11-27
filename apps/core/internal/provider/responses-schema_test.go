package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestResponsesUniqueItemsUsesOriginalSchema(t *testing.T) {
	const original = `{"type":"object","required":["uniqueItems"],"additionalProperties":false,"properties":{"uniqueItems":{"type":"array","uniqueItems":true,"description":"References.","items":{"type":"integer"}}}}`
	const customFormat = `{"type":"text","uniqueItems":true}`
	for _, tc := range []struct {
		name, args string
		wantError  bool
	}{
		{"distinct", `{"uniqueItems":[1,2]}`, false},
		{"duplicate", `{"uniqueItems":[1,1.0]}`, true},
		{"duplicate key masking a duplicate", `{"uniqueItems":[1,1],"uniqueItems":[1,2]}`, true},
		{"other original constraint", `{"uniqueItems":["wrong type"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := fmt.Sprintf("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"delegate\",\"arguments\":%q}}\n\n", tc.args)
			if tc.wantError {
				// Even an earlier valid call in this batch must not be dispatched.
				sse = `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"c0","name":"delegate","arguments":"{\"uniqueItems\":[1,2]}"}}` + "\n\n" + sse
			}
			f := newFake(t, 200, sse)
			p, err := New(Config{Kind: "openai-responses", BaseURL: f.URL})
			if err != nil {
				t.Fatal(err)
			}
			req := Request{Model: "fixture", Tools: []ToolSpec{{Name: "delegate", Schema: json.RawMessage(original)}, {Name: "native"}},
				responsesCustomTools: map[string]responsesCustomTool{"native": {Format: json.RawMessage(customFormat)}}}
			res, err := p.Stream(context.Background(), req, nil)
			calls := res.Message.ToolCalls()
			if tc.wantError {
				if !errors.Is(err, errResponsesToolArguments) || len(calls) != 0 {
					t.Fatalf("dispatchable invalid call: %v (%v)", calls, err)
				}
			} else if err != nil || len(calls) != 1 || string(calls[0].Args) != tc.args {
				t.Fatalf("valid tool call changed: %v (%v)", calls, err)
			}
			tools := f.body["tools"].([]any)
			parameters := tools[0].(map[string]any)["parameters"].(map[string]any)
			array := parameters["properties"].(map[string]any)["uniqueItems"].(map[string]any)
			if _, ok := array["uniqueItems"]; ok || array["description"] != "References. Array items must be unique; do not include duplicates." ||
				array["items"].(map[string]any)["type"] != "integer" || parameters["additionalProperties"] != false {
				t.Fatalf("wrong wire parameters: %v", parameters)
			}
			format := tools[1].(map[string]any)["format"].(map[string]any)
			if format["uniqueItems"] != true || string(req.Tools[0].Schema) != original {
				t.Fatalf("original tool or native custom format changed: %v / %s", format, req.Tools[0].Schema)
			}
		})
	}
}

func TestResponsesArgumentIssueUsesDeclaredPatternPointer(t *testing.T) {
	const original = `{"type":"object","properties":{"entries":{"type":"array","uniqueItems":true,"items":{"type":"object","properties":{"name":{"type":"string","pattern":"^[a-z]+$"}}}}}}`
	_, schema, err := responsesFunctionSchema(json.RawMessage(original))
	if err != nil || schema == nil {
		t.Fatalf("could not resolve test schema: %v", err)
	}
	issue := validateResponsesToolArguments(schema, json.RawMessage(`{"entries":[{"name":"valid"},{"name":"Private-Marker"}]}`))
	if issue == nil || issue.Pointer != "/entries/1/name" || issue.Rule != "pattern" || issue.Expectation == "" ||
		strings.Contains(issue.Expectation, "Private-Marker") {
		t.Fatalf("expected safe nested pattern issue: %+v", issue)
	}
}

func TestChatCompletionsKeepsUniqueItemsOnWire(t *testing.T) {
	const original = `{"type":"object","properties":{"refs":{"type":"array","uniqueItems":true,"items":{"type":"string"}}}}`
	f := newFake(t, 200, "data: [DONE]\n\n")
	p, err := New(Config{Kind: "openai-chat", BaseURL: f.URL})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, p, Request{Model: "fixture", Tools: []ToolSpec{{Name: "tool", Schema: json.RawMessage(original)}}})
	tool := f.body["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
	array := tool["parameters"].(map[string]any)["properties"].(map[string]any)["refs"].(map[string]any)
	if array["uniqueItems"] != true {
		t.Fatalf("Chat Completions wire schema changed: %v", tool)
	}
}

func TestResponsesSchemaWalkOnlyVisitsSchemaPositions(t *testing.T) {
	const shape = `{"$defs":{"target":{"uniqueItems":true}},"properties":{"uniqueItems":{"uniqueItems":false}},"items":[{"uniqueItems":true}],"allOf":[{"uniqueItems":true}],"contains":{"uniqueItems":true},"x-gateway":{"uniqueItems":true},"examples":[{"uniqueItems":true}]}`
	wire, changed, err := responsesSchemaNode(json.RawMessage(shape))
	if err != nil || !changed {
		t.Fatalf("wire transform: %s (%v)", wire, err)
	}
	if got := strings.Count(string(wire), `"uniqueItems":true`); got != 2 || strings.Contains(string(wire), `"uniqueItems":false`) ||
		strings.Count(string(wire), "Array items must be unique") != 4 || !strings.Contains(string(wire), `"properties":{"uniqueItems":{}}`) {
		t.Fatalf("wrong schema positions transformed: %s", wire)
	}
}
