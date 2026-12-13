package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/spf13/cobra"
)

// All three processes use the same Dyna executable pinned at activation. A
// provider must not report readiness before the worker adapter is installed.
func addProviderCommands(root *cobra.Command, worker func(context.Context, *http.Client) error) {
	root.AddCommand(&cobra.Command{Use: "provider-runtime", Hidden: true, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if worker == nil {
			return errors.New("provider worker not installed")
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return provider.Run(ctx, args[0])
	}})
	root.AddCommand(&cobra.Command{Use: "provider-link", Hidden: true, Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
		return provider.Link(cmd.Context(), args, cmd.InOrStdin(), cmd.OutOrStdout())
	}})
	if worker != nil {
		root.AddCommand(&cobra.Command{Use: "provider-worker", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return provider.Worker(ctx, worker)
		}})
	}
}
