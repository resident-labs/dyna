package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
	"io"
	"os"
	"unicode/utf8"
)

func (c *socketClient) RoomDiscord(ctx context.Context, req contract.RoomDiscordRequest) (contract.RoomDiscordResponse, error) {
	return call[contract.RoomDiscordRequest, contract.RoomDiscordResponse](ctx, c, contract.MethodRoomDiscord, req)
}
func roomDiscordCommand(getClient func() client) *cobra.Command {
	var server, channel, session, instructionsFile, policyFile string
	var remove, bots bool
	cmd := &cobra.Command{Use: "discord ROOM", Short: "Map a Discord server or channel to a room", Long: "Map with --server ID and optionally --channel ID, --session NAME (default root), and --instructions-file FILE. For public servers use a cheap front child of root with no repository or host access. Start it without a goal: it has no finish line, and an idle session with an open goal is reported as stalled. --bots (with --channel) lets other bots talk in that channel and its threads: their messages are outside text, one starts a turn only when it mentions or replies to the bot, at most 10 an hour per bot; --bots=false turns it off. No flags lists this room's mappings.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		req := contract.RoomDiscordRequest{Room: contract.RoomID(args[0]), Server: server, Channel: channel, Remove: remove}
		if cmd.Flags().Changed("bots") {
			req.Bots = &bots
		}
		if cmd.Flags().Changed("session") {
			req.Session = session
		}
		if instructionsFile != "" {
			input := cmd.InOrStdin()
			if instructionsFile != "-" {
				file, err := os.Open(instructionsFile)
				if err != nil {
					return err
				}
				defer file.Close()
				input = file
			}
			data, err := io.ReadAll(io.LimitReader(input, 16001))
			if err != nil {
				return err
			}
			if !utf8.Valid(data) || utf8.RuneCount(data) > 4000 {
				return fmt.Errorf("instructions must be valid UTF-8, at most 4,000 characters")
			}
			text := string(data)
			req.Instructions = &text
		}
		service, ok := getClient().(interface {
			RoomDiscord(context.Context, contract.RoomDiscordRequest) (contract.RoomDiscordResponse, error)
		})
		if !ok {
			return fmt.Errorf("Discord unavailable")
		}
		result, err := service.RoomDiscord(cmd.Context(), req)
		if err != nil {
			return err
		}
		if policyFile != "" {
			input := cmd.InOrStdin()
			if policyFile != "-" {
				f, err := os.Open(policyFile)
				if err != nil {
					return err
				}
				defer f.Close()
				input = f
			}
			data, err := io.ReadAll(io.LimitReader(input, 65537))
			if err != nil {
				return err
			}
			if len(data) > 65536 {
				return fmt.Errorf("policy exceeds 64 KB")
			}
			text := string(data)
			policyService, ok := getClient().(interface {
				DiscordPolicy(context.Context, contract.DiscordPolicyRequest) (contract.DiscordPolicyResponse, error)
			})
			if !ok {
				return fmt.Errorf("Discord unavailable")
			}
			if _, err := policyService.DiscordPolicy(cmd.Context(), contract.DiscordPolicyRequest{Room: req.Room, Server: server, Text: &text}); err != nil {
				return err
			}
			result, err = service.RoomDiscord(cmd.Context(), contract.RoomDiscordRequest{Room: req.Room})
			if err != nil {
				return err
			}
		}
		if req.Server != "" {
			fmt.Fprintln(cmd.ErrOrStderr(), "If tool availability changed, run dyna session refresh SESSION for the answering session and its ancestors that are already running. Instructions update live.")
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	cmd.Flags().StringVar(&server, "server", "", "Discord server ID")
	cmd.Flags().StringVar(&channel, "channel", "", "Optional channel ID")
	cmd.Flags().StringVar(&session, "session", "root", "Answering session")
	cmd.Flags().StringVar(&instructionsFile, "instructions-file", "", "Owner's instructions for this mapping, at most 4,000 characters")
	cmd.Flags().StringVar(&policyFile, "policy-file", "", "Strict YAML front policy for the whole server, at most 64 KB")
	cmd.Flags().BoolVar(&bots, "bots", false, "Let a channel mapping accept other bots' messages as outside text; --bots=false turns it off")
	cmd.Flags().BoolVar(&remove, "remove", false, "Unmap this server or channel")
	return cmd
}
