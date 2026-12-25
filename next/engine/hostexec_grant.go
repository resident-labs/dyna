package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/hostexec"
	"slices"
	"strconv"
	"strings"
)

func (s *Service) HostexecGrant() approve.Entry {
	return approve.Entry{
		Scope: contract.ScopeAdmin,
		// The request waits for a holder above it or the owner, or for its session to close.
		NoExpiry: true,
		Holds:    s.holdsHostexecGrant,
		Class:    func(contract.OpArgs, contract.Principal) contract.Class { return contract.ClassOwner },

		// The title is the phrase after the asker's name, as for every card: "<session> asks for host access".
		// The body then says "Run any command on <host> until the session closes."
		// A single host is the target, so the web can show its name in mono.
		Card: func(ctx context.Context, args contract.OpArgs, who contract.Principal) contract.Card {
			a := args.(contract.HostexecGrantArgs)
			session, _ := s.store.Session(ctx, a.To.Session)

			var hosts []string
			warning, unknown := false, false
			records, err := s.store.Hosts(ctx)
			if err != nil {
				unknown = true
			}
			for _, name := range a.Hosts {
				if name == contract.ControlPlane || name == contract.AllHosts {
					warning = true
					break
				}
				found := false
				for _, h := range records {
					if h.Name == name {
						found = true
						if h.EngineHost == nil {
							unknown = true
						} else if *h.EngineHost {
							warning = true
						}
						break
					}
				}
				if !found {
					unknown = true
				}
			}
			for _, host := range a.Hosts {
				if host == contract.AllHosts {
					hosts = append(hosts, "every host, including the control plane")
				} else {
					hosts = append(hosts, quoteHostexec(string(host)))
				}
			}
			target := contract.Target{Kind: contract.TargetRoom, Name: string(a.Room)}
			if len(a.Hosts) == 1 && a.Hosts[0] != contract.AllHosts {
				target = contract.Target{Kind: contract.TargetHost, Name: string(a.Hosts[0])}
			}
			run := "Run"
			if who.Session != a.To.Session {
				run = "Let " + session.Name + " run"
			}
			body := fmt.Sprintf("%s any command on %s until the session closes.\nReason: %s", run, strings.Join(hosts, ", "), a.Reason)
			if warning {
				body += "\nThis host also runs the engine. This grant gives full owner power, including the model sign-ins."
			}
			if unknown {
				body += "\nA host here may hold the model sign-ins. Approve only if you trust this session with them."
			}
			return contract.Card{Title: "asks for host access", Target: target, Body: body}
		},
		Check: func(ctx context.Context, args contract.OpArgs, who contract.Principal) error {
			a := args.(contract.HostexecGrantArgs)
			for _, host := range a.Hosts {
				if host == contract.AllHosts {
					continue
				}
				if err := s.dynaHost(ctx, host); err != nil {
					return err
				}
			}
			target, err := s.store.Session(ctx, a.To.Session)
			if err != nil || target.Room != a.Room {
				return approve.ErrInvalid
			}
			tree, err := s.store.RoomTree(ctx, a.Room)
			if err != nil {
				return err
			}
			if who.Kind != contract.PrincipalOwner && who.Session != a.To.Session && !tree.CanManage(who, a.To.Session) {
				return approve.ErrForbidden
			}
			return s.store.CheckHostexecAdmission(ctx, target.ID)
		},
		Decode: func(data json.RawMessage) (contract.OpArgs, error) {
			var a contract.HostexecGrantArgs
			err := json.Unmarshal(data, &a)
			return a, err
		},
		Execute: func(ctx context.Context, op contract.OpID, args contract.OpArgs, _ contract.Principal) contract.OpResult {
			a := args.(contract.HostexecGrantArgs)
			now := s.now()
			// The grant records its deciding holder. An owner's own request has no decision.
			by := contract.Principal{Kind: contract.PrincipalOwner}
			record, err := s.store.Operation(ctx, op)
			if err != nil {
				return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
			}
			if record.Operation.Decision != nil {
				by = record.Operation.Decision.By
			}

			tree, err := s.store.RoomTree(ctx, a.Room)
			if err != nil {
				return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
			}
			var grants []contract.Grant
			for target := a.To.Session; target != "" && target != by.Session; target = tree.Parent(target) {
				holds, err := s.holdsHostexecGrant(ctx, args, target)
				if err != nil {
					return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
				}
				if holds {
					continue
				}
				grantID, err := id("grant_", now)
				if err != nil {
					return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
				}
				grants = append(grants, contract.Grant{ID: contract.GrantID(grantID), Kind: contract.GrantHostExec, Room: a.Room, To: contract.Principal{Kind: contract.PrincipalSession, Session: target}, Hosts: a.Hosts, Reason: a.Reason, By: by, Created: now})
			}
			if by.Kind == contract.PrincipalSession {
				tree, err := s.store.RoomTree(ctx, a.Room)
				if err != nil {
					return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
				}
				holds, err := s.holdsHostexecGrant(ctx, args, by.Session)
				if err != nil {
					return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
				}
				managesTarget := tree.Manages(by.Session, a.To.Session) || by == record.Operation.By && by == a.To
				managesRequester := by == record.Operation.By || tree.Manages(by.Session, record.Operation.By.Session)
				if !holds || !managesTarget || !managesRequester {
					return contract.OpResult{Cause: contract.CauseStale, Error: "stale: the deciding session no longer holds the requested hosts or authority over the requester and target"}
				}
			}
			err = s.store.CreateGrants(ctx, grants)
			if err != nil {
				return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
			}
			if len(grants) > 0 {
				return contract.OpResult{Output: string(grants[0].ID)}
			}
			return contract.OpResult{}
		},
	}
}

// dynaHost refuses a host Dyna does not have, naming the ones it has: no grant or run on another name can reach a machine.
// Per-box and pool nodes come and go, so the list leaves them out.
func (s *Service) dynaHost(ctx context.Context, name contract.HostName) error {
	if name == contract.ControlPlane {
		return nil
	}
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return err
	}
	var known []string
	for _, h := range hosts {
		if h.Name == name {
			return nil
		}
		if h.Box == "" && h.Pool == "" {
			known = append(known, string(h.Name))
		}
	}
	slices.Sort(known)
	known = append(known, string(contract.ControlPlane)+" (the engine's host)")
	return fmt.Errorf("%w: host %s is not a Dyna host. Dyna's hosts are %s. To reach another machine, ask for one of these and ssh from there, or have root add it with `dyna host add NAME --ssh user@address --agents off --ci off`", approve.ErrInvalid, quoteHostexec(string(name)), strings.Join(known, ", "))
}

func quoteHostexec(value string) string {
	if value == "" {
		return strconv.Quote(value)
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("_./:=@%+-", c)) {
			return strconv.Quote(value)
		}
	}
	return value
}

func (s *Service) holdsHostexecGrant(ctx context.Context, args contract.OpArgs, session contract.SessionID) (bool, error) {
	a := args.(contract.HostexecGrantArgs)
	grants, err := s.store.ListActiveGrants(ctx, a.Room, contract.Principal{Kind: contract.PrincipalSession, Session: session}, s.now())
	if err != nil {
		return false, err
	}
	for _, host := range a.Hosts {
		if _, err := hostexec.Match(grants, host, s.now()); err != nil {
			return false, nil
		}
	}
	return true, nil
}
