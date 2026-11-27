package botdriver

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// ServeMCP is the dynamic stdio MCP shim inside the unmounted bot Guest.
// It stands apart from the work-helper MCP which has a different contract.
func ServeMCP(ctx context.Context, in io.Reader, out io.Writer, call func(context.Context, string, any) (json.RawMessage, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn := acp.NewRequestConn(in, out, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if ctx.Err() != nil {
			return nil, ErrPrompt
		}
		switch method {
		case "initialize":
			return map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]string{"name": "sous-bot", "version": "1"}, "capabilities": map[string]any{"tools": map[string]any{}}}, nil
		case "ping":
			return map[string]any{}, nil
		case "tools/list":
			result, err := call(ctx, MethodTools, nil)
			var specs []provider.ToolSpec
			if err != nil || json.Unmarshal(result, &specs) != nil {
				return nil, ErrTransport
			}
			type toolSpec struct {
				Name        string          `json:"name"`
				Description string          `json:"description,omitempty"`
				InputSchema json.RawMessage `json:"inputSchema"`
			}
			tools := make([]toolSpec, 0, len(specs))
			for _, spec := range specs {
				if !jsonObject(spec.Schema) {
					return nil, ErrTransport
				}
				tools = append(tools, toolSpec{spec.Name, spec.Description, spec.Schema})
			}
			return map[string]any{"tools": tools}, nil
		case "tools/call":
			var wire struct {
				ToolRequest
				Meta json.RawMessage `json:"_meta"` // protocol metadata, never a Hub authority
			}
			if !decode(raw, &wire) || wire.Name == "" {
				return nil, &acp.Error{Code: -32602, Message: "invalid tool call"}
			}
			req := wire.ToolRequest
			if len(req.Args) == 0 {
				req.Args = json.RawMessage(`{}`)
			}
			result, err := call(ctx, MethodTool, req)
			var reply ToolReply
			if err != nil || !decode(result, &reply) {
				return nil, ErrTransport
			}
			return map[string]any{"isError": reply.IsError, "content": []map[string]string{{"type": "text", "text": reply.Content}}}, nil
		default:
			return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "method not found"}
		}
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-conn.Done():
		if errors.Is(conn.Err(), io.EOF) {
			return nil
		}
		return conn.Err()
	}
}
