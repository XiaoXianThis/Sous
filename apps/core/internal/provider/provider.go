// Package provider talks to language models. Each wire format (OpenAI Chat
// Completions, OpenAI Responses, Anthropic Messages) is an adapter between the
// unified Message format below and that API.
package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool" // carries tool results
)

// Image is a picture the user sent along with a message.
type Image struct {
	Mime string `json:"mime"` // image/png, image/jpeg, image/gif or image/webp
	Data []byte `json:"data"`
}

// Part is one piece of a message: text, an image, a tool call or a tool result.
type Part struct {
	Text       string      `json:"text,omitempty"`
	Image      *Image      `json:"image,omitempty"`
	ToolCall   *ToolCall   `json:"tool_call,omitempty"`
	ToolResult *ToolResult `json:"tool_result,omitempty"`
}

type ToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`

	responsesCustom bool
	argumentIssue   *ArgumentIssue
}

// ArgumentIssue is a value-free description of a pre-execution validation failure.
// Pointer uses only declared schema fields and array positions.
type ArgumentIssue struct {
	Pointer     string `json:"pointer"`
	Rule        string `json:"rule"`
	Expectation string `json:"expectation"`
}

// InvalidArguments reports a provider-side validation failure. Only opt-in
// tool loops receive these calls, and may use them only to return a tool error.
func (c ToolCall) InvalidArguments() bool { return c.argumentIssue != nil }

func (c ToolCall) ArgumentIssue() (ArgumentIssue, bool) {
	if c.argumentIssue == nil {
		return ArgumentIssue{}, false
	}
	return *c.argumentIssue, true
}

type ToolResult struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`

	responsesCustom bool
}

type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

func (m Message) hasImage() bool {
	for _, p := range m.Parts {
		if p.Image != nil {
			return true
		}
	}
	return false
}

func (i *Image) dataURL() string {
	return "data:" + i.Mime + ";base64," + base64.StdEncoding.EncodeToString(i.Data)
}

// Text returns a message with a single text part.
func Text(role Role, s string) Message { return Message{Role: role, Parts: []Part{{Text: s}}} }

// PlainText joins the text parts of m.
func (m Message) PlainText() string {
	var b strings.Builder
	for _, p := range m.Parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// ToolCalls returns the tool calls in m.
func (m Message) ToolCalls() []ToolCall {
	var out []ToolCall
	for _, p := range m.Parts {
		if p.ToolCall != nil {
			out = append(out, *p.ToolCall)
		}
	}
	return out
}

type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"` // JSON Schema of the arguments
}

type Request struct {
	Model     string
	System    string
	Messages  []Message
	Tools     []ToolSpec
	MaxTokens int
	// SessionID is a stable id for one conversation. Gateways such as
	// OpenCode Go use it for routing and prompt caching. Optional.
	SessionID string
	// Effort is the reasoning effort: low / medium / high / xhigh / max.
	// Empty leaves the model's default. Each kind maps it to its own
	// parameter; a model that does not reason may reject it.
	Effort string
	// CacheAt lists indexes of Messages after which providers with explicit
	// prompt caching (Anthropic) place a cache breakpoint; the system
	// prompt and tools are cached too when it is set. Providers that cache
	// prefixes automatically ignore it.
	CacheAt []int

	// Keep native tool declarations for a Responses upstream; translated
	// providers still see only the function schemas in Tools.
	responsesCustomTools   map[string]responsesCustomTool
	responsesNonStrictTool string
	// The mixed Guest relay advertises flat upstream tools only. Do not
	// reinterpret an unsolicited namespaced upstream call as a flat one.
	responsesRejectNamespacedCalls bool
	toolArgumentErrors             bool
	requireCompleteStream          bool
}

// WithToolArgumentErrors opts a trusted in-process tool loop into receiving
// marked calls instead of a provider error. The loop must refuse those calls
// and return matching error results; never enable this on a forwarding path.
func (r Request) WithToolArgumentErrors() Request {
	r.toolArgumentErrors = true
	return r
}

// WithCompleteStream makes a retry-capable caller reject a clean EOF without
// a protocol completion marker rather than accepting partial text or tools.
func (r Request) WithCompleteStream() Request {
	r.requireCompleteStream = true
	return r
}

// WithNonStrictResponsesTool preserves optional fields for the named function.
// Responses may normalize omitted strict to strict mode, making declared
// properties required. This does not disable local validation.
func (r Request) WithNonStrictResponsesTool(name string) Request {
	r.responsesNonStrictTool = name
	return r
}

// Efforts are the reasoning levels a role may set.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// WithEffort makes every request of p use effort unless it sets its own.
func WithEffort(p Provider, effort string) Provider {
	if effort == "" || p == nil {
		return p
	}
	return effortProvider{Provider: p, effort: effort}
}

type effortProvider struct {
	Provider
	effort string
}

func (e effortProvider) Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error) {
	if req.Effort == "" {
		req.Effort = e.effort
	}
	return e.Provider.Stream(ctx, req, onDelta)
}

// Delta is streamed while a response is generated.
type Delta struct {
	Text     string
	Thinking string
}

type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	CachedTokens int `json:"cached_tokens"`
}

// Response is the complete assistant turn.
type Response struct {
	Message Message
	Usage   Usage
	// Model is the model that answered, when the provider knows better
	// than the request (a role whose model was switched meanwhile).
	Model string
}

// Provider streams one model response. onDelta may be nil.
type Provider interface {
	Name() string
	Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error)
}

// Config configures one provider instance.
type Config struct {
	Name    string
	Kind    string
	BaseURL string
	APIKey  string
	Client  *http.Client
}

// Factory creates a provider from its config.
type Factory func(Config) (Provider, error)

var (
	regMu     sync.RWMutex
	factories = map[string]Factory{}
)

// Register makes a provider kind available. It is called from init().
func Register(kind string, f Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	factories[kind] = f
}

// Kinds lists the registered provider kinds.
func Kinds() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(factories))
	for k := range factories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// New creates a provider of cfg.Kind.
func New(cfg Config) (Provider, error) {
	regMu.RLock()
	f, ok := factories[cfg.Kind]
	regMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown provider kind %q (known: %s)", cfg.Kind, strings.Join(Kinds(), ", "))
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 10 * time.Minute}
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return f(cfg)
}

// APIError is a non-2xx answer from a provider.
type APIError struct {
	Status     int
	Body       string
	RetryAfter string
	ResetAt    time.Time
	ReceivedAt time.Time
}

// Error shows the provider's own message when the body is a JSON error
// ({"error": {"message": ...}} or {"error": "..."}), else the raw body.
func (e *APIError) Error() string {
	msg := strings.TrimSpace(e.Body)
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(e.Body), &body) == nil && len(body.Error) > 0 {
		var obj struct {
			Message string `json:"message"`
		}
		var str string
		if json.Unmarshal(body.Error, &obj) == nil && obj.Message != "" {
			msg = obj.Message
		} else if json.Unmarshal(body.Error, &str) == nil && str != "" {
			msg = str
		}
	}
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, msg)
}

// ModelOf is the model that answered resp, else the one asked for.
func ModelOf(resp Response, asked string) string {
	if resp.Model != "" {
		return resp.Model
	}
	return asked
}

// Usable tells callers whether an optional provider can be consulted. A
// runtime-selected provider may change its configuration without restarting.
func Usable(ctx context.Context, p Provider) bool {
	if p == nil {
		return false
	}
	if configured, ok := p.(interface{ Configured(context.Context) bool }); ok {
		return configured.Configured(ctx)
	}
	return true
}
