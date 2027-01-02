package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/kelchm/home-lab/tools/rig/internal/cli"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app := cli.DefaultApp(version)
	os.Exit(app.Execute(ctx, os.Args[1:]))
}
