//go:build cgo

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// wsFlags are shared by auto-agent and the ws commands.
func wsFlags(name string) (*flag.FlagSet, *localrun.Workstation, *string) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	w := &localrun.Workstation{}
	sousHome := new(string)
	flags.StringVar(&w.Home, "runtime-home", "", "")
	flags.StringVar(&w.RuntimePath, "msb", "", "")
	flags.StringVar(&w.FirmwarePath, "firmware", "", "")
	flags.StringVar(&w.ImageArchive, "image-archive", "", "")
	flags.StringVar(&w.Network, "network", localrun.NetworkOpen, "")
	flags.StringVar(sousHome, "sous-home", "", "")
	return flags, w, sousHome
}

func finish(w *localrun.Workstation, sousHome string) error {
	if !filepath.IsAbs(sousHome) || filepath.Clean(sousHome) != sousHome {
		return errors.New("--sous-home must be an absolute path")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(sousHome); err == nil {
		sousHome = real // the VM's bind mount refuses paths through links
	}
	w.Projects = filepath.Join(sousHome, "projects")
	w.Driver = filepath.Join(filepath.Dir(bin), "..", "Resources", "sous-execution-agent-linux-arm64")
	if w.Network != localrun.NetworkOpen && w.Network != localrun.NetworkLimited {
		return errors.New("--network must be open or limited")
	}
	return nil
}

func runAuto(ctx context.Context, args []string) error {
	flags, w, sousHome := wsFlags("sous-sandbox auto-agent")
	t := localrun.TaskOptions{Timeout: 58 * time.Minute}
	flags.StringVar(&t.Source, "source", "", "")
	flags.StringVar(&t.SourceIdentity, "source-identity", "", "")
	flags.StringVar(&t.Output, "output", "", "")
	flags.StringVar(&t.Project, "project", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected auto-agent arguments")
	}
	if err := finish(w, *sousHome); err != nil {
		return err
	}
	t.SousHome = filepath.Dir(w.Projects)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	frames := make(chan []byte)
	go func() {
		defer close(frames)
		defer cancel()
		scan := guestwork.Scanner(os.Stdin)
		for scan.Scan() {
			select {
			case frames <- append([]byte(nil), scan.Bytes()...):
			case <-ctx.Done():
				return
			}
		}
	}()
	next := func(v any) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-frames:
			if !ok {
				return errors.New("automatic run owner disconnected")
			}
			return guestwork.Decode(line, v)
		}
	}
	var start guestwork.Start
	if err := next(&start); err != nil {
		return err
	}
	a := localrun.AgentOptions{Goal: start.Goal, Verify: start.Verify, Helper: start.Helper, Source: start.Source, ModelName: start.Model, Key: start.Key}
	if a.Helper == "" {
		a.Helper = guestwork.HelperLite
	}
	if start.Project != "" && start.Project != t.Project {
		return errors.New("project mismatch")
	}
	a.Model = func(_ context.Context, r guestwork.Request) (*provider.Message, error) {
		if err := guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "model", Request: &r}); err != nil {
			return nil, err
		}
		var reply guestwork.Reply
		if err := next(&reply); err != nil || reply.Goal != "" || reply.Message == nil {
			return nil, errors.New("invalid model broker reply")
		}
		return reply.Message, nil
	}
	a.HTTP = func(_ context.Context, path, body string) (*guestwork.HTTPReply, error) {
		r := guestwork.Request{Kind: "http", Path: path, Body: body}
		if err := guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "http", Request: &r}); err != nil {
			return nil, err
		}
		var reply guestwork.Reply
		if err := next(&reply); err != nil || reply.HTTP == nil || reply.Message != nil {
			return nil, errors.New("invalid model relay reply")
		}
		return reply.HTTP, nil
	}
	a.Retry = func() error { return guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "retry"}) }
	t.Agent = a
	t.Progress = func(p string) {
		switch p {
		case "prepare", "baseline", "execute", "verify", "retry":
			if err := guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "phase", Phase: p}); err != nil {
				cancel()
			}
		}
	}
	res, err := w.RunTask(ctx, t)
	if err != nil {
		return err
	}
	return guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "result", Result: res})
}

// runWS runs workstation commands for the desktop's settings:
//
//	ws status | ws install ID | ws uninstall ID | ws login ID | ws stop
func runWS(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: sous-sandbox ws status|install|uninstall|login|stop [agent] [flags]")
	}
	cmd, rest := args[0], args[1:]
	id := ""
	if cmd == "install" || cmd == "uninstall" || cmd == "login" {
		if len(rest) == 0 {
			return errors.New("missing agent id")
		}
		id, rest = rest[0], rest[1:]
		if _, ok := guestwork.AgentByID(id); !ok {
			return errors.New("unknown agent")
		}
	}
	flags, w, sousHome := wsFlags("sous-sandbox ws " + cmd)
	if err := flags.Parse(rest); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	if err := finish(w, *sousHome); err != nil {
		return err
	}
	if cmd == "stop" {
		return w.Stop(ctx)
	}
	s, err := w.Open(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	switch cmd {
	case "status":
		installed, err := s.Installed(ctx)
		if err != nil {
			return err
		}
		list := []string{}
		for _, a := range guestwork.Agents {
			if installed[a.ID] {
				list = append(list, a.ID)
			}
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"installed": list})
	case "install", "uninstall":
		return s.Install(ctx, id, cmd == "uninstall", os.Stdout)
	case "login":
		code, err := s.Login(ctx, id, os.Stdin, os.Stdout)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("登录命令退出码 %d", code)
		}
		return nil
	}
	return errors.New("unknown ws command")
}
