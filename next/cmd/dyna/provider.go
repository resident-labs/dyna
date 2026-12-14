package main

import (
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/resident-labs/dyna/box/agent"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/spf13/cobra"
)

// Runtime, link and worker use the Dyna executable pinned at activation.
func addProviderCommands(root *cobra.Command) {
	root.AddCommand(&cobra.Command{Use: "provider-egress GATE_PATH", Hidden: true, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return providerhost.ServeEgress(ctx, args[0])
	}})
	root.AddCommand(&cobra.Command{Use: "provider-runtime ADAPTER GIB", Hidden: true, Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if os.Getpid() == 1 {
			return providerInit()
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		gib, err := strconv.Atoi(args[1])
		if err != nil {
			return err
		}
		return provider.Run(ctx, args[0], provider.Budget(gib))
	}})
	root.AddCommand(&cobra.Command{Use: "provider-link", Hidden: true, Args: cobra.RangeArgs(1, 3), RunE: func(cmd *cobra.Command, args []string) error {
		return provider.Link(cmd.Context(), args, cmd.InOrStdin(), cmd.OutOrStdout())
	}})
	root.AddCommand(&cobra.Command{Use: "provider-smoke [proof]", Hidden: true, ValidArgs: []string{"proof"}, Args: cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs), RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return providerhost.Smoke(ctx, cmd.OutOrStdout(), len(args) != 0)
	}})
	root.AddCommand(&cobra.Command{Use: "provider-worker", Hidden: true, ValidArgs: []string{"smoke"}, Args: cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs), RunE: func(cmd *cobra.Command, args []string) error {
		run := agent.RunConversation
		if len(args) != 0 {
			run = provider.SmokeWorker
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
