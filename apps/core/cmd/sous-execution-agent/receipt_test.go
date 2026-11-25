package main

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/sousmcp"
)

func TestMCPReturnedRequiresShimAndACPForTheSameResult(t *testing.T) {
	for _, tc := range []struct {
		name, helper, version string
		shimFirst             bool
	}{
		{"direct-shim-first", "synthetic", "1", true},
		{"direct-acp-first", "synthetic", "1", false},
		{"codex-shim-first", "codex", "2.10.0", true},
		{"codex-acp-first", "codex", "2.10.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, g := startPeers(t)
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			d := &sessionDriver{peer: g, sessionID: "bound", receipts: make(chan guestwork.MCPReceipt, maxToolReceipts), receiptPath: receiptPath(tc.helper, tc.version)}
			old := &activePrompt{id: 17, ctx: ctx}
			d.replace(old)
			type reply struct {
				res sousmcp.GuestToolResult
				err error
			}
			returned := make(chan reply, 1)
			go func() {
				res, err := d.invokeMCP(ctx, guestwork.GuestCall{Name: "inbox", Args: json.RawMessage(`{"request_id":"inbox-one"}`)})
				returned <- reply{res, err}
			}()
			call, err := p.Receive(ctx)
			var req guestwork.MCPInput
			if err != nil || call.Type != guestwork.MCPCall || call.Decode(&req) != nil || req.PromptID != old.id {
				t.Fatalf("MCP call not bound to its turn: %+v %v", call, err)
			}
			if err := p.Reply(call.ID, guestwork.MCPResult, guestwork.MCPOutput{Result: json.RawMessage(`{"items":[]}`)}); err != nil {
				t.Fatal(err)
			}
			result := await(t, ctx, returned)
			if result.err != nil || result.res.Receipt == "" || result.res.Written == nil {
				t.Fatalf("missing result/marker: %+v", result)
			}
			marker := result.res.Receipt
			meta := fmt.Sprintf(`{"_meta":{%q:%q}}`, sousmcp.GuestReceiptMeta, marker)
			update := func(fields string) acp.Update {
				return acp.Update{Kind: "tool_call_update", Status: "completed", ToolCallID: "tool-one",
					Raw: json.RawMessage(`{"sessionUpdate":"tool_call_update","status":"completed","toolCallId":"tool-one"` + fields + `}`)}
			}
			match, wrongPath := update(`,"rawOutput":`+meta), update(`,"rawOutput":{"result":`+meta+`}`)
			if tc.helper == "codex" {
				match, wrongPath = wrongPath, match
			}
			noReceipt := func() {
				t.Helper()
				select {
				case proof := <-d.receipts:
					t.Fatalf("unexpected delivery: %+v", proof)
				default:
				}
			}
			noReceipt()
			if tc.shimFirst {
				result.res.Written()
				noReceipt()
			}
			d.update("another-session", match)
			d.replace(&activePrompt{id: old.id + 1, ctx: ctx})
			d.update("bound", match) // marker belongs to the other turn
			d.replace(old)
			d.update("bound", acp.Update{Kind: "agent_message_chunk", Text: marker, Raw: match.Raw})
			d.update("bound", update(""))
			d.update("bound", update(`,"rawInput":`+meta))
			d.update("bound", update(`,"RawOutput":`+meta))
			d.update("bound", update(`,"rawOutput":{},"rawOutput":`+meta))
			d.update("bound", wrongPath)
			noReceipt()
			d.update("bound", match)
			if !tc.shimFirst {
				noReceipt()
				result.res.Written()
			}
			d.update("bound", match)
			result.res.Written()
			if got := len(d.receipts); got != 1 {
				t.Fatalf("expected exactly one matching receipt, got %d", got)
			}
			f := &fakePrompt{exited: make(chan struct{})}
			ended := make(chan error, 1)
			go func() { _, err := d.run(ctx, f); ended <- err }()
			frame, err := p.Receive(ctx)
			var got guestwork.MCPReceipt
			want := guestwork.MCPReceipt{PromptID: old.id, CallID: call.ID, RequestID: "inbox-one", Evidence: "acp_tool_result"}
			if err != nil || frame.Type != guestwork.MCPReturned || frame.ID != 0 || frame.Decode(&got) != nil || got != want {
				t.Fatalf("wrong wire receipt: %+v %+v %v", frame, got, err)
			}
			wait(t, ctx, begin(t, p, guestwork.Control, guestwork.ControlInput{Action: "stop"}), new(guestwork.ControlOutput))
			if err := await(t, ctx, ended); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestACPReceiptPathIsExactAndVersionBound(t *testing.T) {
	const meta = `{"_meta":{"cc.wxian.sous/receipt":"marker"}}`
	const nested = `{"result":` + meta + `}`
	for _, tc := range []struct {
		name, helper, version, rawOutput, want string
	}{
		{"exact-codex", "codex", "2.10.0", nested, "marker"},
		{"codex-no-fallback", "codex", "2.10.0", meta, ""},
		{"different-version", "codex", "2.10.1", nested, ""},
		{"version-suffix", "codex", "2.10.0-beta", nested, ""},
		{"different-helper", "claude", "2.10.0", nested, ""},
		{"default-path", "claude", "0.110.1", meta, "marker"},
		{"duplicate-result", "codex", "2.10.0", `{"result":{},"result":` + meta + `}`, ""},
		{"duplicate-meta", "codex", "2.10.0", `{"result":{"_meta":{},"_meta":{"cc.wxian.sous/receipt":"marker"}}}`, ""},
		{"mis-cased-result", "codex", "2.10.0", `{"Result":` + meta + `}`, ""},
		{"non-object-result", "codex", "2.10.0", `{"result":[` + meta + `]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := acp.Update{Kind: "tool_call_update", Status: "completed", ToolCallID: "tool-one",
				Raw: json.RawMessage(`{"sessionUpdate":"tool_call_update","status":"completed","toolCallId":"tool-one","rawOutput":` + tc.rawOutput + `}`)}
			if got := acpToolReceipt(u, receiptPath(tc.helper, tc.version)); got != tc.want {
				t.Fatalf("receipt = %q, want %q", got, tc.want)
			}
		})
	}
}
