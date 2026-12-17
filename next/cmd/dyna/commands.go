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
			var walk func(c *cobra.Command) error
			walk = func(c *cobra.Command) error {
				for _, child := range c.Commands() {
					if child.Hidden || child.Name() == "help" || child.Name() == "completion" {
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
						if matched {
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
			return walk(cmd.Root())
		},
	}
}

func conciseCommandShort(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	if i := strings.Index(s, ". "); i >= 0 {
		first := s[:i+1]
		if len(first) <= 20 {
			if rest := s[i+2:]; rest != "" {
				if j := strings.Index(rest, ". "); j >= 0 {
					first = s[:i+2+j+1]
				} else {
					first = s
				}
			}
		}
		s = first
	}
	const maxLen = 120
	if len(s) <= maxLen {
		return s
	}
	cut := s[:maxLen-3]
	if sp := strings.LastIndexByte(cut, ' '); sp > maxLen/2 {
		cut = cut[:sp]
	}
	return strings.TrimRight(cut, " ,;:") + "..."
}
