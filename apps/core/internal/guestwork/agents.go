package guestwork

import "strings"

// Agent is one optional coding agent the workstation can install and drive
// over ACP. The table is shared by the host (install, settings, routing)
// and the Guest driver (how to start it and point it at the relay).
type Agent struct {
	ID   string
	Name string
	// Install and Uninstall run as root in the workstation. They must be
	// idempotent and leave the agent under AgentRoot/<id>.
	Install   string
	Uninstall string
	// Check is a file whose presence means the agent is installed.
	Check string
	// ACP starts the agent's ACP server (absolute path first).
	ACP []string
	// Wire is the model API the agent speaks when it uses Sous's model
	// through the relay: "responses", "chat" or "messages". Empty means the
	// agent only runs with its own account.
	Wire string
	// KeyEnv is the environment variable that carries the user's API key or
	// token for the agent's own account; empty if it has none.
	KeyEnv string
	// KeyPrefixEnv sends keys with a known prefix to another variable
	// (Claude subscription tokens go to CLAUDE_CODE_OAUTH_TOKEN).
	KeyPrefixEnv map[string]string
	// Login runs in a terminal to sign in to the agent's own account.
	Login []string
	// Modes are ACP session modes to switch to, best first: the VM is the
	// boundary, so the agent runs without asking.
	Modes []string
	// Env is added for every run.
	Env []string
}

const (
	// AgentRoot holds installed agents in the workstation (root-owned).
	AgentRoot = "/opt/sous/agents"
	// AccountRoot holds the shared sign-in state of each agent.
	AccountRoot = "/var/lib/sous/accounts"
	// ProjectRoot is where project copies are mounted in the workstation.
	ProjectRoot = "/sous/projects"
	// AgentGroup may use the shared sign-in state.
	AgentGroup = "sousagent"
	// LoginUser runs sign-in sessions.
	LoginUser = "souslogin"
)

// Model sources.
const (
	SourceSous    = "sous"
	SourceAccount = "account"
)

func npmInstall(id string, pkgs ...string) string {
	dir := AgentRoot + "/" + id
	return "set -eu; rm -rf " + dir + ".new; mkdir -p " + dir + ".new; " +
		"npm install -g --no-fund --no-audit --loglevel=error --prefix " + dir + ".new " + strings.Join(pkgs, " ") + "; " +
		"rm -rf " + dir + "; mv " + dir + ".new " + dir + "; chmod -R a+rX,go-w " + dir
}

func remove(id string) string {
	return "rm -rf " + AgentRoot + "/" + id + " " + AgentRoot + "/" + id + ".new " + AccountRoot + "/" + id
}

// Agents is the first set of supported agents (decision 0037).
var Agents = []Agent{
	{
		ID: "codex", Name: "Codex",
		Install: npmInstall("codex", "@agentclientprotocol/codex-acp@2.10.0"), Uninstall: remove("codex"),
		Check: AgentRoot + "/codex/bin/codex-acp", ACP: []string{AgentRoot + "/codex/bin/codex-acp"},
		Wire: "responses", KeyEnv: "OPENAI_API_KEY",
		Login: []string{AgentRoot + "/codex/lib/node_modules/@agentclientprotocol/codex-acp/node_modules/.bin/codex", "login", "--device-auth"},
		Modes: []string{"full-access", "auto"},
	},
	{
		ID: "claude", Name: "Claude Code",
		Install: npmInstall("claude", "@anthropic-ai/claude-code@2.1.331", "@agentclientprotocol/claude-agent-acp@0.110.1"), Uninstall: remove("claude"),
		Check: AgentRoot + "/claude/bin/claude-agent-acp", ACP: []string{AgentRoot + "/claude/bin/claude-agent-acp"},
		Wire: "messages", KeyEnv: "ANTHROPIC_API_KEY", KeyPrefixEnv: map[string]string{"sk-ant-oat": "CLAUDE_CODE_OAUTH_TOKEN"},
		Login: []string{AgentRoot + "/claude/bin/claude", "setup-token"},
		Modes: []string{"bypassPermissions", "acceptEdits"},
		Env:   []string{"DISABLE_AUTOUPDATER=1", "DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "IS_SANDBOX=1"},
	},
	{
		ID: "opencode", Name: "opencode",
		Install: npmInstall("opencode", "opencode-ai@1.19.6"), Uninstall: remove("opencode"),
		Check: AgentRoot + "/opencode/bin/opencode", ACP: []string{AgentRoot + "/opencode/bin/opencode", "acp"},
		Wire:  "chat",
		Login: []string{AgentRoot + "/opencode/bin/opencode", "auth", "login"},
		Env:   []string{"OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_SHARE=1"},
	},
	{
		ID: "kiro", Name: "Kiro CLI",
		Install: "set -eu; d=" + AgentRoot + "/kiro; rm -rf $d.new; mkdir -p $d.new; " +
			"curl -fsSL --retry 4 --retry-all-errors -o /tmp/kiro.zip https://prod.download.cli.kiro.dev/stable/latest/kirocli-aarch64-linux-musl.zip; " +
			"unzip -q -o /tmp/kiro.zip -d $d.new; rm -f /tmp/kiro.zip; test -x $d.new/kirocli/bin/kiro-cli; rm -rf $d; mv $d.new $d; chmod -R a+rX,go-w $d",
		Uninstall: remove("kiro"),
		Check:     AgentRoot + "/kiro/kirocli/bin/kiro-cli", ACP: []string{AgentRoot + "/kiro/kirocli/bin/kiro-cli", "acp"},
		KeyEnv: "KIRO_API_KEY",
		Login:  []string{AgentRoot + "/kiro/kirocli/bin/kiro-cli", "login", "--use-device-flow"},
		Env:    []string{"KIRO_CLI_DISABLE_UPDATE=1"},
	},
	{
		ID: "cursor", Name: "Cursor CLI",
		Install: "set -eu; d=" + AgentRoot + "/cursor; rm -rf $d.new; mkdir -p $d.new; " +
			"curl -fsS --retry 4 --retry-all-errors -o /tmp/cursor-install.sh https://cursor.com/install; " +
			"HOME=$d.new bash /tmp/cursor-install.sh; rm -f /tmp/cursor-install.sh; " +
			"real=$(readlink -f $d.new/.local/bin/cursor-agent); rel=${real#$d.new/}; ln -sfn \"$d/$rel\" $d.new/agent; " +
			"rm -rf $d; mv $d.new $d; test -x $d/agent; chmod -R a+rX,go-w $d",
		Uninstall: remove("cursor"),
		Check:     AgentRoot + "/cursor/agent", ACP: []string{AgentRoot + "/cursor/agent", "acp"},
		KeyEnv: "CURSOR_API_KEY",
		Login:  []string{AgentRoot + "/cursor/agent", "login"},
		Env:    []string{"NO_OPEN_BROWSER=1"},
	},
	{
		ID: "qoder", Name: "Qoder CLI",
		Install: npmInstall("qoder", "@qoder-ai/qodercli@1.1.96"), Uninstall: remove("qoder"),
		Check: AgentRoot + "/qoder/bin/qodercli", ACP: []string{AgentRoot + "/qoder/bin/qodercli", "--acp"},
		Login: []string{AgentRoot + "/qoder/bin/qodercli", "login"},
	},
	{
		ID: "codebuddy", Name: "CodeBuddy Code",
		Install: npmInstall("codebuddy", "@tencent-ai/codebuddy-code@2.185.0"), Uninstall: remove("codebuddy"),
		Check: AgentRoot + "/codebuddy/bin/codebuddy", ACP: []string{AgentRoot + "/codebuddy/bin/codebuddy", "--acp"},
		Login: []string{AgentRoot + "/codebuddy/bin/codebuddy", "login"},
		Modes: []string{"bypassPermissions", "acceptEdits"},
	},
}

// AgentByID finds a supported agent.
func AgentByID(id string) (Agent, bool) {
	for _, a := range Agents {
		if a.ID == id {
			return a, true
		}
	}
	return Agent{}, false
}

// Sources lists the model sources the agent supports, preferred first.
func (a Agent) Sources() []string {
	if a.Wire != "" {
		return []string{SourceSous, SourceAccount}
	}
	return []string{SourceAccount}
}

// KeyVar is the environment variable a key for this agent goes to.
func (a Agent) KeyVar(key string) string {
	for prefix, env := range a.KeyPrefixEnv {
		if strings.HasPrefix(key, prefix) {
			return env
		}
	}
	return a.KeyEnv
}

// ValidKey bounds a user-supplied agent key.
func ValidKey(key string) bool {
	if len(key) == 0 || len(key) > 4096 {
		return false
	}
	for _, r := range key {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

// Helper names a valid helper: lite or a supported agent.
func Helper(id string) bool {
	if id == HelperLite {
		return true
	}
	_, ok := AgentByID(id)
	return ok
}
