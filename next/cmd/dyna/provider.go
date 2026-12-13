package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/spf13/cobra"
)

// All three processes use the same Dyna executable pinned at activation. A
// provider must not report readiness before the worker adapter is installed.
func addProviderCommands(root *cobra.Command, worker func(context.Context, *http.Client) error) {
	root.AddCommand(&cobra.Command{Use: "provider-runtime", Hidden: true, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if worker == nil && args[0] != "smoke" {
			return errors.New("provider worker not installed")
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return provider.Run(ctx, args[0])
	}})
	root.AddCommand(&cobra.Command{Use: "provider-link", Hidden: true, Args: cobra.RangeArgs(1, 3), RunE: func(cmd *cobra.Command, args []string) error {
		return provider.Link(cmd.Context(), args, cmd.InOrStdin(), cmd.OutOrStdout())
	}})
	root.AddCommand(&cobra.Command{Use: "provider-smoke", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return providerhost.Smoke(ctx, cmd.OutOrStdout())
	}})
	root.AddCommand(&cobra.Command{Use: "provider-worker", Hidden: true, ValidArgs: []string{"smoke"}, Args: cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs), RunE: func(cmd *cobra.Command, args []string) error {
		run := worker
		if len(args) != 0 {
			run = provider.SmokeWorker
		}
		if run == nil {
			return errors.New("provider worker not installed")
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		err := provider.Worker(ctx, run)
		if err == provider.ErrStateLost {
			return nil
		}
		if err == provider.ErrParked {
			return commandExit(provider.ParkedExit)
		}
		return err
	}})
}
