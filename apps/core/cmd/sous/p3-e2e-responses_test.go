//go:build darwin && arm64 && cgo

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

func TestP3E2EGuestResponsesMixedNamespace(t *testing.T) {
	const execTool = `{"type":"function","name":"exec_command","description":"Run in the workspace","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}`
	const askTool = `{"type":"namespace","name":"mcp__sous","tools":[{"type":"function","name":"ask","description":"Ask the lead","parameters":{"type":"object","properties":{"question":{"type":"string"}}}},{"type":"custom","name":"not_a_function"}]}`
	const foreignTool = `{"type":"namespace","name":"mcp__foreign","tools":[{"type":"function","name":"ask"}]}`
	const flatAsk = `{"type":"function","name":"mcp__sous__ask"}`
	const execCall = `{"type":"function_call","name":"exec_command","call_id":"exec-1","arguments":"{\"cmd\":\"pwd\"}"}`
	const askCall = `{"type":"function_call","name":"ask","namespace":"mcp__sous","call_id":"ask-1","arguments":"{\"question\":\"Which file?\"}"}`
	const execOut = `{"type":"function_call_output","call_id":"exec-1","output":"/workspace"}`
	const askOut = `{"type":"function_call_output","call_id":"ask-1","output":"README.md"}`
	const userInput = `{"role":"user","content":"Fixture request"}`
	type callItem struct {
		Type      string
		Name      string
		Namespace string
		CallID    string `json:"call_id"`
		Arguments string
		Output    string
	}
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string
			Stream bool
			Input  []callItem
			Tools  []struct {
				Type, Name, Description string
				Parameters              json.RawMessage
			}
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid upstream Responses request")
			w.WriteHeader(400)
			return
		}
		n := requests.Add(1)
		want := []string{"exec_command", "mcp__sous__ask"}
		var got []string
		for _, tool := range body.Tools {
			got = append(got, tool.Name)
			if tool.Type != "function" || !bytes.Contains(tool.Parameters, []byte(`"properties"`)) {
				t.Errorf("wrong upstream tool shape: %+v", tool)
			}
		}
		if n == 5 {
			want = []string{"exec_command"}
		}
		if body.Model != "scripted-helper" || !body.Stream || !reflect.DeepEqual(got, want) {
			t.Errorf("upstream request %d: model=%s stream=%t tools=%v, want %v", n, body.Model, body.Stream, got, want)
		}
		if n == 2 {
			want := []callItem{
				{Type: "function_call", Name: "exec_command", CallID: "exec-1", Arguments: `{"cmd":"pwd"}`},
				{Type: "function_call", Name: "mcp__sous__ask", CallID: "ask-1", Arguments: `{"question":"Which file?"}`},
				{Type: "function_call_output", CallID: "exec-1", Output: "/workspace"},
				{Type: "function_call_output", CallID: "ask-1", Output: "README.md"},
			}
			if len(body.Input) != 5 || !reflect.DeepEqual(body.Input[1:], want) {
				t.Errorf("upstream replay = %+v, want user input then %+v", body.Input, want)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		item := func(raw string) {
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\n", raw)
		}
		const flatCall = `{"type":"function_call","name":"mcp__sous__ask","call_id":"ask-1","arguments":"{\"question\":\"Which file?\"}"}`
		switch n {
		case 1:
			item(execCall)
			item(flatCall)
		case 3:
			item(flatCall)
		case 4:
			item(`{"type":"function_call","name":"mcp__sous__ask","namespace":"mcp__foreign","call_id":"spoof","arguments":"{}"}`)
		case 5:
			item(`{"type":"function_call","name":"mcp__foreign__ask","call_id":"undeclared","arguments":"{}"}`)
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1}}}\n\n")
	}))
	t.Cleanup(upstream.Close)
	model, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: upstream.URL + "/v1", Client: upstream.Client()})
	if err != nil {
		t.Fatal(err)
	}
	f := newP3MergeProjectE2EWithModel(t, &p3MergeScript{independent: true}, botAgentGitFixture(t), model)
	input := "[" + userInput + "]"
	mixed := execTool + "," + askTool + "," + foreignTool
	var frames bytes.Buffer
	frame := func(id int, tools, input string) {
		body := fmt.Sprintf(`{"input":%s,"tools":[%s]}`, input, tools)
		if err := json.NewEncoder(&frames).Encode(map[string]any{"version": guestwork.SessionVersion, "type": guestwork.ModelRequest, "id": id,
			"payload": guestwork.ModelInput{PromptID: 2, Path: "/v1/responses", Body: body}}); err != nil {
			t.Fatal(err)
		}
	}
	frame(1, mixed, input)
	frame(2, mixed, "["+userInput+","+execCall+","+askCall+","+execOut+","+askOut+"]")
	frame(3, mixed+","+flatAsk, input) // nested vs flat collision
	frame(4, mixed+","+askTool, input) // duplicate nested alias
	frame(5, mixed, "["+userInput+`,{"type":"function_call","name":"exec_command","namespace":"mcp__foreign","call_id":"foreign","arguments":"{}"}]`)
	frame(6, mixed, "["+userInput+`,{"type":"function_call","name":"mcp__sous__ask","call_id":"flat-history","arguments":"{}"}]`)
	frame(7, execTool+","+foreignTool+","+flatAsk, input) // preexisting flat declaration survives
	frame(8, mixed, input)                                // upstream namespace spoof
	frame(9, execTool+","+foreignTool, input)             // upstream undeclared foreign alias
	home := f.Cfg.DataDir
	if err := os.WriteFile(filepath.Join(home, "model-request-frames"), frames.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	f.launch("x")
	replies := filepath.Join(home, "model-reply-frames")
	var lines [][]byte
	f.wait("nine correlated model relay replies", func() bool {
		raw, _ := os.ReadFile(replies)
		lines = bytes.Split(bytes.TrimSpace(raw), []byte{'\n'})
		return bytes.HasSuffix(raw, []byte{'\n'}) && len(lines) == 9
	})
	for i, status := range []int{200, 200, 400, 400, 400, 400, 200, 502, 502} {
		var reply struct {
			Type    guestwork.FrameType
			ID      int
			Payload guestwork.ModelOutput
		}
		if err := json.Unmarshal(lines[i], &reply); err != nil || reply.Type != guestwork.ModelReply || reply.ID != i+1 || reply.Payload.Status != status {
			t.Fatalf("relay reply %d: %+v, want status %d (decode: %v)", i+1, reply, status, err)
		}
		if i != 0 && i != 6 {
			continue
		}
		var body struct{ Output []callItem }
		if err := json.Unmarshal([]byte(reply.Payload.Body), &body); err != nil {
			t.Fatal(err)
		}
		want := []callItem{{Type: "function_call", Name: "mcp__sous__ask", CallID: "ask-1", Arguments: `{"question":"Which file?"}`}}
		if i == 0 {
			want[0].Namespace, want[0].Name = "mcp__sous", "ask"
			want = append([]callItem{{Type: "function_call", Name: "exec_command", CallID: "exec-1", Arguments: `{"cmd":"pwd"}`}}, want...)
		}
		if !reflect.DeepEqual(body.Output, want) {
			t.Fatalf("relay reply %d calls = %+v, want %+v", i+1, body.Output, want)
		}
	}
	if got := requests.Load(); got != 5 {
		t.Fatalf("upstream received %d requests, want 5 (four invalid requests must never be sent)", got)
	}
}
