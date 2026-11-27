//go:build cgo

package main

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
)

func runBotGuest(ctx context.Context, args []string) error {
	flags, w, sousHome := wsFlags("sous-sandbox bot-guest")
	key := flags.String("isolation-key", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *key == "" {
		return errors.New("invalid bot Guest arguments")
	}
	if err := finish(w, *sousHome); err != nil {
		return err
	}
	guest := localrun.BotGuest{Workstation: *w, BotID: *key}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return guest.Run(ctx, func(wire io.ReadWriter) error {
		// This goroutine owns stdin until EOF or process exit. EOF before
		// any more requests is the parent's explicit teardown signal.
		go func() {
			_, _ = io.Copy(wire, os.Stdin)
			cancel()
		}()
		_, err := io.Copy(os.Stdout, wire)
		if ctx.Err() != nil {
			return nil // Guest.Run still confirms VM destruction
		}
		return err
	})
}
