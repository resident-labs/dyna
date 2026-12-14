package main

import (
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func agyCommand(getClient func() client) *cobra.Command {
	agy := &cobra.Command{Use: "agy"}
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
	agy.AddCommand(seed, use, import_)
	return agy
}
