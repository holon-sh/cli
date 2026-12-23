package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/holon-sh/cli/internal/selfupdate"
	"github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/cli/pkg/installation"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := installation.ClientConfig{Output: os.Stderr}
	command := cli.NewCommand(version, client.AppToken, client.AppContracts)
	update := selfupdate.Command(version)
	command.AddCommand(append(installation.Commands(), update)...)
	if cmd, _, err := command.Find(os.Args[1:]); err == nil && cmd != update {
		selfupdate.Start()
	}
	command.SetOut(os.Stdout)
	if err := command.ExecuteContext(ctx); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "holon: %s\n", err)
		os.Exit(1)
	}
}
