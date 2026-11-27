// Package botdriver adapts a single claimed Hub bot turn to an isolated Guest.
// It does not claim or finish an inbox item, confer authority, or publish text.
package botdriver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

const (
	DriverCodex  = "codex"
	DriverClaude = "claude-code"
	RoleHead     = "supervisor"
	RoleLead     = "lead"

	MethodPrompt = "bot/prompt"
	MethodModel  = "bot/model"
	MethodTools  = "bot/tools"
	MethodTool   = "bot/call_tool"
)

// Profile is an exact capability key. The CLI version is independent of the
// ACP adapter's version. No qualification is inherited across roles/sources.
type Profile struct {
	Driver         string `json:"driver"`
	AdapterVersion string `json:"adapter_version,omitempty"`
	CLIVersion     string `json:"cli_version"`
	ModelSource    string `json:"model_source"`
	Role           string `json:"role"`
}

func Codex(role string) Profile {
	return Profile{DriverCodex, guestwork.CodexAdapterVersion, guestwork.CodexCLIVersion, guestwork.SourceSous, role}
}

// populated only with reviewed evidence from real, exact-combination runs.
var qualifiedProfiles = []Profile{}

func Qualified() []Profile { return slices.Clone(qualifiedProfiles) }

func (p Profile) IsQualified() bool { return slices.Contains(qualifiedProfiles, p) }

// Probe runs one externally supplied qualification case, without modifying the
// production allowlist. Only the isolated qualification harness uses Probe.
func Probe(ctx context.Context, guest Guest, profile Profile, turn Turn, svc Services) error {
	return drive(ctx, guest, profile, turn, svc)
}

// Turn is a Guest-only wire projection of a Hub claim, never the claim itself.
// History is a Hub checkpoint, not content restored from the CLI transcript.
// JSON input is carried as JSON data rather than concatenated into instructions.
type Turn struct {
	Instructions string          `json:"instructions"`
	Inbox        json.RawMessage `json:"inbox"`
	Environment  json.RawMessage `json:"environment"`
	Checkpoint   json.RawMessage `json:"checkpoint"`
}

type Prompt struct {
	Profile Profile `json:"profile"`
	Turn    Turn    `json:"turn"`
}

type Result struct {
	StopReason string `json:"stop_reason"` // CLI text is deliberately absent
}

type ModelRequest struct {
	Path string `json:"path"`
	Body []byte `json:"body"`
}

type ModelReply struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        []byte `json:"body"`
}

type ToolRequest struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"arguments"`
}

type ToolReply struct {
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

// Services are scoped to the active Hub claim at construction. Tool is the
// Hub's executor: the driver cannot grant itself a role, tool or generation.
type Services struct {
	Catalog []provider.ToolSpec
	Tool    func(context.Context, ToolRequest) (ToolReply, error)
	Model   func(context.Context, ModelRequest) ModelReply
}

// Guest must start a new no-mount, no-network VM with only the pinned runtime
// and a private stdio channel. No host process fallback. Callback return is not
// completion: Guest must drain and destroy the VM before returning success.
// Creating a new VM each turn also makes the Hub checkpoint the sole recovery
// source and guarantees rotation at every context segment boundary.
type Guest interface {
	Run(context.Context, func(io.ReadWriter) error) error
}

var (
	ErrNotQualified = errors.New("bot driver is not qualified for this combination")
	ErrTransport    = errors.New("external bot isolated transport failed")
	ErrPrompt       = errors.New("external bot prompt did not complete")
)

// Run is the production gate. Qualification must never be enabled by a setting
// sent from the Web or Guest; a passing run does not write this allowlist.
func Run(ctx context.Context, guest Guest, profile Profile, turn Turn, svc Services) error {
	if !profile.IsQualified() {
		return ErrNotQualified
	}
	return drive(ctx, guest, profile, turn, svc)
}

func drive(ctx context.Context, guest Guest, profile Profile, turn Turn, svc Services) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if guest == nil || svc.Tool == nil || svc.Model == nil {
		return ErrTransport
	}
	catalog := make(map[string]struct{}, len(svc.Catalog))
	for _, tool := range svc.Catalog {
		catalog[tool.Name] = struct{}{}
	}
	var result Result
	err := guest.Run(ctx, func(wire io.ReadWriter) error {
		active, cancel := context.WithCancel(ctx)
		var mu sync.Mutex
		var inflight sync.WaitGroup
		defer func() {
			mu.Lock()
			cancel()
			mu.Unlock()
			inflight.Wait()
		}()
		c := acp.NewRequestConn(wire, wire, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
			mu.Lock()
			if active.Err() != nil {
				mu.Unlock()
				return nil, ErrPrompt
			}
			inflight.Add(1)
			mu.Unlock()
			defer inflight.Done()
			switch method {
			case MethodTools:
				return svc.Catalog, nil
			case MethodTool:
				var in ToolRequest
				if !decode(raw, &in) || !jsonObject(in.Args) {
					return ToolReply{Content: "invalid tool arguments", IsError: true}, nil
				}
				if _, ok := catalog[in.Name]; !ok {
					return ToolReply{Content: "tool unavailable", IsError: true}, nil
				}
				out, err := svc.Tool(active, in)
				if err != nil {
					cancel()
					return nil, ErrPrompt
				}
				return out, nil
			case MethodModel:
				var in ModelRequest
				if !decode(raw, &in) || len(in.Body) > 8<<20 || !modelPath(profile.Driver, in.Path) {
					return nil, ErrPrompt
				}
				return svc.Model(active, in), nil
			default:
				return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "bot method unavailable"}
			}
		})
		if err := c.Call(active, MethodPrompt, Prompt{Profile: profile, Turn: turn}, &result); err != nil || active.Err() != nil {
			return ErrPrompt
		}
		return nil
	})
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		return errors.Join(ErrTransport, err)
	}
	if result.StopReason != "end_turn" {
		return ErrPrompt
	}
	return nil
}

func modelPath(driver, path string) bool {
	// Claude is not enabled: an architecture-compatible, user-provided
	// installation needs a separate, approved integration and qualification.
	return driver == DriverCodex && (path == "/v1/responses" || path == "/v1/models")
}

func decode(raw json.RawMessage, dst any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
}

func jsonObject(raw json.RawMessage) bool {
	var val map[string]json.RawMessage
	return json.Unmarshal(raw, &val) == nil && val != nil
}
