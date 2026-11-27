// Package tool holds the tools the supervisor can call. Built-in tools register
// themselves into a Registry; remote MCP tools will join the same registry.
package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/XiaoXianThis/Sous/apps/core/internal/sysmap"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// Tool is one callable capability.
type Tool interface {
	Spec() provider.ToolSpec
	// Call runs the tool. A returned error is reported to the model as a
	// failed result, not as a turn failure.
	Call(ctx context.Context, args json.RawMessage) (string, error)
}

type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

func NewRegistry(tools ...Tool) *Registry {
	r := &Registry{tools: map[string]Tool{}}
	for _, t := range tools {
		r.Register(t)
	}
	return r
}

func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Spec().Name] = t
}

// Specs returns the tool specs sorted by name, so prompts stay stable.
func (r *Registry) Specs() []provider.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]provider.ToolSpec, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t.Spec())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Call runs a tool call and returns its result for the model.
func (r *Registry) Call(ctx context.Context, c provider.ToolCall) provider.ToolResult {
	r.mu.RLock()
	t, ok := r.tools[c.Name]
	r.mu.RUnlock()
	if !ok {
		return provider.ToolResult{CallID: c.ID, Content: fmt.Sprintf("unknown tool %q", c.Name), IsError: true}
	}
	if c.InvalidArguments() {
		return provider.ToolResult{CallID: c.ID, Content: "invalid_arguments", IsError: true}
	}
	start := time.Now()
	out, err := safeCall(ctx, t, c.Args)
	for _, edge := range toolEdges(c.Name) {
		sysmap.Call(edge, sysmap.RefsFrom(ctx), c.Name, time.Since(start), err)
	}
	if err != nil {
		return provider.ToolResult{CallID: c.ID, Content: err.Error(), IsError: true}
	}
	return provider.ToolResult{CallID: c.ID, Content: out}
}

func safeCall(ctx context.Context, t Tool, args json.RawMessage) (out string, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("tool panicked: %v", p)
		}
	}()
	return t.Call(ctx, args)
}

// Subset returns a registry with only the named tools of r.
func (r *Registry) Subset(names ...string) *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := NewRegistry()
	for _, n := range names {
		if t, ok := r.tools[n]; ok {
			out.tools[n] = t
		}
	}
	return out
}

// Unregister removes the named tools; unknown names are ignored.
func (r *Registry) Unregister(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range names {
		delete(r.tools, n)
	}
}

func toolEdges(name string) []string {
	switch {
	case strings.HasPrefix(name, "task_"), strings.HasPrefix(name, "project_"), strings.HasPrefix(name, "git_"), name == "consult", name == "run_cancel", name == "run_message":
		return []string{"supervisor>task"}
	case strings.HasPrefix(name, "schedule_"):
		return []string{"supervisor>trigger"}
	case name == "web_search", name == "web_fetch":
		return []string{"supervisor>web", "web>search"}
	case name == "mcp_list", name == "mcp_propose", name == "mcp_withdraw":
		return []string{"supervisor>mcp"}
	case strings.HasPrefix(name, "mcp__"):
		rest := strings.TrimPrefix(name, "mcp__")
		slug, _, ok := strings.Cut(rest, "__")
		if ok && slug != "" {
			return []string{"supervisor>mcp", "mcp>mcpserver:" + slug}
		}
	case name == "machine_look":
		return []string{"supervisor>nodehub"}
	}
	return nil
}
