package provider

// Serving the OpenAI Responses and Chat Completions wire formats on top of
// any Provider. The helper agent in a task's Guest (Codex CLI speaks only
// the Responses API) reaches the user's chosen model through the host this
// way: the host owns the key and the upstream protocol, and the Guest only
// ever sees a loopback endpoint. Requests are untrusted: the model is fixed
// by the host, tool definitions are passed through as schemas only, and
// nothing here executes anything.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
)

// Served is a complete HTTP answer for a translated request.
type Served struct {
	Status              int
	ContentType         string
	Body                []byte
	Usage               Usage
	Upstream            *UpstreamError `json:"-"` // host-side metadata, not part of the wire response
	OnlyToolWithoutText string         `json:"-"` // unqualified name for scoped Responses
}

// ServeLimits bound a translated request.
type ServeLimits struct {
	MaxTokens int // per answer; 0 means 16384

	// OnlyFunctionNamespace is used by a bot Guest. Bridge functions from
	// its private MCP namespace to providers without namespace support; do
	// not expose the Guest CLI's other/native tools to the upstream model.
	OnlyFunctionNamespace string

	// MixedFunctionNamespace bridges one private MCP namespace alongside the
	// ordinary Responses tools. It is opt-in for the P3 task Guest relay.
	MixedFunctionNamespace string
}

// ServeHTTPBody answers one request for path ("/v1/responses" or
// "/v1/chat/completions") with body, calling p with the host's model.
// Errors from the upstream become OpenAI-style error answers, so the agent
// sees a failed request rather than a broken connection.
func ServeHTTPBody(ctx context.Context, p Provider, model, effort, path string, body []byte, lim ServeLimits) Served {
	if lim.MaxTokens <= 0 {
		lim.MaxTokens = 16384
	}
	switch strings.TrimSuffix(path, "/") {
	case "/v1/responses", "/responses":
		return serveResponses(ctx, p, model, effort, body, lim)
	case "/v1/chat/completions", "/chat/completions":
		return serveChat(ctx, p, model, effort, body, lim)
	case "/v1/messages", "/messages":
		return serveMessages(ctx, p, model, effort, body, lim)
	case "/v1/messages/count_tokens", "/messages/count_tokens":
		return countTokens(body)
	case "/v1/models", "/models":
		b, _ := json.Marshal(map[string]any{"object": "list", "data": []any{map[string]any{"id": model, "object": "model", "owned_by": "sous"}}})
		return Served{Status: 200, ContentType: "application/json", Body: b}
	}
	return errorServed(404, "not_found", "unsupported path")
}

func errorServed(status int, code, msg string) Served {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": code, "code": code}})
	return Served{Status: status, ContentType: "application/json", Body: b}
}

// ---- Responses API ----

type respRequest struct {
	Instructions string            `json:"instructions"`
	Input        json.RawMessage   `json:"input"`
	Tools        []json.RawMessage `json:"tools"`
	Stream       bool              `json:"stream"`
	MaxOutput    int               `json:"max_output_tokens"`
}

type respItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Namespace string          `json:"namespace"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Output    json.RawMessage `json:"output"`
	Action    json.RawMessage `json:"action"`
}

// toolKind remembers how a tool was declared, so its calls are answered in
// the same shape the agent expects.
type toolKind int

const (
	kindFunction toolKind = iota
	kindCustom
	kindLocalShell
)

func textOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return string(raw)
}

type responsesCustomTool struct {
	Description string
	Format      json.RawMessage
}

func parseRespTools(raw []json.RawMessage) ([]ToolSpec, map[string]toolKind, map[string]responsesCustomTool) {
	specs := []ToolSpec{}
	kinds := map[string]toolKind{}
	custom := map[string]responsesCustomTool{}
	for _, r := range raw {
		var t struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
			Format      json.RawMessage `json:"format"`
		}
		if json.Unmarshal(r, &t) != nil {
			continue
		}
		switch t.Type {
		case "function":
			if t.Name == "" {
				continue
			}
			schema := t.Parameters
			if len(schema) == 0 || string(schema) == "null" {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			specs = append(specs, ToolSpec{Name: t.Name, Description: t.Description, Schema: schema})
			kinds[t.Name] = kindFunction
		case "custom":
			if t.Name == "" {
				continue
			}
			desc := t.Description
			if len(t.Format) > 0 {
				desc += "\nPut the complete raw input in the `input` string. Expected input format: " + string(t.Format)
			}
			specs = append(specs, ToolSpec{Name: t.Name, Description: desc, Schema: json.RawMessage(`{"type":"object","properties":{"input":{"type":"string","description":"The raw tool input"}},"required":["input"]}`)})
			custom[t.Name] = responsesCustomTool{Description: t.Description, Format: t.Format}
			kinds[t.Name] = kindCustom
		case "local_shell":
			specs = append(specs, ToolSpec{Name: "local_shell", Description: "Run a command in the workspace shell. command is argv, e.g. [\"bash\",\"-lc\",\"ls\"].", Schema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"array","items":{"type":"string"}},"workdir":{"type":"string"},"timeout_ms":{"type":"integer"}},"required":["command"]}`)})
			kinds["local_shell"] = kindLocalShell
		}
		// Hosted tools (web_search, file_search, …) are not available
		// through a translated upstream; they are dropped.
	}
	return specs, kinds, custom
}

func namespaceAlias(namespace, name string) string { return namespace + "__" + name }

func namespaceFunctions(raw []json.RawMessage, want string) ([]json.RawMessage, map[string]string) {
	var functions []json.RawMessage
	aliases := make(map[string]string)
	for _, r := range raw {
		var namespace struct {
			Type  string                       `json:"type"`
			Name  string                       `json:"name"`
			Tools []map[string]json.RawMessage `json:"tools"`
		}
		if json.Unmarshal(r, &namespace) != nil || namespace.Type != "namespace" || namespace.Name != want {
			continue
		}
		for _, tool := range namespace.Tools {
			var name, kind string
			if json.Unmarshal(tool["type"], &kind) != nil || kind != "function" || json.Unmarshal(tool["name"], &name) != nil || name == "" {
				continue
			}
			alias := namespaceAlias(want, name)
			if _, exists := aliases[alias]; exists {
				continue
			}
			aliases[alias] = name
			tool["name"], _ = json.Marshal(alias)
			item, _ := json.Marshal(tool)
			functions = append(functions, item)
		}
	}
	return functions, aliases
}

// Preserve ordinary declarations and flatten only functions in the selected
// namespace. Never let a flat tool shadow a flattened function (or vice versa).
func mixedNamespaceFunctions(raw []json.RawMessage, want string) ([]json.RawMessage, map[string]string, error) {
	var ordinary, nested []json.RawMessage
	aliases := make(map[string]string)
	for _, r := range raw {
		var ns struct {
			Type  string            `json:"type"`
			Name  string            `json:"name"`
			Tools []json.RawMessage `json:"tools"`
		}
		if json.Unmarshal(r, &ns) != nil || ns.Type != "namespace" || ns.Name != want {
			ordinary = append(ordinary, r)
			continue
		}
		for _, member := range ns.Tools {
			var tool map[string]json.RawMessage
			var kind, name string
			if json.Unmarshal(member, &tool) != nil || json.Unmarshal(tool["type"], &kind) != nil || kind != "function" ||
				json.Unmarshal(tool["name"], &name) != nil || name == "" {
				continue
			}
			alias := namespaceAlias(want, name)
			if _, exists := aliases[alias]; exists {
				return nil, nil, errors.New("conflicting Responses tool alias")
			}
			aliases[alias] = name
			tool["name"], _ = json.Marshal(alias)
			item, _ := json.Marshal(tool)
			nested = append(nested, item)
		}
	}
	flat := make(map[string]bool)
	for _, r := range ordinary {
		var tool struct{ Type, Name string }
		if json.Unmarshal(r, &tool) != nil || (tool.Type != "function" && tool.Type != "custom") ||
			!strings.HasPrefix(tool.Name, namespaceAlias(want, "")) {
			continue
		}
		if aliases[tool.Name] != "" || flat[tool.Name] {
			return nil, nil, errors.New("conflicting Responses tool alias")
		}
		flat[tool.Name] = true
	}
	return append(ordinary, nested...), aliases, nil
}

func parseRespInput(raw json.RawMessage, namespace string, mixedAliases map[string]string) ([]Message, string, error) {
	var system []string
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []Message{Text(RoleUser, s)}, "", nil
	}
	var items []respItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, "", errors.New("invalid input")
	}
	var out []Message
	push := func(role Role, part Part) {
		if n := len(out); n > 0 && out[n-1].Role == role && (role != RoleUser || part.Text != "" && out[n-1].Parts[0].Text != "") {
			// Merge consecutive tool calls into one assistant turn and
			// consecutive results into one tool turn, as upstreams expect.
			if role == RoleAssistant || role == RoleTool {
				out[n-1].Parts = append(out[n-1].Parts, part)
				return
			}
		}
		out = append(out, Message{Role: role, Parts: []Part{part}})
	}
	for _, it := range items {
		if mixedAliases != nil {
			// Do not reinterpret foreign namespaced history as native calls, or
			// let flat history claim a currently nested declaration.
			switch {
			case it.Namespace != "":
				if it.Type != "function_call" || it.Namespace != namespace || mixedAliases[namespaceAlias(namespace, it.Name)] == "" {
					return nil, "", errors.New("invalid Responses tool namespace in history")
				}
			case (it.Type == "function_call" || it.Type == "custom_tool_call") && mixedAliases[it.Name] != "":
				return nil, "", errors.New("invalid Responses tool alias in history")
			}
		}
		switch it.Type {
		case "message", "":
			text := textOf(it.Content)
			switch it.Role {
			case "system", "developer":
				if text != "" {
					system = append(system, text)
				}
			case "assistant":
				if text != "" {
					push(RoleAssistant, Part{Text: text})
				}
			default:
				if text == "" {
					text = "(empty)"
				}
				out = append(out, Text(RoleUser, text))
			}
		case "function_call":
			args := it.Arguments
			if !json.Valid([]byte(args)) {
				args = "{}"
			}
			name := it.Name
			if namespace != "" && it.Namespace == namespace {
				name = namespaceAlias(it.Namespace, it.Name)
			}
			push(RoleAssistant, Part{ToolCall: &ToolCall{ID: it.CallID, Name: name, Args: json.RawMessage(args)}})
		case "custom_tool_call":
			args, _ := json.Marshal(map[string]string{"input": it.Input})
			push(RoleAssistant, Part{ToolCall: &ToolCall{ID: it.CallID, Name: it.Name, Args: args, responsesCustom: true}})
		case "local_shell_call":
			args := []byte("{}")
			var a struct {
				Command []string `json:"command"`
			}
			if json.Unmarshal(it.Action, &a) == nil {
				args, _ = json.Marshal(map[string]any{"command": a.Command})
			}
			push(RoleAssistant, Part{ToolCall: &ToolCall{ID: it.CallID, Name: "local_shell", Args: args}})
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			push(RoleTool, Part{ToolResult: &ToolResult{CallID: it.CallID, Content: textOf(it.Output), responsesCustom: it.Type == "custom_tool_call_output"}})
		}
		// reasoning items and others carry nothing a translated upstream can use.
	}
	return out, strings.Join(system, "\n\n"), nil
}

type sse struct{ b bytes.Buffer }

func (s *sse) event(name string, v any) {
	data, _ := json.Marshal(v)
	fmt.Fprintf(&s.b, "event: %s\ndata: %s\n\n", name, data)
}

func serveResponses(ctx context.Context, p Provider, model, effort string, body []byte, lim ServeLimits) Served {
	var in respRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return errorServed(400, "invalid_request_error", "invalid JSON")
	}
	namespace := lim.OnlyFunctionNamespace
	var aliases, mixedAliases map[string]string
	switch {
	case namespace != "":
		in.Tools, aliases = namespaceFunctions(in.Tools, namespace)
	case lim.MixedFunctionNamespace != "":
		namespace = lim.MixedFunctionNamespace
		var err error
		in.Tools, aliases, err = mixedNamespaceFunctions(in.Tools, namespace)
		if err != nil {
			return errorServed(400, "invalid_request_error", err.Error())
		}
		mixedAliases = aliases
	}
	msgs, sys, err := parseRespInput(in.Input, namespace, mixedAliases)
	if err != nil {
		return errorServed(400, "invalid_request_error", err.Error())
	}
	if len(msgs) == 0 {
		return errorServed(400, "invalid_request_error", "empty input")
	}
	tools, kinds, custom := parseRespTools(in.Tools)
	system := strings.TrimSpace(strings.Join([]string{in.Instructions, sys}, "\n\n"))
	max := lim.MaxTokens
	if in.MaxOutput > 0 && in.MaxOutput < max {
		max = in.MaxOutput
	}
	res, err := p.Stream(ctx, Request{Model: model, Effort: effort, System: system, Messages: msgs, Tools: tools, MaxTokens: max,
		responsesCustomTools: custom, responsesRejectNamespacedCalls: mixedAliases != nil}, func(Delta) {})
	if err != nil {
		return upstreamError(err)
	}
	id := "resp_" + ids.New()
	var output []map[string]any
	var s sse
	base := map[string]any{"id": id, "object": "response", "model": model, "status": "in_progress", "output": []any{}}
	s.event("response.created", map[string]any{"type": "response.created", "response": base})
	s.event("response.in_progress", map[string]any{"type": "response.in_progress", "response": base})
	text := res.Message.PlainText()
	if text != "" {
		mid := "msg_" + ids.New()
		idx := len(output)
		s.event("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": idx, "item": map[string]any{"type": "message", "id": mid, "role": "assistant", "status": "in_progress", "content": []any{}}})
		s.event("response.content_part.added", map[string]any{"type": "response.content_part.added", "item_id": mid, "output_index": idx, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
		s.event("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "item_id": mid, "output_index": idx, "content_index": 0, "delta": text})
		s.event("response.output_text.done", map[string]any{"type": "response.output_text.done", "item_id": mid, "output_index": idx, "content_index": 0, "text": text})
		part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
		s.event("response.content_part.done", map[string]any{"type": "response.content_part.done", "item_id": mid, "output_index": idx, "content_index": 0, "part": part})
		item := map[string]any{"type": "message", "id": mid, "role": "assistant", "status": "completed", "content": []any{part}}
		s.event("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": idx, "item": item})
		output = append(output, item)
	}
	for _, call := range res.Message.ToolCalls() {
		if lim.OnlyFunctionNamespace != "" && aliases[call.Name] == "" {
			return errorServed(502, "upstream_error", "model requested a tool outside the bot MCP catalog")
		}
		if mixedAliases != nil {
			if kind, declared := kinds[call.Name]; !declared || (call.responsesCustom && kind != kindCustom) {
				return errorServed(502, "upstream_error", "model requested an undeclared Responses tool or tool type")
			}
		}
		idx := len(output)
		callID := call.ID
		if callID == "" {
			callID = "call_" + ids.New()
		}
		args := string(call.Args)
		if args == "" {
			args = "{}"
		}
		var item map[string]any
		switch kinds[call.Name] {
		case kindCustom:
			var a struct {
				Input string `json:"input"`
			}
			_ = json.Unmarshal(call.Args, &a)
			item = map[string]any{"type": "custom_tool_call", "id": "ctc_" + ids.New(), "call_id": callID, "name": call.Name, "input": a.Input, "status": "completed"}
		case kindLocalShell:
			var a struct {
				Command   []string `json:"command"`
				Workdir   string   `json:"workdir,omitempty"`
				TimeoutMS int      `json:"timeout_ms,omitempty"`
			}
			_ = json.Unmarshal(call.Args, &a)
			action := map[string]any{"type": "exec", "command": a.Command, "env": map[string]string{}}
			if a.Workdir != "" {
				action["working_directory"] = a.Workdir
			}
			if a.TimeoutMS > 0 {
				action["timeout_ms"] = a.TimeoutMS
			}
			item = map[string]any{"type": "local_shell_call", "id": "lsh_" + ids.New(), "call_id": callID, "status": "completed", "action": action}
		default:
			fid := "fc_" + ids.New()
			item = map[string]any{"type": "function_call", "id": fid, "call_id": callID, "name": call.Name, "arguments": "", "status": "in_progress"}
			if name, nested := aliases[call.Name]; nested {
				item["namespace"], item["name"] = namespace, name
			}
			s.event("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": idx, "item": item})
			s.event("response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "item_id": fid, "output_index": idx, "delta": args})
			s.event("response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "item_id": fid, "output_index": idx, "arguments": args})
			item["arguments"], item["status"] = args, "completed"
		}
		if kinds[call.Name] != kindFunction {
			s.event("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": idx, "item": item})
		}
		s.event("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": idx, "item": item})
		output = append(output, item)
	}
	usage := map[string]any{"input_tokens": res.Usage.InputTokens, "output_tokens": res.Usage.OutputTokens, "total_tokens": res.Usage.InputTokens + res.Usage.OutputTokens, "input_tokens_details": map[string]any{"cached_tokens": res.Usage.CachedTokens}, "output_tokens_details": map[string]any{"reasoning_tokens": 0}}
	done := map[string]any{"id": id, "object": "response", "model": model, "status": "completed", "output": output, "usage": usage}
	served := Served{Status: 200, Usage: res.Usage}
	if calls := res.Message.ToolCalls(); lim.OnlyFunctionNamespace != "" && text == "" && len(calls) == 1 {
		served.OnlyToolWithoutText = aliases[calls[0].Name]
	}
	if in.Stream {
		s.event("response.completed", map[string]any{"type": "response.completed", "response": done})
		served.ContentType, served.Body = "text/event-stream", s.b.Bytes()
	} else {
		served.ContentType = "application/json"
		served.Body, _ = json.Marshal(done)
	}
	return served
}

func upstreamError(err error) Served {
	status, msg, upstream := upstreamFailure(err)
	s := errorServed(status, "upstream_error", msg)
	s.Upstream = upstream
	return s
}

// ---- Chat Completions ----

type chatMsg struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func serveChat(ctx context.Context, p Provider, model, effort string, body []byte, lim ServeLimits) Served {
	var in struct {
		Messages []chatMsg `json:"messages"`
		Tools    []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
		Stream    bool `json:"stream"`
		MaxTokens int  `json:"max_tokens"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return errorServed(400, "invalid_request_error", "invalid JSON")
	}
	var system []string
	var msgs []Message
	for _, m := range in.Messages {
		text := textOf(m.Content)
		switch m.Role {
		case "system", "developer":
			system = append(system, text)
		case "assistant":
			msg := Message{Role: RoleAssistant}
			if text != "" {
				msg.Parts = append(msg.Parts, Part{Text: text})
			}
			for _, c := range m.ToolCalls {
				args := c.Function.Arguments
				if !json.Valid([]byte(args)) {
					args = "{}"
				}
				msg.Parts = append(msg.Parts, Part{ToolCall: &ToolCall{ID: c.ID, Name: c.Function.Name, Args: json.RawMessage(args)}})
			}
			if len(msg.Parts) > 0 {
				msgs = append(msgs, msg)
			}
		case "tool":
			part := Part{ToolResult: &ToolResult{CallID: m.ToolCallID, Content: text}}
			if n := len(msgs); n > 0 && msgs[n-1].Role == RoleTool {
				msgs[n-1].Parts = append(msgs[n-1].Parts, part)
			} else {
				msgs = append(msgs, Message{Role: RoleTool, Parts: []Part{part}})
			}
		default:
			msgs = append(msgs, Text(RoleUser, text))
		}
	}
	if len(msgs) == 0 {
		return errorServed(400, "invalid_request_error", "empty messages")
	}
	var tools []ToolSpec
	for _, t := range in.Tools {
		if t.Type == "function" && t.Function.Name != "" {
			schema := t.Function.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, ToolSpec{Name: t.Function.Name, Description: t.Function.Description, Schema: schema})
		}
	}
	max := lim.MaxTokens
	if in.MaxTokens > 0 && in.MaxTokens < max {
		max = in.MaxTokens
	}
	res, err := p.Stream(ctx, Request{Model: model, Effort: effort, System: strings.Join(system, "\n\n"), Messages: msgs, Tools: tools, MaxTokens: max}, func(Delta) {})
	if err != nil {
		return upstreamError(err)
	}
	id := "chatcmpl-" + ids.New()
	var calls []map[string]any
	for i, c := range res.Message.ToolCalls() {
		cid := c.ID
		if cid == "" {
			cid = "call_" + ids.New()
		}
		calls = append(calls, map[string]any{"index": i, "id": cid, "type": "function", "function": map[string]any{"name": c.Name, "arguments": string(c.Args)}})
	}
	finish := "stop"
	if len(calls) > 0 {
		finish = "tool_calls"
	}
	msg := map[string]any{"role": "assistant", "content": res.Message.PlainText()}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	usage := map[string]any{"prompt_tokens": res.Usage.InputTokens, "completion_tokens": res.Usage.OutputTokens, "total_tokens": res.Usage.InputTokens + res.Usage.OutputTokens}
	if !in.Stream {
		b, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion", "model": model, "choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage})
		return Served{Status: 200, ContentType: "application/json", Body: b, Usage: res.Usage}
	}
	var b bytes.Buffer
	chunk := func(delta map[string]any, fin any, u any) {
		c := map[string]any{"id": id, "object": "chat.completion.chunk", "model": model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": fin}}}
		if u != nil {
			c["usage"] = u
		}
		data, _ := json.Marshal(c)
		fmt.Fprintf(&b, "data: %s\n\n", data)
	}
	chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
	if t := res.Message.PlainText(); t != "" {
		chunk(map[string]any{"content": t}, nil, nil)
	}
	if len(calls) > 0 {
		chunk(map[string]any{"tool_calls": calls}, nil, nil)
	}
	chunk(map[string]any{}, finish, usage)
	b.WriteString("data: [DONE]\n\n")
	return Served{Status: 200, ContentType: "text/event-stream", Body: b.Bytes(), Usage: res.Usage}
}
