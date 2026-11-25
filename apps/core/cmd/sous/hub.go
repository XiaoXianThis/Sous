package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acpagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localdispatch"
)

func runHub(args []string) error {
	flags := flag.NewFlagSet("sous hub", flag.ContinueOnError)
	home := flags.String("home", "", "Sous home (default $SOUS_HOME or ~/.sous)")
	cfgFile := flags.String("config", "", "optional local workspace YAML")
	web := flags.String("web-dir", "", "built WebUI directory")
	listen := flags.String("listen", "", "loopback listen address (default 127.0.0.1:8787)")
	publicURL := flags.String("public-url", "", "matching local browser origin")
	desktopAuth := flags.Bool("desktop-native-auth", false, "allow desktop system authentication over private inherited pipes")
	desktopDebug := flags.Bool("desktop-debug-workspace", false, "enable debug login for the isolated desktop-debug workspace")
	managed := flags.Bool("app-managed", false, "emit one startup record and shut down when stdin closes")
	agentSwitch := flags.Bool("desktop-agent-switch", false, "enable selection of local supervisor modules from the built-in catalog")
	autoFlag := flags.Bool("desktop-auto-work", false, "enable packaged local autonomous Guest work")
	sandboxDispatch := flags.Bool("desktop-sandbox-dispatch", false, "enable workspace requests over the desktop private inherited pipes")
	agent := flags.String("agent", "none", "none, acp (ACP supervisor) or, with --desktop-agent-switch, lead (resident first-party lead)")
	agentConfig := flags.String("agent-config", "", "model YAML for the ACP preview")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *agentSwitch && (!*managed || *agentConfig != "" || *cfgFile != "") {
		return errors.New("desktop agent switch requires --app-managed and the default workspace and model paths")
	}
	if *desktopAuth && (!*managed || *cfgFile != "") {
		return errors.New("desktop native auth requires --app-managed and the default local Hub assembly")
	}
	if *desktopDebug && (!*desktopAuth || !*agentSwitch || *home == "" || filepath.Base(filepath.Clean(*home)) != "desktop-debug") {
		return errors.New("desktop debug requires the managed desktop-debug home")
	}
	if *autoFlag && (runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" || !*desktopAuth || !*agentSwitch || !*managed) {
		return errors.New("automatic local work requires managed Apple Silicon desktop")
	}
	if *sandboxDispatch && !*managed {
		return errors.New("desktop sandbox dispatch requires --app-managed")
	}
	if flags.NArg() != 0 {
		return errors.New("sous hub accepts flags, not positional arguments")
	}
	var factory hub.AgentFactory
	switch *agent {
	case "none":
	case "lead":
		if !*agentSwitch {
			return errors.New("--agent lead requires --desktop-agent-switch")
		}
	case "acp":
		if !*agentSwitch {
			if *agentConfig == "" {
				return errors.New("--agent acp requires --agent-config")
			}
			var err error
			factory, err = acpagent.Factory(*agentConfig)
			if err != nil {
				return fmt.Errorf("ACP supervisor: %w", err)
			}
		}
	default:
		return fmt.Errorf("unknown agent %q (expected none, acp or lead)", *agent)
	}
	if *agent != "acp" && *agentConfig != "" {
		return errors.New("--agent-config requires --agent acp")
	}
	root := *home
	if root == "" {
		var err error
		root, err = sousHome()
		if err != nil {
			return err
		}
	}
	cfg := config.ForLocalWorkspace(filepath.Join(root, "workspace"))
	if *cfgFile != "" {
		var err error
		cfg, err = config.Load(*cfgFile)
		if err != nil {
			return err
		}
		cfg.LocalWorkspace = true
		// The bundled ACP supervisor alone connects to its configured model.
		cfg.Web.Disabled, cfg.MCP.Disabled = true, true
	}
	if *web != "" {
		cfg.WebDir = *web
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *publicURL != "" {
		cfg.PublicURL = strings.TrimRight(*publicURL, "/")
	} else if *listen != "" {
		_, port, err := net.SplitHostPort(*listen)
		if err != nil {
			return fmt.Errorf("invalid --listen: %w", err)
		}
		cfg.PublicURL = "http://localhost:" + port
	}
	cfg.LocalDesktopAuth, cfg.LocalDesktopDebug = *desktopAuth, *desktopDebug
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	data, err := filepath.EvalSymlinks(cfg.DataDir)
	if err != nil {
		return err
	}
	data, err = filepath.Abs(data)
	if err != nil {
		return err
	}
	if *desktopDebug {
		// Reject indirection through either desktop-debug or workspace. A
		// developer may choose the parent directory, but not alias real data.
		parent, err := filepath.EvalSymlinks(filepath.Dir(filepath.Clean(root)))
		if err != nil {
			return err
		}
		parent, err = filepath.Abs(parent)
		if err != nil || data != filepath.Join(parent, "desktop-debug", "workspace") {
			return errors.New("desktop debug workspace must not redirect to another directory")
		}
	}
	// Keep the retired paired workspace untouched, including on a custom path.
	brainPath, err := filepath.Abs(filepath.Join(root, "brain", "data"))
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(brainPath); err == nil {
		brainPath = resolved
	}
	if strings.EqualFold(data, brainPath) {
		return errors.New("local workspace cannot open the relay brain's database")
	}
	if cfg.WebDir != "" {
		if st, err := os.Stat(filepath.Join(cfg.WebDir, "index.html")); err != nil || !st.Mode().IsRegular() {
			return errors.New("built WebUI not found: run wok build web and pass --web-dir")
		}
	}
	cfg.DataDir = data
	cfg.LocalSandboxDispatch = *sandboxDispatch
	var auto *autowork.Config
	if *autoFlag {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		binDir := filepath.Dir(exe)
		runner := filepath.Join(binDir, "sous-sandbox")
		for _, p := range []string{runner, filepath.Join(binDir, "..", "Resources", "sous-execution-agent-linux-arm64")} {
			st, e := os.Lstat(p)
			if e != nil || !st.Mode().IsRegular() {
				return errors.New("packaged local runner or Guest agent missing")
			}
		}
		// The workstation's disk (installed agents, project users) lives
		// under SOUS_HOME/vm; Microsandbox needs a short path for its
		// sockets, so long homes fall back to a private /private/tmp dir.
		vm := filepath.Join(root, "vm")
		if len(vm) > 48 {
			sum := sha256.Sum256([]byte(root))
			vm = fmt.Sprintf("/private/tmp/sous-vm-%d-%x", os.Getuid(), sum[:5])
		}
		auto = &autowork.Config{Home: root, Runner: runner, RuntimeHome: vm}
	}
	var h *hub.Hub
	if *agentSwitch {
		// The app owns the profile path. The browser can submit typed model
		// settings, but cannot name another file or launch program.
		profile := acpagent.DesktopProfile{Home: root}
		catalog := desktopAgents(profile, *agent, auto)
		catalog.BotChat = desktopBotChatEnabled(*desktopAuth)
		catalog.BotAgents = desktopBotAgentsEnabled(*desktopAuth)
		h, err = hub.OpenLocalWithAgents(cfg, catalog)
	} else {
		h, err = hub.Open(cfg, factory)
	}
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *managed {
		pipe := h.SandboxDispatch != nil || *desktopAuth
		h.LocalReady = func(origin, setupURL string) error {
			record := map[string]any{"origin": origin, "setup_url": setupURL}
			if h.SandboxDispatch != nil {
				record["sandbox_dispatch"] = localdispatch.PipeVersion
			}
			if h.AutoWork != nil {
				record["auto_work"] = 1
			}
			if *desktopAuth {
				record["desktop_auth"] = localdispatch.DesktopAuthVersion
			}
			if err := json.NewEncoder(os.Stdout).Encode(record); err != nil {
				return err
			}
			if pipe {
				var grant func(bool) (string, error)
				var lock func()
				if *desktopAuth {
					grant, lock = h.Auth.DesktopGrant, h.Auth.LockDesktop
				}
				var work []func(context.Context, string, string, string) (any, error)
				if h.AutoWork != nil {
					work = append(work, func(ctx context.Context, action, id, dir string) (any, error) {
						switch action {
						case "auto-project":
							return h.AutoWork.ProjectName(ctx, id)
						case "auto-bind":
							return true, h.AutoWork.Bind(ctx, id, dir)
						case "auto-revoke":
							return true, h.AutoWork.Revoke(ctx, id)
						case "auto-directory":
							return h.AutoWork.Directory(ctx, id)
						case "auto-result":
							return h.AutoWork.ResultDirectory(ctx, id)
						default:
							return nil, errors.New("invalid native action")
						}
					})
				}
				go func() { _ = h.SandboxDispatch.ServeDesktop(ctx, os.Stdin, os.Stdout, grant, lock, work...); stop() }()
			}
			return nil
		}
		if !pipe {
			go func() { _, _ = io.Copy(io.Discard, os.Stdin); stop() }()
		}
	}
	return h.Run(ctx)
}

func runACPAgent(args []string) error {
	flags := flag.NewFlagSet("sous agent", flag.ContinueOnError)
	configPath := flags.String("config", "", "first-party ACP supervisor model YAML")
	managed := flags.Bool("managed", false, "use the pinned model snapshot supplied by the parent")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *managed && flags.NArg() == 0 && *configPath == "" {
		return acpagent.ServeManaged(os.Stdin, os.Stdout)
	}
	if *configPath == "" || *managed || flags.NArg() != 0 {
		return errors.New("sous agent requires --config FILE")
	}
	return acpagent.Serve(*configPath, os.Stdin, os.Stdout)
}

func runACPBridge(args []string) error {
	if len(args) != 0 {
		return errors.New("agent-mcp does not accept arguments")
	}
	return acpagent.ServeBridge(os.Stdin, os.Stdout)
}
