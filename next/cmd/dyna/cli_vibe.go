package main

import (
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func vibeCommand(getClient func() client) *cobra.Command {
	vibe := &cobra.Command{Use: "vibe"}
	var file string
	add := &cobra.Command{Use: "import LABEL", Short: "Store a Vibe sign-in without activating it", Long: `On the engine host's owner socket only. Stage the Vibe sign-in in a private directory under the host data folder, vibe/imports/NAME. Only .env (0600, one MISTRAL_API_KEY entry) and auth_mechanism.json are copied. Do not pass a credential or a path. Prints the new account ID without activating the account.`, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		out, err := getClient().VibeImport(cmd.Context(), contract.VibeImportRequest{Label: args[0], File: file})
		if err == nil {
			fmt.Fprintln(cmd.OutOrStdout(), out.Account)
		}
		return err
	}}
	add.Flags().StringVar(&file, "file", "", "name of the directory under vibe/imports (required)")
	_ = add.MarkFlagRequired("file")
	vibe.AddCommand(add)
	return vibe
}
