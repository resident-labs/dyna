package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

type commandExit int

func (e commandExit) Error() string { return fmt.Sprintf("command exited with status %d", e) }

func defaultSocket() string {
	if socket := os.Getenv("DYNA_SOCKET"); socket != "" {
		return socket
	}
	const boxSocket = "/run/dyna/engine/engine.sock"
	if _, err := os.Stat(boxSocket); err == nil {
		return boxSocket
	}
	return filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "dyna", "owner.sock")
}

func addCLI(root *cobra.Command, getClient func() client) {
	hostexec, run := hostexecCommands(getClient)
	root.AddCommand(hostexec, run)

	root.AddCommand(hostCommand(getClient))
	root.AddCommand(agyCommand(getClient))
	root.AddCommand(vibeCommand(getClient))
	root.AddCommand(poolCommand(getClient))
	root.AddCommand(serviceCommand(getClient))
	root.AddCommand(browserCommand(getClient))
	root.AddCommand(profileCommand(getClient), accountCommand(getClient), addonCommand(getClient))
	root.AddCommand(discordCommand(getClient))

	root.AddCommand(roomCommand(getClient))
	owner := &cobra.Command{Use: "owner"}
	owner.AddCommand(&cobra.Command{Use: "timezone [ZONE]", Short: "Read or set the owner's IANA time zone; empty clears it", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		req := contract.OwnerTimezoneRequest{}
		if len(args) == 1 {
			req.Zone = &args[0]
		}
		result, err := getClient().OwnerTimezone(cmd.Context(), req)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}})
	owner.AddCommand(&cobra.Command{Use: "account-room [ROOM_ID]", Short: "Read or set the one room whose root hears account notices; empty clears it, and every root hears them", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		req := contract.OwnerAccountRoomRequest{}
		if len(args) == 1 {
			room := contract.RoomID(args[0])
			req.Room = &room
		}
		result, err := getClient().OwnerAccountRoom(cmd.Context(), req)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}})
	root.AddCommand(owner)

	root.AddCommand(sessionCommand(getClient))
	root.AddCommand(postCommand(getClient), visualCommand())
	root.AddCommand(goalCommand(getClient))
	root.AddCommand(contextCommand(getClient))

	root.AddCommand(opCommand(getClient))

	root.AddCommand(connectCommand(getClient))

	root.AddCommand(deviceCommand(getClient))

	root.AddCommand(prCommand(getClient))
	root.AddCommand(issueCommand(getClient))
}

// printCall calls method and prints its answer as JSON.
func printCall[R, Q any](cmd *cobra.Command, c *socketClient, method contract.Method, input Q) error {
	result, err := call[Q, R](cmd.Context(), c, method, input)
	if err != nil {
		return err
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
}

// stdinPiped reports whether cmd's stdin is a non-TTY stream (pipe, file, or test buffer).
func stdinPiped(cmd *cobra.Command) bool {
	in := cmd.InOrStdin()
	if in == nil {
		return false
	}
	file, ok := in.(*os.File)
	if !ok {
		return true
	}
	info, err := file.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice == 0
}

// readArgOrStdin returns args[index] if given (reading stdin when it is "-"), or reads stdin when omitted and piped.
func readArgOrStdin(cmd *cobra.Command, args []string, index int) (string, bool, error) {
	if len(args) > index {
		if args[index] != "-" {
			return args[index], true, nil
		}
		raw, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return "", false, err
		}
		return strings.TrimSuffix(string(raw), "\n"), true, nil
	}
	if !stdinPiped(cmd) {
		return "", false, nil
	}
	raw, err := io.ReadAll(cmd.InOrStdin())
	if err != nil {
		return "", false, err
	}
	return strings.TrimSuffix(string(raw), "\n"), true, nil
}

// readFileOrStdin reads a file path, or stdin when path is "-".
func readFileOrStdin(cmd *cobra.Command, path string) (string, error) {
	if path == "-" {
		raw, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// parseHomeFlag parses --home as "feed", "dm", "dm:<session>", or a JSON Conversation object.
func parseHomeFlag(value string) (contract.Conversation, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return contract.Conversation{}, nil
	}
	if strings.HasPrefix(value, "{") {
		var conv contract.Conversation
		dec := json.NewDecoder(strings.NewReader(value))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&conv); err != nil {
			return contract.Conversation{}, fmt.Errorf("invalid --home JSON: %w", err)
		}
		return conv, nil
	}
	switch {
	case value == string(contract.ConversationFeed):
		return contract.Conversation{Kind: contract.ConversationFeed}, nil
	case value == string(contract.ConversationDM):
		return contract.Conversation{Kind: contract.ConversationDM}, nil
	case strings.HasPrefix(value, "dm:"):
		session := strings.TrimPrefix(value, "dm:")
		if session == "" {
			return contract.Conversation{}, fmt.Errorf("invalid --home %q: session ID is empty", value)
		}
		return contract.Conversation{Kind: contract.ConversationDM, Session: contract.SessionID(session)}, nil
	default:
		return contract.Conversation{}, fmt.Errorf("--home accepts feed, dm, dm:<session>, or JSON {\"kind\":\"dm\"}; got %q", value)
	}
}

// resolveOptionalRoom returns a room from either the positional arg or --room flag (refusing conflicting values).
func resolveOptionalRoom(args []string, flag string) (contract.RoomID, error) {
	if len(args) > 0 && flag != "" && args[0] != flag {
		return "", fmt.Errorf("room given both positionally (%q) and with --room (%q)", args[0], flag)
	}
	if len(args) > 0 {
		return contract.RoomID(args[0]), nil
	}
	return contract.RoomID(flag), nil
}
