// Command sous launches standalone workspaces and their optional components.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/update"
	"github.com/XiaoXianThis/Sous/apps/core/internal/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "sous:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  sous hub [--web-dir DIR] [--agent none|acp] [--agent-config FILE] [--home DIR]
  sous hosted-hub --config FILE [--setup-link-file FILE]
  sous agent --config FILE
  sous cloud --config FILE
  sous cloud-worker --help
  sous cloud-controller --help
  sous update [--check] [--version vX.Y.Z]
  sous release keygen --key FILE | sign --key FILE --tag vX.Y.Z <checksums.txt>
  sous version
`)
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return errors.New("missing command")
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "hub":
		return runHub(rest)
	case "hosted-hub":
		return runHostedHub(rest)
	case "cloud":
		return runCloud(rest)
	case "cloud-controller":
		return runCloudController(rest)
	case "cloud-worker":
		return runCloudWorker(rest)
	case "agent":
		return runACPAgent(rest)
	case "agent-mcp":
		return runACPBridge(rest)
	case "release":
		return runRelease(rest)
	case "update":
		return runUpdate(rest)
	case "version":
		if len(rest) != 0 {
			return errors.New("sous version does not accept arguments")
		}
		fmt.Println(version.Version)
		return nil
	case "help", "-h", "--help":
		usage()
		return nil
	}
	usage()
	return fmt.Errorf("unknown command %q", cmd)
}

func sousHome() (string, error) {
	if dir := os.Getenv("SOUS_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".sous"), nil
}

func runRelease(args []string) error {
	flags := flag.NewFlagSet("sous release", flag.ContinueOnError)
	key := flags.String("key", "", "release signing key file")
	tag := flags.String("tag", "", "release tag (sign)")
	// Accept flags after the subcommand and checksum file as well.
	var options, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") {
			options = append(options, arg)
			name := strings.TrimLeft(arg, "-")
			if (name == "key" || name == "tag") && i+1 < len(args) {
				i++
				options = append(options, args[i])
			}
		} else {
			positional = append(positional, arg)
		}
	}
	if err := flags.Parse(append(append(options, "--"), positional...)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	return releaseCommand(flags.Args(), *key, *tag)
}

func runUpdate(args []string) error {
	flags := flag.NewFlagSet("sous update", flag.ContinueOnError)
	checkOnly := flags.Bool("check", false, "only check for a newer release")
	tag := flags.String("version", "", "release tag to install (default: latest)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("sous update does not accept positional arguments")
	}
	ctx := context.Background()
	cl := update.Client{}
	rel, err := cl.Release(ctx, *tag)
	if err != nil {
		return err
	}
	fmt.Printf("当前版本：%s，最新版本：%s\n", version.Version, rel.Tag)
	if *checkOnly {
		return nil
	}
	if *tag == "" && !update.Newer(rel.Tag, version.Version) && version.Version != "dev" {
		fmt.Println("已经是最新版本。")
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	installed, err := cl.Install(ctx, rel.Tag, exe)
	if err != nil {
		return err
	}
	fmt.Printf("已安装 %s。下次启动时使用新版本。\n", installed)
	return nil
}
