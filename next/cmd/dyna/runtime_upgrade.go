package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/runtime"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/spf13/cobra"
)

// deploy-trial prepares with the staged binary and verifies with the installed one.
// The ticket has no account, provider credentials or conversation contents.
func runtimeUpgradeCommand(socket *string) *cobra.Command {
	var l box.Layout
	var mode, encoded, expected string
	cmd := &cobra.Command{Use: "runtime-upgrade", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if !filepath.IsAbs(l.Data) || !filepath.IsAbs(l.HostData) || !filepath.IsAbs(*socket) {
			return errors.New("runtime upgrade paths must be absolute")
		}
		ctx := cmd.Context()
		const major = store.RuntimeMajor
		if mode == "check" {
			if _, err := os.Stat(l.Store()); errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return store.CheckRuntimeMajor(ctx, l, major)
		}
		artifact, err := runtime.ExecutableSum()
		if err != nil {
			return err
		}
		maintenance := func(action string, ticket store.RuntimeTicket) (store.RuntimeTicket, error) {
			rpc, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			return call[api.MaintenanceRequest, store.RuntimeTicket](rpc, newClient(*socket), api.RuntimeMaintenance, api.MaintenanceRequest{Mode: action, Ticket: ticket})
		}
		probe := func(p store.RuntimePreview) error {
			supervisor := providerhost.Supervisor{Layout: l}
			if err := supervisor.CheckScratch(); err != nil {
				return fmt.Errorf("runtime upgrade scratch check: %w", err)
			}
			return p.Probe(ctx, supervisor.ProbePublished)
		}
		switch mode {
		case "preflight", "preview", "fence":
			p, err := store.PreviewRuntimeUpgrade(ctx, l.Data, major)
			if err != nil {
				return err
			}
			if mode == "preview" {
				fmt.Fprintf(cmd.OutOrStdout(), "Runtime major %d → %d: %d provider generations to replace. Up to %d sessions and %d persistent agents start fresh with compacted context on their next input. %d pending wakes remain queued. Already paused: %v\n", p.Ticket.From, major, p.Providers, p.Conversations, p.Agents, p.Pending, p.Paused)
			}
			if err := p.Check(); err != nil {
				return err
			}
			if mode == "preflight" {
				if p.Ticket.From != 0 {
					return errors.New("bootstrap operator only applies to unversioned engines")
				}
				if err := p.CheckSmokeRoom(); err != nil {
					return err
				}
			}
			if mode == "fence" && p.Ticket.From == 0 && expected == "" {
				return errors.New("unversioned engine requires --bootstrap-operator for a verified pause and resume")
			}
			if expected != "" && (p.Ticket.From != 0 || expected != p.Ticket.BootstrapFingerprint()) {
				return errors.New("bootstrap operator snapshot changed")
			}
			// An unversioned engine has no native terminal fence. Check the
			// owner's in-memory holds, alongside the operator's admin exclusion.
			if p.Ticket.From == 0 && (mode == "preflight" || mode == "fence") {
				live, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				owner := newClient(*socket)
				for _, id := range p.TerminalCandidates {
					result, err := owner.SessionResponsibilities(live, contract.SessionResponsibilitiesRequest{Session: id})
					if err != nil {
						return err
					}
					for _, item := range result.Items {
						if item.Kind == contract.ResponsibilityTerminal {
							return fmt.Errorf("session %s has an open terminal", id)
						}
					}
				}
			}
			if mode != "preflight" && len(p.Busy) > 0 {
				return fmt.Errorf("runtime upgrade deferred: %v: %w", p.Busy, commandExit(75))
			}
			if mode != "fence" {
				return probe(p)
			}
			var ticket store.RuntimeTicket
			if p.Ticket.From == 0 {
				ticket, err = p.BootstrapTicket(artifact)
			} else {
				p.Ticket.Artifact = artifact
				ticket, err = maintenance("fence", p.Ticket)
			}
			if err != nil {
				return err
			}
			data, err := json.Marshal(ticket)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), base64.RawURLEncoding.EncodeToString(data))
			return nil
		case "prepare", "release", "verify":
			var ticket store.RuntimeTicket
			data, err := base64.RawURLEncoding.DecodeString(encoded)
			if err != nil || json.Unmarshal(data, &ticket) != nil || ticket.ID == "" || ticket.Artifact != artifact || ticket.To != major {
				return errors.New("invalid ticket for this runtime upgrade")
			}
			if mode == "prepare" {
				p, err := store.PreviewRuntimeUpgrade(ctx, l.Data, major)
				if err != nil {
					return err
				}
				if err := probe(p); err != nil {
					return err
				}
				return store.PrepareRuntimeUpgrade(ctx, l, ticket, engine.CompactRuntime)
			}
			if mode == "release" && ticket.From == 0 {
				return nil
			}
			if _, err := maintenance(mode, ticket); err != nil {
				return err
			}
			if mode == "verify" {
				fmt.Fprintln(cmd.OutOrStdout(), "Runtime upgrade verified")
			}
			return nil
		default:
			return errors.New("invalid runtime upgrade operation")
		}
	}}
	f := cmd.Flags()
	f.StringVar(&l.Data, "data", "", "engine store directory")
	f.StringVar(&l.HostData, "host-data", "", "host data directory")
	f.StringVar(&mode, "mode", "", "check, preflight, preview, fence, prepare, release or verify")
	f.StringVar(&expected, "expected", "", "bootstrap operator fingerprint")
	f.StringVar(&encoded, "ticket", "", "bounded maintenance ticket")
	return cmd
}
