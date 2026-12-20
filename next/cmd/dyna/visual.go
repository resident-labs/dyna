package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/resident-labs/dyna/box/visual"
	"github.com/spf13/cobra"
)

func visualCommand() *cobra.Command {
	var width int
	var theme string
	cmd := &cobra.Command{Use: "visual"}
	preview := &cobra.Command{Use: "preview FILE", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		doc, err := visual.ReadHTML(args[0])
		if err != nil {
			return err
		}
		result, err := visual.Preview(cmd.Context(), doc, width, theme)
		if err != nil {
			return err
		}
		dir, err := os.MkdirTemp(os.Getenv("DYNA_SCRATCH"), "visual-")
		if err != nil {
			return err
		}
		path := filepath.Join(dir, "preview.png")
		if err = os.WriteFile(path, result.PNG, 0600); err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "%s\ncontentHeight: %d\n", path, result.ContentHeight)
		for _, line := range result.Console {
			fmt.Fprintln(out, line)
		}
		return nil
	}}
	preview.Flags().IntVar(&width, "width", 800, "Viewport width in pixels")
	preview.Flags().StringVar(&theme, "theme", "dark", "Color scheme (dark or light)")
	cmd.AddCommand(preview)
	return cmd
}
