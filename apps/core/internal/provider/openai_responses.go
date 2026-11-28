package provider

import (
	"context"
	"encoding/json"
	"io"

	"github.com/google/jsonschema-go/jsonschema"
)

// openaiResponses speaks the OpenAI Responses API. base_url includes the
// version path, e.g. https://api.openai.com/v1.
type openaiResponses struct{ cfg Config }

func init() {
	Register("openai-responses", func(c Config) (Provider, error) { return &openaiResponses{cfg: c}, nil })
}

func (p *openaiResponses) Name() string { return p.cfg.Name }

func orInput(req Request) []map[string]any {
	var items []map[string]any
	for _, m := range req.Messages {
		switch m.Role {
		case RoleTool:
			for _, part := range m.Parts {
				if r := part.ToolResult; r != nil {
					kind := "function_call_output"
					if r.responsesCustom {
						kind = "custom_tool_call_output"
					}
					items = append(items, map[string]any{"type": kind, "call_id": r.CallID, "output": r.Content})
				}
			}
		case RoleAssistant:
			if t := m.PlainText(); t != "" {
				items = append(items, map[string]any{"role": "assistant",
					"content": []map[string]any{{"type": "output_text", "text": t}}})
			}
			for _, c := range m.ToolCalls() {
				if c.responsesCustom {
					var a struct{ Input string }
					_ = json.Unmarshal(c.Args, &a)
					items = append(items, map[string]any{"type": "custom_tool_call", "call_id": c.ID, "name": c.Name, "input": a.Input})
					continue
				}
				items = append(items, map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Name,
					"arguments": string(argsOrEmpty(c.Args))})
			}
		default:
			content := []map[string]any{{"type": "input_text", "text": m.PlainText()}}
			if m.hasImage() {
				content = nil
				for _, p := range m.Parts {
					switch {
					case p.Image != nil:
						content = append(content, map[string]any{"type": "input_image", "image_url": p.Image.dataURL()})
					case p.Text != "":
						content = append(content, map[string]any{"type": "input_text", "text": p.Text})
					}
				}
			}
			items = append(items, map[string]any{"role": "user", "content": content})
		}
	}
	return items
}

func (p *openaiResponses) Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error) {
	body := map[string]any{
		"model":  req.Model,
		"input":  orInput(req),
		"stream": true,
		"store":  false,
	}
	if req.System != "" {
		body["instructions"] = req.System
	}
	if req.MaxTokens > 0 {
		body["max_output_tokens"] = req.MaxTokens
	}
	if req.Effort != "" {
		body["reasoning"] = map[string]any{"effort": openaiEffort(req.Effort)}
	}
	var originalSchemas map[string]*jsonschema.Resolved
	if len(req.Tools) > 0 {
		var tools []map[string]any
		for _, t := range req.Tools {
			if custom, ok := req.responsesCustomTools[t.Name]; ok {
				tool := map[string]any{"type": "custom", "name": t.Name, "description": custom.Description}
				if len(custom.Format) != 0 {
					tool["format"] = custom.Format
				}
				tools = append(tools, tool)
				continue
			}
			schema, original, err := responsesFunctionSchema(t.Schema)
			if err != nil {
				return Response{}, err
			}
			if original != nil {
				if originalSchemas == nil {
					originalSchemas = make(map[string]*jsonschema.Resolved)
				}
				originalSchemas[t.Name] = original
			}
			tool := map[string]any{"type": "function", "name": t.Name,
				"description": t.Description, "parameters": schema}
			if t.Name != "" && t.Name == req.responsesNonStrictTool {
				tool["strict"] = false
			}
			tools = append(tools, tool)
		}
		body["tools"] = tools
	}
	resp, err := postStream(ctx, p.cfg.Client, p.cfg.BaseURL+"/responses",
		map[string]string{"Authorization": "Bearer " + p.cfg.APIKey}, body)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()

	var text string
	var calls []ToolCall
	var out Response
	finished := false
	_, err = readSSE(resp.Body, func(ev sseEvent) error {
		var e struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
			Item  struct {
				Type      string          `json:"type"`
				CallID    string          `json:"call_id"`
				Name      string          `json:"name"`
				Namespace json.RawMessage `json:"namespace"`
				Arguments string          `json:"arguments"`
				Input     string          `json:"input"`
			} `json:"item"`
			Response struct {
				Usage struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					InputTokensDetails struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
				Error *modelStreamError `json:"error"`
			} `json:"response"`
			Message string `json:"message"`
			Code    string `json:"code"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &e); err != nil {
			return err
		}
		switch e.Type {
		case "response.output_text.delta":
			text += e.Delta
			if onDelta != nil {
				onDelta(Delta{Text: e.Delta})
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if onDelta != nil {
				onDelta(Delta{Thinking: e.Delta})
			}
		case "response.output_item.done":
			ns := string(e.Item.Namespace)
			if req.responsesRejectNamespacedCalls && ns != "" && ns != `""` && ns != "null" &&
				(e.Item.Type == "function_call" || e.Item.Type == "custom_tool_call") {
				return &modelStreamError{Message: "unexpected namespace on upstream tool call"}
			}
			switch e.Item.Type {
			case "function_call":
				calls = append(calls, ToolCall{ID: e.Item.CallID, Name: e.Item.Name, Args: argsOrEmpty(json.RawMessage(e.Item.Arguments))})
			case "custom_tool_call":
				args, _ := json.Marshal(map[string]string{"input": e.Item.Input})
				calls = append(calls, ToolCall{ID: e.Item.CallID, Name: e.Item.Name, Args: args, responsesCustom: true})
			}
		case "response.completed", "response.incomplete":
			finished = true
			u := e.Response.Usage
			out.Usage = Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CachedTokens: u.InputTokensDetails.CachedTokens}
		case "response.failed":
			if e.Response.Error != nil {
				return e.Response.Error
			}
			return &modelStreamError{Message: "response failed"}
		case "error":
			return &modelStreamError{Message: e.Message, Code: e.Code}
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	if req.requireCompleteStream && !finished {
		return out, io.ErrUnexpectedEOF
	}
	out.Message = Message{Role: RoleAssistant}
	if text != "" {
		out.Message.Parts = append(out.Message.Parts, Part{Text: text})
	}
	for i := range calls {
		c := &calls[i]
		if original := originalSchemas[c.Name]; original != nil {
			if c.responsesCustom {
				return Response{}, errResponsesToolArguments
			}
			if issue := validateResponsesToolArguments(original, c.Args); issue != nil {
				// Relays and consumers without a tool-error loop must not
				// forward a call whose schema was weakened on the wire.
				if !req.toolArgumentErrors {
					return Response{}, errResponsesToolArguments
				}
				c.argumentIssue = issue
			}
		}
		out.Message.Parts = append(out.Message.Parts, Part{ToolCall: c})
	}
	return out, nil
}
