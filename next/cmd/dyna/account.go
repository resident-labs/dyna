package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func accountCommand(get func() client) *cobra.Command {
	root := &cobra.Command{Use: "account", Short: "Model accounts (owner only)"}
	var runtimes bool
	list := &cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		r, err := get().AccountsList(cmd.Context(), contract.AccountsListRequest{})
		if err != nil {
			return err
		}
		if runtimes {
			out := cmd.OutOrStdout()
			if len(r.Activations) == 0 {
				fmt.Fprintln(out, "No provider activations recorded.")
			}
			for _, a := range r.Activations {
				fmt.Fprintf(out, "%s\t%s", a.Provider, a.State)
				if a.Account != "" {
					fmt.Fprintf(out, "\tpublished=%s", a.Account)
				}
				if a.Target != "" {
					fmt.Fprintf(out, "\ttarget=%s", a.Target)
				}
				if a.Detail != "" {
					fmt.Fprintf(out, "\t%s", a.Detail)
				}
				fmt.Fprintln(out)
			}
			return nil
		}
		for _, a := range r.Accounts {
			rooms, prefer := "all", "none"
			if len(a.Rooms) > 0 {
				names := make([]string, len(a.Rooms))
				for i, r := range a.Rooms {
					names[i] = string(r)
				}
				rooms = strings.Join(names, ",")
			}
			if len(a.Preferred) > 0 {
				names := make([]string, len(a.Preferred))
				for i, r := range a.Preferred {
					names[i] = string(r)
				}
				prefer = strings.Join(names, ",")
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\trooms=%s\tprefer=%s\n", a.ID, a.Label, a.Provider, rooms, prefer)
		}
		return nil
	}}
	list.Flags().BoolVar(&runtimes, "runtimes", false, "show recorded provider activations, switch targets, holds and host-command-only denials instead of account preferences (not a health check)")
	root.AddCommand(list, &cobra.Command{Use: "quota", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		r, err := get().AccountsQuota(cmd.Context(), contract.AccountsQuotaRequest{})
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(r)
	}})
	var rooms, prefer string
	limit := &cobra.Command{Use: "limit ACCOUNT [--rooms ROOM,…|all] [--prefer ROOM,…|none]", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !cmd.Flags().Changed("rooms") && !cmd.Flags().Changed("prefer") {
			return fmt.Errorf("give --rooms or --prefer\n%s", cmd.UsageString())
		}
		a, err := findAccount(cmd, get(), args[0])
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("rooms") {
			a.Rooms = nil
			if rooms != "all" {
				for _, r := range strings.Split(rooms, ",") {
					a.Rooms = append(a.Rooms, contract.RoomID(r))
				}
			}
		}
		if cmd.Flags().Changed("prefer") {
			a.Preferred = nil
			if prefer != "none" {
				for _, r := range strings.Split(prefer, ",") {
					a.Preferred = append(a.Preferred, contract.RoomID(r))
				}
			}
		}
		_, err = get().AccountsSetLimits(cmd.Context(), contract.AccountsSetLimitsRequest{AccountID: a.ID, Rooms: a.Rooms, Preferred: a.Preferred})
		return err
	}}
	limit.Flags().StringVar(&rooms, "rooms", "", "rooms served, or all")
	limit.Flags().StringVar(&prefer, "prefer", "", "rooms that prefer this account, or none")
	root.AddCommand(limit)
	var confirm, whenIdle bool
	activate := &cobra.Command{Use: "activate ACCOUNT [--confirm [--when-idle]]", Short: "Make an account the one its provider serves every room with", Long: "Without --confirm, lists the open sessions the provider serves and what would hold each, and changes nothing. With --confirm the provider admits no new work, lets running work settle for up to 5 minutes, ends what is left, stops the old account's runtime, starts the new one and only then serves with it. A step that fails holds the provider, which serves nothing until the same switch is run again.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		a, err := findAccount(cmd, get(), args[0])
		if err != nil {
			return err
		}
		r, err := get().AccountsActivate(cmd.Context(), contract.AccountsActivateRequest{Account: a.ID, Confirm: confirm, WhenIdle: whenIdle})
		for _, session := range r.Sessions {
			hold := "serves"
			if session.Hold != "" {
				hold = "held: " + string(session.Hold)
			}
			if len(session.Workflows) > 0 {
				hold += fmt.Sprintf(" (workflow agents on %v)", session.Workflows)
			}
			if session.Stranded {
				hold += "; stranded: it mixes governed and legacy models, which never share a box"
			}
			if session.LegacyBox {
				hold += "; its box runs the legacy layout: this provider's work waits until the box is replaced compute-only"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", session.Room, session.Name, session.Profile, hold)
		}
		for _, model := range r.Ambiguous {
			fmt.Fprintf(cmd.OutOrStdout(), "model %s is served by another provider too; profiles must name its accountProvider, or its sessions are held\n", model)
		}
		if r.Activation != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %s %s %s\n", r.Provider, r.Activation.State, r.Activation.Account, r.Activation.Detail)
		}
		return err
	}}
	activate.Flags().BoolVar(&confirm, "confirm", false, "switch now; without it only the preview is shown")
	activate.Flags().BoolVar(&whenIdle, "when-idle", false, "with --confirm on first PiG activation only: defer new affected turns for up to five minutes; disconnect before activation to cancel")
	root.AddCommand(activate)
	for _, action := range []struct{ name, effect, done string }{
		{"refresh", "reload the runtime and resume existing conversations", "refreshed"},
		{"recreate", "discard all native conversations and start fresh", "recreated"},
	} {
		var confirm bool
		var wait time.Duration
		command := &cobra.Command{Use: action.name + " ACCOUNT_ID [GENERATION --confirm]", Short: "On an idle provider account, " + action.effect + " (owner socket only)", Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
			req := contract.AccountsRefreshRequest{Account: contract.AccountID(args[0]), Confirm: confirm, Recreate: action.name == "recreate"}
			if confirm != (len(args) == 2) {
				return fmt.Errorf("give GENERATION and --confirm together")
			}
			if cmd.Flags().Changed("wait") {
				if !confirm || wait <= 0 {
					return fmt.Errorf("--wait needs a positive duration and a confirmed generation")
				}
				req.Wait = contract.DurationOf(wait)
			}
			if confirm {
				generation, err := strconv.ParseInt(args[1], 10, 64)
				if err != nil || generation <= 0 {
					return fmt.Errorf("generation must be a positive integer")
				}
				req.Generation = generation
			}
			out, err := get().AccountsRefresh(cmd.Context(), req)
			if err != nil {
				return err
			}
			if out.Busy {
				fmt.Fprintf(cmd.OutOrStdout(), "Runtime busy. Conversation availability was not checked.\nExpired conversations start fresh. To wait for idle and refresh: dyna account refresh %s %d --confirm --wait 5m\n", out.Account, out.Generation)
				return nil
			}
			if !req.Recreate {
				fmt.Fprintf(cmd.OutOrStdout(), "Conversations already unavailable before refresh: %d\n", out.Unavailable)
			}
			if !confirm {
				fmt.Fprintf(cmd.OutOrStdout(), "To %s on this account: dyna account %s %s %d --confirm\n", action.effect, action.name, out.Account, out.Generation)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %s runtime, generation %d\n", out.Account, action.done, out.Generation)
			}
			return nil
		}}
		command.Flags().BoolVar(&confirm, "confirm", false, action.effect+" on this exact generation")
		if action.name == "refresh" {
			command.Flags().DurationVar(&wait, "wait", 0, "with --confirm: queue new work on this provider for up to this long (maximum 60m) before refresh. Disconnect to cancel the wait. Expired conversations start fresh")
		}
		root.AddCommand(command)
	}
	root.AddCommand(&cobra.Command{Use: "resume ACCOUNT", Short: "Clear a paused or limited account's cooldown and try it again", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		a, err := findAccount(cmd, get(), args[0])
		if err != nil {
			return err
		}
		_, err = get().AccountsResume(cmd.Context(), contract.AccountsResumeRequest{AccountID: a.ID})
		return err
	}})
	var discard bool
	remove := &cobra.Command{Use: "remove ACCOUNT_ID --confirm", Short: "Delete a sign-in by ID. If it is the only Vibe or Antigravity account, stop its idle runtime first.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !discard {
			return fmt.Errorf("pass --confirm to delete this sign-in")
		}
		_, err := get().AccountsRemove(cmd.Context(), contract.AccountsRemoveRequest{AccountID: contract.AccountID(args[0]), StopLast: true})
		return err
	}}
	remove.Flags().BoolVar(&discard, "confirm", false, "delete the sign-in")
	root.AddCommand(remove)
	return root
}

func findAccount(cmd *cobra.Command, c client, name string) (contract.Account, error) {
	r, err := c.AccountsList(cmd.Context(), contract.AccountsListRequest{})
	if err != nil {
		return contract.Account{}, err
	}
	var found []contract.Account
	for _, a := range r.Accounts {
		if string(a.ID) == name {
			return a, nil
		}
		if a.Label == name {
			found = append(found, a)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return contract.Account{}, fmt.Errorf("account %q matches %d labels; use an ID from account list", name, len(found))
}
func setAccountCommand(get func() client) *cobra.Command {
	return &cobra.Command{Use: "set-account SESSION ACCOUNT|auto", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		var id contract.AccountID
		if args[1] != "auto" {
			a, err := findAccount(cmd, get(), args[1])
			if err != nil {
				return err
			}
			id = a.ID
		}
		_, err := get().SessionSetAccount(cmd.Context(), contract.SessionSetAccountRequest{Session: contract.SessionID(args[0]), Account: id})
		return err
	}}
}
func addonCommand(get func() client) *cobra.Command {
	root := &cobra.Command{Use: "addon", Short: "Change an added skill, package or MCP server (owner only)"}
	var room, enabled, rootOnly string
	set := &cobra.Command{Use: "set KIND NAME [--room ROOM] [--enabled on|off] [--root-only on|off]", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		// Parse both switches before making either change.
		var en, ro *bool
		var err error
		if cmd.Flags().Changed("enabled") {
			en, err = hostSwitch("enabled", enabled)
			if err != nil {
				return err
			}
		}
		if cmd.Flags().Changed("root-only") {
			ro, err = hostSwitch("root-only", rootOnly)
			if err != nil {
				return err
			}
		}
		kind := contract.AddonKind(args[0])
		if kind != contract.AddonSkill && kind != contract.AddonPackage && kind != contract.AddonMCP {
			return fmt.Errorf("KIND must be skill, package or mcp")
		}
		if en != nil {
			_, err = get().AddonSetEnabled(cmd.Context(), contract.AddonSetEnabledRequest{Kind: kind, Name: args[1], Room: contract.RoomID(room), Enabled: *en})
			if err != nil {
				return err
			}
		}
		if ro != nil {
			_, err = get().AddonSetRootOnly(cmd.Context(), contract.AddonSetRootOnlyRequest{Kind: kind, Name: args[1], Room: contract.RoomID(room), RootOnly: *ro})
		}
		return err
	}}
	set.Flags().StringVar(&room, "room", "", "room scope; omitted means global")
	set.Flags().StringVar(&enabled, "enabled", "", "on or off")
	set.Flags().StringVar(&rootOnly, "root-only", "", "on or off")
	root.AddCommand(set)
	return root
}

func (c *socketClient) AccountsList(ctx context.Context, q contract.AccountsListRequest) (contract.AccountsListResponse, error) {
	return call[contract.AccountsListRequest, contract.AccountsListResponse](ctx, c, contract.MethodAccountsList, q)
}

func (c *socketClient) AccountsQuota(ctx context.Context, q contract.AccountsQuotaRequest) (contract.AccountsQuotaResponse, error) {
	return call[contract.AccountsQuotaRequest, contract.AccountsQuotaResponse](ctx, c, contract.MethodAccountsQuota, q)
}

func (c *socketClient) AccountsSetLimits(ctx context.Context, q contract.AccountsSetLimitsRequest) (contract.AccountsSetLimitsResponse, error) {
	return call[contract.AccountsSetLimitsRequest, contract.AccountsSetLimitsResponse](ctx, c, contract.MethodAccountsSetLimits, q)
}

func (c *socketClient) AccountsActivate(ctx context.Context, q contract.AccountsActivateRequest) (contract.AccountsActivateResponse, error) {
	return call[contract.AccountsActivateRequest, contract.AccountsActivateResponse](ctx, c, contract.MethodAccountsActivate, q)
}

func (c *socketClient) AccountsRefresh(ctx context.Context, q contract.AccountsRefreshRequest) (contract.AccountsRefreshResponse, error) {
	return call[contract.AccountsRefreshRequest, contract.AccountsRefreshResponse](ctx, c, contract.MethodAccountsRefresh, q)
}

func (c *socketClient) AccountsRemove(ctx context.Context, q contract.AccountsRemoveRequest) (contract.AccountsRemoveResponse, error) {
	return call[contract.AccountsRemoveRequest, contract.AccountsRemoveResponse](ctx, c, contract.MethodAccountsRemove, q)
}

func (c *socketClient) AccountsResume(ctx context.Context, q contract.AccountsResumeRequest) (contract.AccountsResumeResponse, error) {
	return call[contract.AccountsResumeRequest, contract.AccountsResumeResponse](ctx, c, contract.MethodAccountsResume, q)
}

func (c *socketClient) SessionSetAccount(ctx context.Context, q contract.SessionSetAccountRequest) (contract.SessionSetAccountResponse, error) {
	return call[contract.SessionSetAccountRequest, contract.SessionSetAccountResponse](ctx, c, contract.MethodSessionSetAccount, q)
}

func (c *socketClient) AddonSetEnabled(ctx context.Context, q contract.AddonSetEnabledRequest) (contract.AddonSetEnabledResponse, error) {
	return call[contract.AddonSetEnabledRequest, contract.AddonSetEnabledResponse](ctx, c, contract.MethodAddonSetEnabled, q)
}

func (c *socketClient) AddonSetRootOnly(ctx context.Context, q contract.AddonSetRootOnlyRequest) (contract.AddonSetRootOnlyResponse, error) {
	return call[contract.AddonSetRootOnlyRequest, contract.AddonSetRootOnlyResponse](ctx, c, contract.MethodAddonSetRootOnly, q)
}
