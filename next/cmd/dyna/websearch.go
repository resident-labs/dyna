package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func webSearchCommand(get func() *socketClient, scope cliScope) *cobra.Command {
	var limit int
	var query string
	var pretty bool
	c := &cobra.Command{Use: "web QUERY", RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 && query == "" && scope == scopeOwner && !cmd.Flags().Changed("limit") && !pretty {
			r, err := call[contract.WebLoginRequest, contract.WebLoginResponse](cmd.Context(), get(), contract.MethodWebLogin, contract.WebLoginRequest{})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), r.URL)
			return err
		}
		if len(args) == 2 && args[0] == "search" {
			args = args[1:]
		} // older CLI spelling
		if len(args) == 1 && query == "" {
			query = args[0]
		} else if len(args) != 0 || query == "" {
			return fmt.Errorf("give one query: dyna web QUERY")
		}
		result, err := call[contract.WebSearchRequest, contract.WebSearchResponse](cmd.Context(), get(), contract.MethodWebSearch, contract.WebSearchRequest{Query: query, Limit: limit})
		if err != nil {
			return err
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		if pretty {
			enc.SetIndent("", "  ")
		}
		return enc.Encode(result)
	}}
	if scope == scopeOwner {
		c.Use = "web [QUERY]"
		c.Long = "With a query, search the web. Without one, print a link to the web UI. If the engine is on another machine, forward its port first, for example ssh -L 7790:127.0.0.1:7790 <user>@<host>."
	}
	c.Flags().IntVar(&limit, "limit", 0, "Maximum results, 1 to 10 (default 5)")
	c.Flags().StringVar(&query, "query", "", "Search query instead of a positional argument")
	c.Flags().BoolVar(&pretty, "pretty", false, "Indent the JSON result")
	return c
}

func websearchKeyCommand(get func() *socketClient) *cobra.Command {
	c := &cobra.Command{Use: "websearch"}
	c.AddCommand(&cobra.Command{Use: "set-key PROVIDER", Short: "Read a search key from standard input", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 4098))
		if err != nil {
			return fmt.Errorf("could not read search key")
		}
		key := strings.TrimRight(string(data), "\r\n")
		if len(key) > 4096 {
			return fmt.Errorf("search key is too long")
		}
		_, err = call[contract.WebsearchSetKeyRequest, contract.WebsearchSetKeyResponse](cmd.Context(), get(), contract.MethodWebsearchSetKey, contract.WebsearchSetKeyRequest{Provider: contract.WebSearchProvider(args[0]), Key: key})
		return err
	}})
	c.AddCommand(&cobra.Command{Use: "remove-key PROVIDER", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := call[contract.WebsearchRemoveKeyRequest, contract.WebsearchRemoveKeyResponse](cmd.Context(), get(), contract.MethodWebsearchRemoveKey, contract.WebsearchRemoveKeyRequest{Provider: contract.WebSearchProvider(args[0])})
		return err
	}})
	return c
}
