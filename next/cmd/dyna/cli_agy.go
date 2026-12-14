package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

const agyExecOnlyStatus = "host commands only; Dyna compute/sign-in denied; physical inventory UNVERIFIED"

func agyCommand(getClient func() client) *cobra.Command {
	agy := &cobra.Command{Use: "agy"}
	inspect := &cobra.Command{Use: "inspect", Short: "Inspect registered hosts for access to legacy Antigravity sign-ins", Long: "Only the owner, before cutover. Observe current registrations over existing connections, without contacting Google, opening sign-ins or changing accounts. Reports the number of workspaces holding inert legacy state, or the stage that failed. On exec-only hosts it checks identity without running Podman and reports physical inventory UNVERIFIED. Any incomplete inspection fails the command. Even a complete observation is not permission to activate.", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 100*time.Second)
		defer cancel()
		out, err := getClient().AgyInspect(ctx, contract.AgyInspectRequest{})
		if err != nil {
			return err
		}
		incomplete := len(out.Hosts) == 0
		for _, h := range out.Hosts {
			fmt.Fprintf(cmd.OutOrStdout(), "%s (registration %d, %d ms): ", h.Host, h.Registration, h.ElapsedMS)
			if h.ExecOnly {
				fmt.Fprintln(cmd.OutOrStdout(), agyExecOnlyStatus)
				incomplete = true
			} else if h.Inert == nil {
				fmt.Fprintf(cmd.OutOrStdout(), "not observed: %s\n", h.Failure)
				incomplete = true
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "workspaces with inert legacy state: %d\n", *h.Inert)
			}
		}
		if incomplete {
			return fmt.Errorf("legacy inventory incomplete")
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Observed current registrations only. Activation eligibility was not checked.")
		return nil
	}}
	retired := func(cmd *cobra.Command, args []string) error { return fmt.Errorf("%s", contract.AgyLegacyRetired) }
	seed := &cobra.Command{Use: "seed HOST", Hidden: true, Long: contract.AgyLegacyRetired, RunE: retired}
	use := &cobra.Command{Use: "use ACCOUNT", Hidden: true, Long: contract.AgyLegacyRetired, RunE: retired}
	var file string
	var active bool
	import_ := &cobra.Command{Use: "import LABEL", Short: "Take an existing Antigravity sign-in as an account", Long: "Take an Antigravity sign-in made outside Dyna as an account with the label you choose. --file NAME is required: a token file, or a sign-in folder such as accounts/second (its antigravity-acp/antigravity-oauth-token is taken), in the engine host's agy accounts folder (a plain name there, not a path and not main; no link on the way; boxes do not mount that folder). It is copied whole and never read, parsed or logged, and Dyna never reads main. Stores only; --active is retired and refused. Only the owner, and only on the engine host.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if active {
			return retired(cmd, args)
		}
		out, err := getClient().AgyImport(cmd.Context(), contract.AgyImportRequest{Label: args[0], File: file})
		if err == nil {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n", out.Account)
		}
		return err
	}}
	import_.Flags().StringVar(&file, "file", "", "a token file or a sign-in folder (such as second) in the agy accounts folder (required)")
	import_.Flags().BoolVar(&active, "active", false, "retired: active imports are refused")
	_ = import_.MarkFlagRequired("file")
	var confirm bool
	stopHeld := &cobra.Command{Use: "stop-held [--confirm ACCOUNT_ID GENERATION]", Short: "Preview or stop the recorded held Antigravity runtime without activating an account", Long: `Recovery on the engine's owner socket only, after a verified cutover. Run without arguments to see the recorded account ID and generation. This is not a health check.

During maintenance, after checking outstanding work, --confirm removes only that held provider container and its transient network endpoint, even if work in it will be interrupted. An intact boot receipt is required. Use the original engine data, Podman user and store, never a relocated copy. No account is activated or changed. Host recovery still needs strict inventory. If interrupted, check the record again before retrying.`, Args: cobra.MaximumNArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		req := contract.AgyStopHeldRequest{Confirm: confirm}
		if confirm {
			if len(args) != 2 || args[0] == "" {
				return fmt.Errorf("--confirm requires the account ID and generation from dyna agy stop-held")
			}
			generation, err := strconv.ParseInt(args[1], 10, 64)
			if err != nil || generation < 1 {
				return fmt.Errorf("generation must be a positive integer")
			}
			req.Account, req.Generation = contract.AccountID(args[0]), generation
		} else if len(args) != 0 {
			return fmt.Errorf("run dyna agy stop-held without arguments to preview, or use --confirm ACCOUNT_ID GENERATION")
		}
		out, err := getClient().AgyStopHeld(cmd.Context(), req)
		if err != nil {
			return err
		}
		switch {
		case out.Stopped:
			fmt.Fprintf(cmd.OutOrStdout(), "Stopped %s generation %d. Antigravity stays held. Host recovery still requires strict inventory.\n", out.Account, out.Generation)
		case out.Account == "":
			fmt.Fprintln(cmd.OutOrStdout(), "Antigravity is held; no live runtime is recorded.")
		default:
			fmt.Fprintf(cmd.OutOrStdout(), "Antigravity is held. Recorded runtime: %s generation %d (not a health check). No change.\nTo stop only this runtime after checking outstanding work: dyna agy stop-held --confirm %s %d\n", out.Account, out.Generation, out.Account, out.Generation)
		}
		return nil
	}}
	stopHeld.Flags().BoolVar(&confirm, "confirm", false, "stop this exact recorded runtime and keep Antigravity held")
	agy.AddCommand(inspect, stopHeld, seed, use, import_)
	return agy
}
