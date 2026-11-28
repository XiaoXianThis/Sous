//go:build cgo && darwin && arm64

package localrun

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

type taskToolShape struct{ exec, namespace, nestedAsk, flatAsk bool }

func readTaskToolShape(raw []byte) (taskToolShape, error) {
	type tool struct {
		Type, Name string
		Tools      []struct{ Type, Name string }
	}
	var body struct{ Tools []tool }
	if err := json.Unmarshal(raw, &body); err != nil {
		return taskToolShape{}, err
	}
	var out taskToolShape
	for _, tool := range body.Tools {
		out.exec = out.exec || tool.Type == "function" && tool.Name == "exec_command"
		out.flatAsk = out.flatAsk || tool.Type == "function" && tool.Name == "mcp__sous__ask"
		if tool.Type == "namespace" && tool.Name == "mcp__sous" {
			out.namespace = true
			for _, member := range tool.Tools {
				out.nestedAsk = out.nestedAsk || member.Type == "function" && member.Name == "ask"
			}
		}
	}
	return out, nil
}

// This starts the real task driver in a private, network-disabled workstation.
// The only model is httptest. No request body or environment value is logged.
func TestLiveTaskCodexResponsesToolsOffline(t *testing.T) {
	if os.Getenv("SOUS_TEST_P3_RESPONSES") != "1" {
		t.Skip("requires pinned Apple Silicon workstation fixtures")
	}
	for _, key := range []string{"MSB_PATH", "MSB_LIBKRUNFW_PATH", "SOUS_TEST_HELPER_IMAGE", "SOUS_TEST_DRIVER"} {
		if path := os.Getenv(key); !filepath.IsAbs(path) {
			t.Fatalf("expected absolute fixture path for %s", key)
		}
	}
	spec := agentCopyTestRepo(t)
	spec.Project, spec.Agent = ids.New(), ids.New()
	home, err := os.MkdirTemp("/private/tmp", "sous-p3-responses-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	w := Workstation{Home: home, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"), ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE"), Projects: filepath.Join(spec.Home, "projects"), Driver: os.Getenv("SOUS_TEST_DRIVER")}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	t.Cleanup(func() {
		c, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := w.Stop(c); err != nil {
			t.Error(err)
		}
	})
	x, err := w.OpenAgentWorkspace(ctx, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := x.Drain(c); err != nil {
			t.Error(err)
		}
		x.Release()
	})
	modelSeen := make(chan taskToolShape, 32)
	scripted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&raw) != nil {
			w.WriteHeader(400)
			return
		}
		shape, err := readTaskToolShape(raw)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		modelSeen <- shape
		w.Header().Set("Content-Type", "text/event-stream")
		if shape.flatAsk {
			arguments := fmt.Sprintf(`{"request_id":"fixture-ask","question":"Which file?","wait":false,"deadline":%d,"on_expire":"close"}`, time.Now().Add(time.Minute).UnixMilli())
			fmt.Fprintf(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","name":"mcp__sous__ask","call_id":"fixture-ask","arguments":%q}}`+"\n\n", arguments)
		} else {
			fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"missing fixture tool"}`+"\n\n")
		}
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"usage":{"input_tokens":1}}}`+"\n\n")
	}))
	defer scripted.Close()
	p, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: scripted.URL + "/v1", Client: scripted.Client()})
	if err != nil {
		t.Fatal(err)
	}
	host, guest := net.Pipe()
	peer := guestwork.NewSessionPeer(guestwork.ParentSide, host, host, func() { _ = host.Close() })
	done := make(chan error, 1)
	go func() { done <- x.Drive(ctx, guest, guest) }()
	defer func() { peer.Close(); cancel(); <-done }()
	startup, err := peer.Begin(guestwork.SessionStart, guestwork.StartSession{Helper: guestwork.HelperCodex, Version: guestwork.CodexAdapterVersion, Run: guestwork.AgentRun{Source: guestwork.SourceSous, Model: "fixture-upstream"}})
	if err != nil {
		t.Fatal(err)
	}
	var ready guestwork.ReadySession
	if err := startup.Wait(ctx, &ready); err != nil || ready.Code != "" || ready.SessionID == "" {
		t.Fatalf("task ACP setup: code=%s err=%v", ready.Code, err)
	}
	prompt, err := peer.Begin(guestwork.Prompt, guestwork.PromptInput{Text: "Use the Sous ask tool once to ask which file. Do not change files."})
	if err != nil {
		t.Fatal(err)
	}
	for {
		frame, err := peer.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch frame.Type {
		case guestwork.ModelRequest:
			var in guestwork.ModelInput
			if err := frame.Decode(&in); err != nil || in.PromptID != prompt.ID {
				t.Fatal("invalid task model request")
			}
			served := provider.ServeHTTPBody(ctx, p, "fixture-upstream", "", in.Path, []byte(in.Body), provider.ServeLimits{MixedFunctionNamespace: "mcp__sous"})
			if strings.TrimSuffix(in.Path, "/") == "/v1/responses" {
				ingress, err := readTaskToolShape([]byte(in.Body))
				if err != nil {
					t.Fatal("invalid task Responses shape")
				}
				var egress taskToolShape
				select {
				case egress = <-modelSeen:
				default:
					t.Fatalf("no Responses request reached the fixture: status=%d", served.Status)
				}
				t.Logf("tool presence ingress=%+v egress=%+v", ingress, egress)
				if ingress != (taskToolShape{exec: true, namespace: true, nestedAsk: true}) || egress != (taskToolShape{exec: true, flatAsk: true}) || served.Status != 200 {
					t.Fatalf("unexpected task Responses tools/status=%d", served.Status)
				}
			}
			if err := peer.Reply(frame.ID, guestwork.ModelReply, guestwork.ModelOutput{Status: served.Status, Type: served.ContentType, Body: string(served.Body)}); err != nil {
				t.Fatal(err)
			}
		case guestwork.MCPCall:
			var in guestwork.MCPInput
			if err := frame.Decode(&in); err != nil || in.PromptID != prompt.ID || in.Call.Name != "ask" {
				t.Fatal("invalid task MCP call")
			}
			parsed, err := in.Call.Parse()
			ask, ok := parsed.(guestwork.GuestAskArgs)
			if err != nil || !ok || ask.RequestID != "fixture-ask" || ask.Wait == nil || *ask.Wait {
				t.Fatal("MCP call did not match the scripted ask")
			}
			if err := peer.Reply(frame.ID, guestwork.MCPResult, guestwork.MCPOutput{Result: json.RawMessage(`{"status":"received"}`)}); err != nil {
				t.Fatal(err)
			}
			t.Log("real Guest invoked the discovered ask tool through its private MCP shim")
			return
		case guestwork.ProcessExit:
			t.Fatal("task Guest exited without invoking its MCP tool")
		}
	}
}
