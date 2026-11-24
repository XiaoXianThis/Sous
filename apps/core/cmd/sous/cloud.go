package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/XiaoXianThis/Sous/apps/core/internal/cloudsvc"
)

// runCloud starts the Sous cloud service (decision 0035): accounts, device
// login, the metered model gateway and the encrypted inbox. It is a
// separate service from any workspace Hub; see docs/guides/cloud-service.md.
func runCloud(args []string) error {
	flags := flag.NewFlagSet("sous cloud", flag.ContinueOnError)
	cfgFile := flags.String("config", "", "cloud service YAML (see work/infra/cloud/cloud.example.yaml)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *cfgFile == "" || flags.NArg() != 0 {
		return errors.New("usage: sous cloud --config FILE")
	}
	cfg, err := cloudsvc.LoadConfig(*cfgFile)
	if err != nil {
		return err
	}
	srv, err := cloudsvc.New(cfg, cloudsvc.Options{})
	if err != nil {
		return err
	}
	defer srv.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.Run(ctx)
}
