//go:build cgo

package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

func runAuto(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("sous-sandbox auto-agent", flag.ContinueOnError)
	o := localrun.Options{Offline: true, GuestOptions: localrun.GuestOptions{Timeout: 58 * time.Minute}}
	flags.StringVar(&o.Source, "source", "", "")
	flags.StringVar(&o.SourceIdentity, "source-identity", "", "")
	flags.StringVar(&o.Output, "output", "", "")
	flags.StringVar(&o.Home, "runtime-home", "", "")
	flags.StringVar(&o.RuntimePath, "msb", "", "")
	flags.StringVar(&o.FirmwarePath, "firmware", "", "")
	flags.StringVar(&o.ImageArchive, "image-archive", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected auto-agent arguments")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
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
	o.Agent = &localrun.AgentOptions{Binary: filepath.Join(filepath.Dir(bin), "..", "Resources", "sous-execution-agent-linux-arm64"), Goal: start.Goal, Verify: start.Verify, Helper: start.Helper, Model: func(_ context.Context, r guestwork.Request) (*provider.Message, error) {
		if err := guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "model", Request: &r}); err != nil {
			return nil, err
		}
		var reply guestwork.Reply
		if err := next(&reply); err != nil || reply.Goal != "" || reply.Message == nil {
			return nil, errors.New("invalid model broker reply")
		}
		return reply.Message, nil
	}}
	if o.Agent.Helper == "" {
		o.Agent.Helper = guestwork.HelperLite
	}
	o.Agent.HTTP = func(_ context.Context, path, body string) (*guestwork.HTTPReply, error) {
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
	o.Agent.Retry = func() error { return guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "retry"}) }
	o.Progress = func(p string) {
		switch p {
		case "prepare", "baseline", "execute", "verify", "retry":
			if err := guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "phase", Phase: p}); err != nil {
				cancel()
			}
		}
	}
	res, err := localrun.Run(ctx, o)
	if err != nil {
		return err
	}
	return guestwork.Encode(os.Stdout, guestwork.Frame{Kind: "result", Result: res.Agent})
}
