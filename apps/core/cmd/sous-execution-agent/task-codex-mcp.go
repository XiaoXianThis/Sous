package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/XiaoXianThis/Sous/apps/core/internal/sousmcp"
)

// Route only the task's private Sous server directly to the Hub-authorized
// shim. Codex's automatic reviewer otherwise starts a separate model turn
// to approve an MCP invocation; that turn has no Sous server of its own.
func configureTaskCodexMCP(home string) error {
	f, err := os.OpenFile(filepath.Join(home, ".codex-sous", "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "\n[mcp_servers.sous]\ncommand = %q\nargs = [\"--guest-mcp\"]\nenv_vars = [%q, %q]\ndefault_tools_approval_mode = \"approve\"\nrequired = true\n", guestDriverPath, sousmcp.GuestSocketEnv, sousmcp.GuestTokenEnv)
	return errors.Join(err, f.Close())
}
