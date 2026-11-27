// Package guestwork defines the narrow, bounded protocol for one isolated run.
package guestwork

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

const MaxFrame = 8 << 20
const MaxTurns = 12
const Workspace = "/workspace"

// A request contains no model destination, credentials or host capabilities.
// The host always supplies the model, initial goal and allowed tool schema.
type Request struct {
	Kind     string             `json:"kind"`
	Messages []provider.Message `json:"messages,omitempty"`
	Summary  string             `json:"summary,omitempty"`
	// Kind "http": a model API request from the helper inside the Guest,
	// relayed to the host's model (Path is /v1/responses or
	// /v1/chat/completions; Body is the request JSON).
	Path string `json:"path,omitempty"`
	Body string `json:"body,omitempty"`
}

// HTTPReply answers a relayed "http" request.
type HTTPReply struct {
	Status int    `json:"status"`
	Type   string `json:"type"`
	Body   string `json:"body"`
}

// Helpers the Guest can run: an agent from Agents (driven over ACP), or
// "lite", the built-in bounded loop.
const (
	HelperCodex = "codex"
	HelperLite  = "lite"
)

// MaxHTTPRequests bounds relayed model requests in one task.
const MaxHTTPRequests = 600

// HTTPPath reports whether a relayed request path is allowed.
func HTTPPath(p string) bool {
	switch p {
	case "/v1/responses", "/v1/chat/completions", "/v1/models", "/v1/messages", "/v1/messages/count_tokens":
		return true
	}
	return false
}

type Start struct {
	Goal   string `json:"goal"`
	Verify string `json:"verify"`
	Helper string `json:"helper,omitempty"`
	// Agent runs (Helper is an agent id):
	Source  string `json:"source,omitempty"`  // SourceSous or SourceAccount
	Model   string `json:"model,omitempty"`   // the relayed model's name, for agent config
	Project string `json:"project,omitempty"` // project key: copy and Linux user
	Key     string `json:"key,omitempty"`     // the agent's own API key (account source)
}

type Reply struct {
	Goal    string            `json:"goal,omitempty"`
	Helper  string            `json:"helper,omitempty"`
	Agent   *AgentRun         `json:"agent,omitempty"`
	Message *provider.Message `json:"message,omitempty"`
	HTTP    *HTTPReply        `json:"http,omitempty"`
}

// AgentRun tells the Guest driver how to run an agent. Env holds only the
// agent's key variable; the relay never needs a credential.
type AgentRun struct {
	Source string            `json:"source"`
	Model  string            `json:"model,omitempty"`
	Cwd    string            `json:"cwd"`
	Home   string            `json:"home"`
	Env    map[string]string `json:"env,omitempty"`
}

type Result struct {
	TranscriptTail string `json:"transcript_tail,omitempty"` // trusted host detail, separate from legacy worker summaries
	Summary        string `json:"summary"`
	Directory      string `json:"directory"`
	BaselineExit   int    `json:"baseline_exit"`
	VerifyExit     int    `json:"verify_exit"`
	Changes        int    `json:"changes"`
}

type Frame struct {
	Kind    string   `json:"kind"`
	Phase   string   `json:"phase,omitempty"`
	Request *Request `json:"request,omitempty"`
	Result  *Result  `json:"result,omitempty"`
}

func Tools() []provider.ToolSpec {
	return []provider.ToolSpec{{Name: "run", Description: "Run a bounded shell command inside the disposable Linux guest, at /workspace. Use it to inspect and modify project files and run tests.", Schema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}`)}}
}

func Scanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 4096), MaxFrame)
	return s
}

func Decode(line []byte, v any) error {
	if len(line) == 0 || len(line) >= MaxFrame || !utf8.Valid(line) {
		return errors.New("invalid guest frame size or encoding")
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	var extra json.RawMessage
	if !errors.Is(d.Decode(&extra), io.EOF) {
		return errors.New("trailing guest frame data")
	}
	return nil
}

func Encode(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b)+1 >= MaxFrame {
		return errors.New("guest frame limit exceeded")
	}
	n, err := w.Write(append(b, '\n'))
	if err == nil && n != len(b)+1 {
		return io.ErrShortWrite
	}
	return err
}

func Command(s string) bool {
	return len(s) > 0 && len(s) <= 4096 && strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0)
}

// No system messages, images, forged calls for host tools or unbounded text
// may cross the model broker. The first user message is inserted by the host.
func ValidateHistory(messages []provider.Message, turn int) bool {
	if turn < 1 || turn > MaxTurns || len(messages) != 2*(turn-1) {
		return false
	}
	total := 0
	for i, m := range messages {
		want := provider.RoleAssistant
		if i%2 == 1 {
			want = provider.RoleTool
		}
		if m.Role != want || len(m.Parts) == 0 || len(m.Parts) > 8 {
			return false
		}
		calls := map[string]bool{}
		if i%2 == 1 {
			for _, p := range messages[i-1].Parts {
				if p.ToolCall != nil {
					calls[p.ToolCall.ID] = true
				}
			}
		}
		for _, p := range m.Parts {
			if p.Image != nil {
				return false
			}
			total += len(p.Text)
			if want == provider.RoleAssistant && p.ToolCall != nil && p.ToolResult == nil && p.Text == "" {
				c := p.ToolCall
				if c.Name != "run" || c.ID == "" || len(c.ID) > 200 || calls[c.ID] || len(c.Args) > 8192 {
					return false
				}
				calls[c.ID] = true
				total += len(c.Args)
			} else if want == provider.RoleTool && p.ToolResult != nil && p.ToolCall == nil && p.Text == "" {
				r := p.ToolResult
				if !calls[r.CallID] || len(r.Content) > 8192 {
					return false
				}
				delete(calls, r.CallID)
				total += len(r.Content)
			} else if want != provider.RoleAssistant || p.ToolCall != nil || p.ToolResult != nil || len(p.Text) > 8192 {
				return false
			}
		}
		if (want == provider.RoleAssistant && len(calls) == 0) || (want == provider.RoleTool && len(calls) != 0) || total > 112<<10 {
			return false
		}
	}
	return true
}
