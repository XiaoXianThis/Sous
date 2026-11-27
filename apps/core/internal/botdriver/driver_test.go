package botdriver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

type memoryGuest func(context.Context, func(io.ReadWriter) error) error

func (f memoryGuest) Run(ctx context.Context, play func(io.ReadWriter) error) error {
	return f(ctx, play)
}

func harness(t *testing.T, act func(context.Context, *acp.Conn, Prompt) (any, error)) Guest {
	t.Helper()
	return memoryGuest(func(ctx context.Context, run func(io.ReadWriter) error) error {
		host, guest := net.Pipe()
		defer host.Close()
		defer guest.Close()
		ready := make(chan *acp.Conn, 1)
		ready <- acp.NewRequestConn(guest, guest, func(_ context.Context, method string, p json.RawMessage) (any, error) {
			var prompt Prompt
			if method != MethodPrompt || json.Unmarshal(p, &prompt) != nil {
				return nil, ErrPrompt
			}
			return act(ctx, <-ready, prompt)
		})
		return run(host)
	})
}

func TestExternalDriverAcceptsOnlyMCPRequestsAndIgnoresTail(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	role := Codex(RoleLead)
	in := Turn{Instructions: "system", Inbox: json.RawMessage(`[{"id":"a","authority":"instruction"},{"id":"b","authority":"data","copy":true}]`),
		Environment: json.RawMessage(`{"revision":12,"closed_ask":"q1"}`), Checkpoint: json.RawMessage(`{"history":["seen"],"segment":2}`)}
	var executed int
	guest := harness(t, func(ctx context.Context, conn *acp.Conn, p Prompt) (any, error) {
		if p.Profile != role || string(p.Turn.Inbox) != string(in.Inbox) || string(p.Turn.Checkpoint) != string(in.Checkpoint) || string(p.Turn.Environment) != string(in.Environment) {
			return nil, errors.New("wrong turn projection")
		}
		// The real MCP shim translates requests over the same sideband; a
		// sideband notification or tool not in this role's catalog cannot run.
		if err := conn.Notify(MethodTool, ToolRequest{Name: "stay_silent", Args: json.RawMessage(`{}`)}); err != nil {
			return nil, err
		}
		initiator, shim := net.Pipe()
		defer initiator.Close()
		defer shim.Close()
		go func() {
			_ = ServeMCP(ctx, shim, shim, func(ctx context.Context, method string, args any) (json.RawMessage, error) {
				var out json.RawMessage
				err := conn.Call(ctx, method, args, &out)
				return out, err
			})
		}()
		toolConn := acp.NewRequestConn(initiator, initiator, nilHandler)
		var list struct {
			Tools []struct {
				Name   string          `json:"name"`
				Schema json.RawMessage `json:"inputSchema"`
			}
		}
		if err := toolConn.Call(ctx, "tools/list", nil, &list); err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "stay_silent" || string(list.Tools[0].Schema) != `{"type":"object"}` {
			return nil, errors.New("incorrect role catalog")
		}
		for _, tool := range []string{"handoff", "stay_silent"} {
			var reply struct{ IsError bool }
			if err := toolConn.Call(ctx, "tools/call", ToolRequest{Name: tool, Args: json.RawMessage(`{}`)}, &reply); err != nil || reply.IsError != (tool != "stay_silent") {
				return nil, errors.New("incorrect tool admission")
			}
		}
		return map[string]string{"stop_reason": "end_turn", "text": "this prose is not published"}, nil
	})
	svc := Services{Catalog: []provider.ToolSpec{{Name: "stay_silent", Schema: json.RawMessage(`{"type":"object"}`)}}, Tool: func(_ context.Context, r ToolRequest) (ToolReply, error) {
		executed++
		return ToolReply{Content: "silent"}, nil
	}, Model: func(context.Context, ModelRequest) ModelReply { panic("unexpected model request") }}
	if err := Run(ctx, guest, role, in, svc); !errors.Is(err, ErrNotQualified) {
		t.Fatalf("production accepted a candidate: %v", err)
	}
	if err := Probe(ctx, guest, role, in, svc); err != nil || executed != 1 {
		t.Fatalf("probe err %v, executed %d", err, executed)
	}
}

func TestExternalDriverCancellationDrainsInflightTool(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var drained atomic.Bool
	why := errors.New("quota limit")
	guest := harness(t, func(ctx context.Context, c *acp.Conn, _ Prompt) (any, error) {
		var out ToolReply
		err := c.Call(ctx, MethodTool, ToolRequest{Name: "ask", Args: json.RawMessage(`{}`)}, &out)
		return nil, err
	})
	svc := Services{Catalog: []provider.ToolSpec{{Name: "ask"}}, Model: func(context.Context, ModelRequest) ModelReply { return ModelReply{} },
		Tool: func(ctx context.Context, _ ToolRequest) (ToolReply, error) {
			cancel(why)
			<-ctx.Done()
			drained.Store(true)
			return ToolReply{}, ctx.Err()
		}}
	if err := Probe(ctx, guest, Codex(RoleLead), Turn{}, svc); !errors.Is(err, why) || !drained.Load() {
		t.Fatalf("stop: %v (drained %v)", err, drained.Load())
	}
}

func nilHandler(context.Context, string, json.RawMessage) (any, error) { return nil, ErrPrompt }
