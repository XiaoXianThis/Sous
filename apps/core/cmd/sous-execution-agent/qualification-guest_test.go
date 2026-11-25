package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/sousmcp"
)

const (
	fixtureHelper  = "synthetic"
	fixtureVersion = "1"
	fixtureSession = "synthetic-session"
	fixtureRelay   = "p3-smoke-model"
	firstPrompt    = "P3-SMOKE FIRST"
	recallPrompt   = "P3-SMOKE RECALL"
	cancelPrompt   = "P3-SMOKE CANCEL"
	freshPrompt    = "P3-SMOKE FRESH"
	cancelAskID    = "smoke-cancel"
)

// Only the cross-compiled test binary has these alternate entry points. The
// production driver neither accepts provisional profiles nor runs this ACP.
func runQualificationGuestIfRequested() {
	if runtime.GOOS != "linux" || runtime.GOARCH != "arm64" || len(os.Args) != 2 {
		return
	}
	ctx := context.Background()
	var err error
	switch os.Args[1] {
	case "--session":
		peer := guestwork.NewSessionPeer(guestwork.GuestSide, os.Stdin, os.Stdout, func() {
			_ = os.Stdin.Close()
			_ = os.Stdout.Close()
		})
		err = serveSessionWithAdapter(ctx, peer, qualificationAdapter)
	case "--guest-mcp":
		err = runGuestMCP(ctx)
	case qualificationACPFlag:
		err = runQualificationACP()
	default:
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "qualification guest failed")
		os.Exit(1)
	}
	os.Exit(0)
}

func qualificationAdapter(start guestwork.StartSession) (sessionAdapter, string) {
	if start.Run.Source != guestwork.SourceSous {
		return sessionAdapter{}, "unsupported_profile"
	}
	// Allow measuring load rather than presuming it works. These capabilities
	// are not proposed automatically and never enter the production registry.
	caps := guestwork.SessionCapabilities{Load: true}
	if start.Helper == fixtureHelper && start.Version == fixtureVersion {
		return sessionAdapter{guestwork.Agent{ID: fixtureHelper, Version: fixtureVersion, Wire: "messages", ACP: []string{guestDriverPath, qualificationACPFlag}}, caps}, ""
	}
	a, ok := guestwork.AgentByID(start.Helper)
	if !ok || a.Version == "" || a.Wire == "" || !a.HasInstalledVersion(start.Version) {
		return sessionAdapter{}, "adapter_unavailable"
	}
	return sessionAdapter{a, caps}, ""
}

type fixtureRPC struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type fixtureMCP struct {
	Command string                         `json:"command"`
	Args    []string                       `json:"args"`
	Env     []struct{ Name, Value string } `json:"env"`
}

func runQualificationACP() error {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var mu sync.Mutex
	write := func(m map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		m["jsonrpc"] = "2.0"
		_ = guestwork.Encode(os.Stdout, m)
	}
	var mcp fixtureMCP
	var cancel context.CancelFunc
	var workers sync.WaitGroup
	defer func() { stop(); workers.Wait() }()
	s := guestwork.SessionScanner(os.Stdin)
	for s.Scan() {
		var rpc fixtureRPC
		if err := json.Unmarshal(s.Bytes(), &rpc); err != nil {
			return err
		}
		respond := func(result any) { write(map[string]any{"id": rpc.ID, "result": result}) }
		switch rpc.Method {
		case "initialize":
			respond(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]bool{"loadSession": true}})
		case "session/new", "session/load":
			var p struct {
				SessionID string       `json:"sessionId"`
				Servers   []fixtureMCP `json:"mcpServers"`
			}
			if json.Unmarshal(rpc.Params, &p) != nil || len(p.Servers) != 1 {
				return errors.New("missing fixture MCP server")
			}
			mcp = p.Servers[0]
			if rpc.Method == "session/load" {
				if p.SessionID != fixtureSession {
					return errors.New("fixture session did not match load")
				}
				// The host must not see this replay in the next live turn.
				write(fixtureUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "DO-NOT-REPLAY"}}))
				respond(map[string]any{})
			} else {
				respond(map[string]string{"sessionId": fixtureSession})
			}
		case "session/prompt":
			var p struct {
				Prompt []struct{ Text string } `json:"prompt"`
			}
			if json.Unmarshal(rpc.Params, &p) != nil || len(p.Prompt) != 1 {
				return errors.New("invalid fixture prompt")
			}
			pctx, cancelPrompt := context.WithCancel(ctx)
			cancel = cancelPrompt
			workers.Go(func() {
				defer cancelPrompt()
				text, err := fixtureAnswer(pctx, mcp, p.Prompt[0].Text, write)
				switch {
				case pctx.Err() != nil:
					respond(map[string]string{"stopReason": "cancelled"})
				case err != nil:
					write(map[string]any{"id": rpc.ID, "error": map[string]any{"code": -32603, "message": "fixture tool exchange failed"}})
				default:
					write(fixtureUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}}))
					respond(map[string]string{"stopReason": "end_turn"})
				}
			})
		case "session/cancel":
			if cancel != nil {
				cancel()
			}
		}
	}
	return s.Err()
}

func fixtureUpdate(update map[string]any) map[string]any {
	return map[string]any{"method": "session/update", "params": map[string]any{"sessionId": fixtureSession, "update": update}}
}

func fixtureAnswer(ctx context.Context, mcp fixtureMCP, text string, emit func(map[string]any)) (string, error) {
	path := filepath.Join(os.Getenv("HOME"), "p3-smoke-memory")
	if !strings.HasPrefix(text, firstPrompt) && !strings.HasPrefix(text, cancelPrompt) {
		b, err := os.ReadFile(path)
		return string(b), err
	}
	if strings.HasPrefix(text, firstPrompt) {
		url, token := os.Getenv("ANTHROPIC_BASE_URL"), os.Getenv("ANTHROPIC_AUTH_TOKEN")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/messages", strings.NewReader(`{"model":"`+fixtureRelay+`"}`))
		if err != nil || !strings.HasPrefix(url, "http://127.0.0.1:") || token == "" {
			return "", errors.New("fixture relay not local")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return "", err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || string(body) != `{"ok":true}` {
			return "", errors.New("fixture model reply not relayed")
		}
	}
	cmd := exec.CommandContext(ctx, mcp.Command, mcp.Args...)
	cmd.Env = os.Environ()
	for _, e := range mcp.Env {
		cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	defer func() { _ = input.Close(); _ = cmd.Wait() }()
	s := bufio.NewScanner(output)
	s.Buffer(make([]byte, 4096), 2*guestwork.MaxGuestToolResult+4096)
	var id int
	request := func(method string, params any, out *json.RawMessage) error {
		id++
		if err := guestwork.Encode(input, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			return err
		}
		var r struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		if !s.Scan() || json.Unmarshal(s.Bytes(), &r) != nil || r.ID != id || len(r.Result) == 0 {
			return errors.New("missing fixture MCP response")
		}
		*out = r.Result
		return nil
	}
	var methods json.RawMessage
	if err := request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "p3-fixture", "version": "1"}}, &methods); err != nil {
		return "", err
	}
	if err := request("tools/list", map[string]any{}, &methods); err != nil {
		return "", err
	}
	call := func(name string, args map[string]any) (string, error) {
		var raw json.RawMessage
		if err := request("tools/call", map[string]any{"name": name, "arguments": args}, &raw); err != nil {
			return "", err
		}
		var r struct {
			IsError    bool `json:"isError"`
			Structured struct {
				Message string `json:"message_id"`
				Ask     string `json:"ask_id"`
				Items   []struct {
					Message string `json:"message_id"`
				} `json:"items"`
			} `json:"structuredContent"`
			Meta map[string]string `json:"_meta"`
		}
		if json.Unmarshal(raw, &r) != nil || r.IsError || r.Meta[sousmcp.GuestReceiptMeta] == "" {
			return "", errors.New("fixture tool reply lacks data or marker")
		}
		emit(fixtureUpdate(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": fmt.Sprint(id), "status": "completed", "rawOutput": raw}))
		switch name {
		case "report":
			return r.Structured.Message, nil
		case "ask":
			return r.Structured.Ask, nil
		case "inbox":
			if len(r.Structured.Items) == 1 {
				return r.Structured.Items[0].Message, nil
			}
		}
		return "", errors.New("fixture tool content missing")
	}
	ask := func(id string) (string, error) {
		return call("ask", map[string]any{"request_id": id, "question": "qualification?", "wait": true, "deadline": time.Now().Add(time.Minute).UnixMilli(), "on_expire": "close"})
	}
	if strings.HasPrefix(text, cancelPrompt) {
		_, err := ask(cancelAskID)
		return "", err
	}
	line := strings.SplitN(text, "\n", 3)
	if len(line) < 2 {
		return "", errors.New("fixture recall token missing")
	}
	if err := os.WriteFile(path, []byte(line[1]), 0o600); err != nil {
		return "", err
	}
	r, err := call("report", map[string]any{"request_id": "smoke-report", "summary": "p3 smoke"})
	if err != nil {
		return "", err
	}
	a, err := ask("smoke-ask")
	if err != nil {
		return "", err
	}
	i, err := call("inbox", map[string]any{"request_id": "smoke-inbox"})
	if err != nil {
		return "", err
	}
	return strings.Join([]string{r, a, i}, " "), nil
}
