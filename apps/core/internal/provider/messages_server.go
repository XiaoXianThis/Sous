package provider

// Anthropic Messages ingress for the helper relay: Claude Code (and other
// Anthropic clients) inside the Guest talk this API to a loopback endpoint,
// and the host answers with the user's configured model of any kind.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
)

type msgBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Source    *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

type msgRequest struct {
	System   json.RawMessage `json:"system"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
		Type        string          `json:"type"`
	} `json:"tools"`
	MaxTokens int  `json:"max_tokens"`
	Stream    bool `json:"stream"`
}

// blocksOf reads a content value that is either a string or a block list.
func blocksOf(raw json.RawMessage) []msgBlock {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil
		}
		return []msgBlock{{Type: "text", Text: s}}
	}
	var out []msgBlock
	_ = json.Unmarshal(raw, &out)
	return out
}

func blockText(raw json.RawMessage) string {
	var parts []string
	for _, b := range blocksOf(raw) {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func parseMessages(in msgRequest) ([]Message, string, error) {
	var msgs []Message
	var system []string
	for _, m := range in.Messages {
		blocks := blocksOf(m.Content)
		switch m.Role {
		case "system":
			if t := blockText(m.Content); t != "" {
				system = append(system, t)
			}
		case "assistant":
			msg := Message{Role: RoleAssistant}
			for _, b := range blocks {
				switch b.Type {
				case "text":
					if b.Text != "" {
						msg.Parts = append(msg.Parts, Part{Text: b.Text})
					}
				case "tool_use":
					args := b.Input
					if len(args) == 0 || !json.Valid(args) {
						args = json.RawMessage(`{}`)
					}
					msg.Parts = append(msg.Parts, Part{ToolCall: &ToolCall{ID: b.ID, Name: b.Name, Args: args}})
				}
			}
			if len(msg.Parts) > 0 {
				msgs = append(msgs, msg)
			}
		case "user":
			results := Message{Role: RoleTool}
			user := Message{Role: RoleUser}
			for _, b := range blocks {
				switch b.Type {
				case "tool_result":
					results.Parts = append(results.Parts, Part{ToolResult: &ToolResult{CallID: b.ToolUseID, Content: blockText(b.Content), IsError: b.IsError}})
				case "text":
					if b.Text != "" {
						user.Parts = append(user.Parts, Part{Text: b.Text})
					}
				case "image":
					if b.Source != nil && b.Source.Type == "base64" {
						data, err := base64.StdEncoding.DecodeString(b.Source.Data)
						if err == nil {
							user.Parts = append(user.Parts, Part{Image: &Image{Mime: b.Source.MediaType, Data: data}})
						}
					}
				}
			}
			if len(results.Parts) > 0 {
				msgs = append(msgs, results)
			}
			if len(user.Parts) > 0 {
				// The text part comes first: some providers read only it.
				var text, rest []Part
				for _, p := range user.Parts {
					if p.Image == nil {
						text = append(text, p)
					} else {
						rest = append(rest, p)
					}
				}
				if len(text) == 0 {
					text = []Part{{Text: "(image)"}}
				}
				user.Parts = append(text, rest...)
				msgs = append(msgs, user)
			}
		default:
			return nil, "", fmt.Errorf("unsupported role %q", m.Role)
		}
	}
	return msgs, strings.Join(system, "\n\n"), nil
}

func anthropicError(status int, kind, msg string) Served {
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": msg}})
	return Served{Status: status, ContentType: "application/json", Body: b}
}

func serveMessages(ctx context.Context, p Provider, model, effort string, body []byte, lim ServeLimits) Served {
	var in msgRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return anthropicError(400, "invalid_request_error", "invalid JSON")
	}
	msgs, extra, err := parseMessages(in)
	if err != nil {
		return anthropicError(400, "invalid_request_error", err.Error())
	}
	if len(msgs) == 0 {
		return anthropicError(400, "invalid_request_error", "empty messages")
	}
	var tools []ToolSpec
	for _, t := range in.Tools {
		// Server tools (web_search_20250305 …) have a type and no schema.
		if t.Name == "" || len(t.InputSchema) == 0 {
			continue
		}
		tools = append(tools, ToolSpec{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	max := lim.MaxTokens
	if in.MaxTokens > 0 && in.MaxTokens < max {
		max = in.MaxTokens
	}
	res, err := p.Stream(ctx, Request{Model: model, Effort: effort, System: strings.TrimSpace(strings.Join([]string{blockText(in.System), extra}, "\n\n")), Messages: msgs, Tools: tools, MaxTokens: max}, func(Delta) {})
	if err != nil {
		s := upstreamError(err)
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(s.Body, &e)
		kind := "api_error"
		if s.Status == 429 {
			kind = "rate_limit_error"
		}
		return anthropicError(s.Status, kind, e.Error.Message)
	}
	id := "msg_" + ids.New()
	var content []map[string]any
	if t := res.Message.PlainText(); t != "" {
		content = append(content, map[string]any{"type": "text", "text": t})
	}
	for _, c := range res.Message.ToolCalls() {
		cid := c.ID
		if cid == "" {
			cid = "toolu_" + ids.New()
		}
		args := c.Args
		if len(args) == 0 || !json.Valid(args) {
			args = json.RawMessage(`{}`)
		}
		content = append(content, map[string]any{"type": "tool_use", "id": cid, "name": c.Name, "input": args})
	}
	stop := "end_turn"
	if len(res.Message.ToolCalls()) > 0 {
		stop = "tool_use"
	}
	if content == nil {
		content = []map[string]any{}
	}
	usage := map[string]any{"input_tokens": res.Usage.InputTokens, "output_tokens": res.Usage.OutputTokens, "cache_read_input_tokens": res.Usage.CachedTokens, "cache_creation_input_tokens": 0}
	if !in.Stream {
		b, _ := json.Marshal(map[string]any{"id": id, "type": "message", "role": "assistant", "model": model, "content": content, "stop_reason": stop, "stop_sequence": nil, "usage": usage})
		return Served{Status: 200, ContentType: "application/json", Body: b, Usage: res.Usage}
	}
	var b bytes.Buffer
	ev := func(name string, v any) {
		data, _ := json.Marshal(v)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", name, data)
	}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": id, "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": res.Usage.InputTokens, "output_tokens": 0, "cache_read_input_tokens": res.Usage.CachedTokens, "cache_creation_input_tokens": 0}}})
	for i, c := range content {
		switch c["type"] {
		case "text":
			ev("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "text", "text": ""}})
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "text_delta", "text": c["text"]}})
		case "tool_use":
			ev("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "tool_use", "id": c["id"], "name": c["name"], "input": map[string]any{}}})
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(c["input"].(json.RawMessage))}})
		}
		ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
	}
	ev("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": res.Usage.OutputTokens}})
	ev("message_stop", map[string]any{"type": "message_stop"})
	return Served{Status: 200, ContentType: "text/event-stream", Body: b.Bytes(), Usage: res.Usage}
}

// countTokens estimates input tokens; Claude Code calls it for context
// bookkeeping and only needs an order of magnitude.
func countTokens(body []byte) Served {
	var in msgRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return anthropicError(400, "invalid_request_error", "invalid JSON")
	}
	n := len(in.System)
	for _, m := range in.Messages {
		n += len(m.Content)
	}
	for _, t := range in.Tools {
		n += len(t.Description) + len(t.InputSchema)
	}
	b, _ := json.Marshal(map[string]int{"input_tokens": n/4 + 1})
	return Served{Status: 200, ContentType: "application/json", Body: b}
}
