package guestwork

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

func TestModelFramesAreBoundedAndHaveNoPrivilegedRoles(t *testing.T) {
	if !ValidateHistory(nil, 1) {
		t.Fatal("first turn rejected")
	}
	history := []provider.Message{{Role: provider.RoleAssistant, Parts: []provider.Part{{ToolCall: &provider.ToolCall{ID: "a", Name: "run", Args: json.RawMessage(`{"command":"pwd"}`)}}}}, {Role: provider.RoleTool, Parts: []provider.Part{{ToolResult: &provider.ToolResult{CallID: "a", Content: "/workspace"}}}}}
	if !ValidateHistory(history, 2) {
		t.Fatal("valid tool trace rejected")
	}
	for _, role := range []provider.Role{"system", "developer", provider.RoleUser} {
		history[0].Role = role
		if ValidateHistory(history, 2) {
			t.Fatalf("forged role accepted: %s", role)
		}
	}
	history[0].Role = provider.RoleAssistant
	history[0].Parts[0].ToolCall.Name = "host_exec"
	if ValidateHistory(history, 2) {
		t.Fatal("host tool accepted")
	}
	history[0].Parts[0].ToolCall.Name = "run"
	history[1].Parts[0].ToolResult.Content = strings.Repeat("x", 8193)
	if ValidateHistory(history, 2) || ValidateHistory(nil, MaxTurns+1) {
		t.Fatal("budget bypass accepted")
	}
	var r Request
	for _, raw := range []string{`{"kind":"model","url":"http://127.0.0.1"}`, `{"kind":"model"} {}`, strings.Repeat("x", MaxFrame)} {
		if Decode([]byte(raw), &r) == nil {
			t.Fatal("extra or oversized field accepted")
		}
	}
}
