package guestwork

import (
	_ "embed"
	"encoding/json"
	"path"
	"strings"
	"time"
)

// Agent is one optional coding agent the workstation can install and drive
// over ACP. The table is shared by the host (install, settings, routing)
// and the Guest driver (how to start it and point it at the relay).
type Agent struct {
	ID   string
	Name string
	// Version is the install pin. An unpinned legacy adapter cannot run P3.
	Version string
	// Install is the legacy non-npm installation command. InstallCommand
	// generates the checked installation for a pinned npm helper.
	Install         string
	npmPackages     []string
	verifiedPackage string // exact manifest required for status and install reuse
	// Uninstall runs as root in the workstation.
	Uninstall string
	// Check is the primary executable. For npm it must match the recorded size.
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

const (
	codexPackage        = "@agentclientprotocol/codex-acp"
	codexCLIPackage     = "@openai/codex"
	CodexAdapterVersion = "2.10.0"
	CodexCLIVersion     = "0.171.0"
	CodexCLI            = AgentRoot + "/codex/bin/codex"
	CodexLegacyCLI      = AgentRoot + "/codex/lib/node_modules/" + codexPackage + "/node_modules/.bin/codex"
	claudeVersion       = "0.110.1"
	opencodeVersion     = "1.19.6"
	qoderVersion        = "1.1.96"
	codebuddyVersion    = "2.185.0"
)

//go:embed agent-install.py
var agentInstallScript string

const installProbeTimeout = 30 * time.Second

type agentInstallCheck struct {
	ID, Dir, Check         string
	Managed                bool
	Package, Version       string
	CLIPackage, CLIVersion string
}

type npmAgentInstall struct {
	agentInstallCheck
	Args, Env, Packages []string
	Timeout             float64
}

// InstallStatus distinguishes missing helpers from existing installs that must
// be explicitly repaired. Do not treat NeedsReinstall as a first installation.
type InstallStatus struct {
	Installed      []string `json:"installed"`
	NeedsReinstall []string `json:"needs_reinstall,omitempty"`
}

func (a Agent) installCheck(root string) agentInstallCheck {
	dir := path.Join(AgentRoot, a.ID)
	check := agentInstallCheck{
		ID: a.ID, Dir: path.Join(root, a.ID), Check: strings.TrimPrefix(a.Check, dir+"/"),
		Managed: len(a.npmPackages) != 0, Package: a.verifiedPackage, Version: a.Version,
	}
	if a.ID == "codex" && a.verifiedPackage == codexPackage {
		check.CLIPackage, check.CLIVersion = codexCLIPackage, CodexCLIVersion
	}
	return check
}

func shellWord(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func runInstallScript(op string, config any) string {
	// All configs contain only strings, booleans, lists, and a fixed timeout.
	b, _ := json.Marshal(config)
	return "exec python3 -I -c " + shellWord(agentInstallScript) + " " + op + " " + shellWord(string(b))
}

func (a Agent) npmInstall(root string, timeout time.Duration) string {
	return runInstallScript("install", npmAgentInstall{agentInstallCheck: a.installCheck(root),
		Args: a.ACP[1:], Env: a.Env, Packages: a.npmPackages, Timeout: timeout.Seconds()})
}

func (a Agent) InstallCommand() string {
	if len(a.npmPackages) == 0 {
		return a.Install
	}
	return a.npmInstall(AgentRoot, installProbeTimeout)
}

func (a Agent) UninstallCommand() string {
	if len(a.npmPackages) == 0 {
		return a.Uninstall
	}
	dir := path.Join(AgentRoot, "."+a.ID+".install.lock")
	return "set -eu; mkdir -p " + AgentRoot + "; exec flock -x " + shellWord(dir) + " sh -c " + shellWord(a.Uninstall)
}

func installStatusCommand(root string, agents []Agent) string {
	checks := make([]agentInstallCheck, 0, len(agents))
	for _, a := range agents {
		checks = append(checks, a.installCheck(root))
	}
	return runInstallScript("status", checks)
}

func InstallStatusCommand(agents []Agent) string { return installStatusCommand(AgentRoot, agents) }

func remove(id string) string {
	return "rm -rf " + AgentRoot + "/" + id + " " + AgentRoot + "/" + id + ".new " + AccountRoot + "/" + id
}

// Agents is the first set of supported agents (decision 0037).
var Agents = []Agent{
	{
		ID: "codex", Name: "Codex", Version: CodexAdapterVersion,
		npmPackages: []string{codexPackage + "@" + CodexAdapterVersion, codexCLIPackage + "@" + CodexCLIVersion}, verifiedPackage: codexPackage, Uninstall: remove("codex"),
		Check: AgentRoot + "/codex/bin/codex-acp", ACP: []string{AgentRoot + "/codex/bin/codex-acp"},
		Wire: "responses", KeyEnv: "OPENAI_API_KEY",
		Login: []string{"/bin/sh", "-c", `if [ -x "$1" ]; then exec "$1" login --device-auth; fi; exec "$2" login --device-auth`, "sh", CodexCLI, CodexLegacyCLI},
		Modes: []string{"full-access", "auto"},
	},
	{
		ID: "claude", Name: "Claude Code", Version: claudeVersion,
		npmPackages: []string{"@anthropic-ai/claude-code@2.1.331", "@agentclientprotocol/claude-agent-acp@" + claudeVersion}, Uninstall: remove("claude"),
		Check: AgentRoot + "/claude/bin/claude-agent-acp", ACP: []string{AgentRoot + "/claude/bin/claude-agent-acp"},
		Wire: "messages", KeyEnv: "ANTHROPIC_API_KEY", KeyPrefixEnv: map[string]string{"sk-ant-oat": "CLAUDE_CODE_OAUTH_TOKEN"},
		Login: []string{AgentRoot + "/claude/bin/claude", "setup-token"},
		Modes: []string{"bypassPermissions", "acceptEdits"},
		Env:   []string{"DISABLE_AUTOUPDATER=1", "DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "IS_SANDBOX=1"},
	},
	{
		ID: "opencode", Name: "opencode", Version: opencodeVersion,
		npmPackages: []string{"opencode-ai@" + opencodeVersion}, Uninstall: remove("opencode"),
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
		ID: "qoder", Name: "Qoder CLI", Version: qoderVersion,
		npmPackages: []string{"@qoder-ai/qodercli@" + qoderVersion}, Uninstall: remove("qoder"),
		Check: AgentRoot + "/qoder/bin/qodercli", ACP: []string{AgentRoot + "/qoder/bin/qodercli", "--acp"},
		Login: []string{AgentRoot + "/qoder/bin/qodercli", "login"},
	},
	{
		ID: "codebuddy", Name: "CodeBuddy Code", Version: codebuddyVersion,
		npmPackages: []string{"@tencent-ai/codebuddy-code@" + codebuddyVersion}, Uninstall: remove("codebuddy"),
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
