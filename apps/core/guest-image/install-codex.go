// Generate the image's Codex install script from the workstation recipe.
package main

import (
	"fmt"
	"os"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

func main() {
	a, ok := guestwork.AgentByID("codex")
	if !ok || a.Version == "" || a.InstallCommand() == "" {
		fmt.Fprintln(os.Stderr, "no pinned Codex installation recipe")
		os.Exit(1)
	}
	fmt.Println(a.InstallCommand())
}
