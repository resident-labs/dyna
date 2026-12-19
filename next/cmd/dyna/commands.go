package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func commandsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "commands QUERY",
		Short: "Search available Dyna CLI commands by name or description",
		Long:  "Search visible runnable Dyna CLI commands in your current scope by command path or short description (case-insensitive, local only).",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			words := strings.Fields(strings.ToLower(strings.Join(args, " ")))
			if len(words) == 0 {
				return errors.New("query is required")
			}
			out := cmd.OutOrStdout()
			ownerMatch := false
			var walk func(c *cobra.Command) error
			walk = func(c *cobra.Command) error {
				for _, child := range c.Commands() {
					ownerOnly := child.Annotations[ownerSocketHint] != ""
					if (child.Hidden && !ownerOnly) || child.Name() == "help" || child.Name() == "completion" {
						continue
					}
					if child.Runnable() {
						path := child.CommandPath()
						haystack := strings.ToLower(path + " " + child.Short)
						matched := true
						for _, word := range words {
							if !strings.Contains(haystack, word) {
								matched = false
								break
							}
						}
						if matched && ownerOnly {
							ownerMatch = true
						} else if matched {
							summary := conciseCommandShort(child.Short)
							var err error
							if summary != "" {
								_, err = fmt.Fprintf(out, "%s\t%s\n", path, summary)
							} else {
								_, err = fmt.Fprintln(out, path)
							}
							if err != nil {
								return err
							}
						}
					}
					if err := walk(child); err != nil {
						return err
					}
				}
				return nil
			}
			if err := walk(cmd.Root()); err != nil {
				return err
			}
			// Exact infrastructure queries like web or engine also occur as
			// substrings of owner command paths and descriptions.
			if ownerMatch && !outsideOwnerCLI(strings.Join(words, " ")) {
				_, err := fmt.Fprintln(out, "Additional owner-only commands match on the engine host; room roots run dyna on the engine host (see dyna-admin).")
				return err
			}
			return nil
		},
	}
}

func conciseCommandShort(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.Index(s, ". "); i >= 0 {
		s = s[:i+1]
	}
	const maxRunes = 120
	if runes := []rune(s); len(runes) > maxRunes {
		return strings.TrimRight(string(runes[:maxRunes-1]), " ,;:") + "…"
	}
	return s
}
