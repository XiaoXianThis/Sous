package guestwork

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// HasInstalledVersion checks the root-owned manifest, not ACP self-report.
// B must keep the install tree immutable to the per-agent UID for its lease.
func (a Agent) HasInstalledVersion(want string) bool {
	if want == "" || want != a.Version {
		return false
	}
	packages := map[string]string{
		"codex": "@agentclientprotocol/codex-acp", "claude": "@agentclientprotocol/claude-agent-acp",
		"opencode": "opencode-ai", "qoder": "@qoder-ai/qodercli", "codebuddy": "@tencent-ai/codebuddy-code",
	}
	name := packages[a.ID]
	if name == "" {
		return false
	}
	if _, err := os.Stat(a.Check); err != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(AgentRoot, a.ID, "lib", "node_modules", name, "package.json"))
	var manifest struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	return err == nil && json.Unmarshal(b, &manifest) == nil && manifest.Name == name && manifest.Version == want
}

// SessionCapabilities is a verified product/adapter build and model-source
// combination. A missing row is unsupported, not a claim about what ACP can
// do. Load is optional if the fresh-session recovery path has been verified.
type SessionCapabilities struct {
	MCP            bool
	MCPReceipt     bool // separately verified result evidence, required only for piggyback
	MultiTurn      bool
	Cancel         bool
	Load           bool
	AcceptResponse bool
	FreshRecovery  bool
}

func (c SessionCapabilities) Enabled() bool {
	return c.MCP && c.MultiTurn && c.Cancel && c.AcceptResponse && (c.Load || c.FreshRecovery)
}

type adapterProfile struct{ helper, version, source string }

// Only add a row after the exact build and source have passed base
// qualification in the isolated Guest. Set MCPReceipt only after separately
// verifying its result evidence there. ACP flags and source inspection alone
// cannot qualify either gate.
var verifiedSessionProfiles = map[adapterProfile]SessionCapabilities{
	// Qualified on 2026-11-26 with image sha256:e087699924ffcd897298842d7be672e4c3ce76a93488bdce6d06f80549c13256.
	// The image later gained only Go 1.27.4 (sha256:3a45cd13…3b32); not re-qualified on it.
	{helper: "codex", version: "2.10.0", source: "sous"}: {MCP: true, MCPReceipt: true, MultiTurn: true, Cancel: true, Load: true, AcceptResponse: true, FreshRecovery: false},
}

// SessionProfile gates admission; do not fall back to an adapter's reported
// capabilities or extrapolate across sources/versions.
func SessionProfile(helper, version, source string) (SessionCapabilities, bool) {
	a, known := AgentByID(helper)
	if !known || version == "" || a.Version != version {
		return SessionCapabilities{}, false
	}
	c, ok := verifiedSessionProfiles[adapterProfile{helper, version, source}]
	return c, ok && c.Enabled()
}

func (c SessionCapabilities) DeliveryModes() []string {
	if !c.Enabled() {
		return []string{}
	}
	if c.MCPReceipt {
		return []string{"queue", "piggyback", "interrupt"}
	}
	return []string{"queue", "interrupt"}
}
