package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/box"
	boxhostexec "github.com/resident-labs/dyna/box/hostexec"

	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/addons"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/store"
)

// Addons is the store of skills, packages and MCP servers, which hosts mirror beside instructions.
func (s *Service) Addons() *addons.Files { return s.addons }

// addonTarget is where a change lands. ask is the session's room when the change must wait for the owner.
type addonTarget struct {
	room contract.RoomID
	by   string
	ask  contract.RoomID
}

// targetOf applies the one rule: a session changes its own room, and its global changes wait for the owner.
func (s *Service) targetOf(ctx context.Context, caller contract.Principal, room contract.RoomID, global bool) (addonTarget, *contract.Error) {
	switch caller.Kind {
	case contract.PrincipalOwner:
		if global == (room != "") {
			return addonTarget{}, invalid("give a room, or global for every room")
		}
		if !global {
			if err := s.store.RoomExists(ctx, room); err != nil {
				return addonTarget{}, failure(err)
			}
		}
		return addonTarget{room: room, by: "owner"}, nil
	case contract.PrincipalSession:
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return addonTarget{}, failure(err)
		}
		if room != "" && room != session.Room {
			return addonTarget{}, forbidden()
		}
		if global {
			return addonTarget{by: session.Name, ask: session.Room}, nil
		}
		return addonTarget{room: session.Room, by: session.Name}, nil
	}
	return addonTarget{}, forbidden()
}

// addonChange makes a change now, or asks the owner.
func (s *Service) addonChange(ctx context.Context, caller contract.Principal, target addonTarget, change contract.AddonGlobalArgs, archive []byte) (contract.AddonChangeResponse, *contract.Error) {
	if target.ask != "" {
		op, err := s.approvals.Submit(ctx, caller, contract.Operation{Room: target.ask, Kind: change.OpKind(), Args: change})
		if err != nil {
			return contract.AddonChangeResponse{}, failure(err)
		}
		return contract.AddonChangeResponse{Operation: op.ID}, nil
	}
	item, err := s.applyAddon(ctx, target, change, archive)
	if err != nil {
		if errors.Is(err, addons.ErrMissing) {
			return contract.AddonChangeResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("no %s named %s", change.Kind, change.Name)}
		}
		return contract.AddonChangeResponse{}, failure(err)
	}
	return contract.AddonChangeResponse{Item: item}, nil
}

func (s *Service) applyAddon(ctx context.Context, target addonTarget, change contract.AddonGlobalArgs, archive []byte) (*contract.Addon, error) {
	at := s.now()
	item := contract.Addon{Kind: change.Kind, Name: change.Name, Room: target.room, By: target.by, At: &at, Description: change.Description, RootOnly: change.RootOnly, Source: change.Source, Hosts: change.Hosts, URL: change.URL, Command: change.Command, Args: change.Args}
	if item.Kind == contract.AddonMCP && !change.Remove {
		item.Binding = rand.Text()
	}
	apply := func() error {
		switch {
		case change.Remove:
			return s.addons.Remove(target.room, change.Kind, change.Name)
		case change.Kind == contract.AddonSkill:
			return s.addons.SaveSkill(target.room, item, archive)
		}
		return s.addons.Put(target.room, item)
	}
	if err := s.writeAddons(ctx, target.room, apply); err != nil {
		return nil, err
	}
	if change.Remove {
		return nil, nil
	}
	return &item, nil
}

func (s *Service) publishAddons(ctx context.Context) {
	if s.publishInstructions != nil {
		s.publishInstructions(context.WithoutCancel(ctx))
	}
}

// NotifyMCPRefresh wakes every connected compute box to refresh its local room MCP servers and /box/mcp catalog.
func (s *Service) NotifyMCPRefresh(version uint64) {
	s.live.NotifyMCPRefresh(version)
}

// liveMCPGrants resolves the live authorized MCP servers for a caller in room using the single
// shared EffectiveMCP bundle precedence for the box's audience (boxRoot), then filters out
// root-only servers when the caller itself does not hold root authority (workflow agents, /box/mcp).
func (s *Service) liveMCPGrants(room contract.RoomID, boxRoot, allowRootOnly bool) (map[string]contract.Addon, error) {
	effective, err := s.addons.EffectiveMCP(room, boxRoot)
	if err != nil {
		return nil, err
	}
	if allowRootOnly {
		return effective, nil
	}
	allowed := make(map[string]contract.Addon, len(effective))
	for name, item := range effective {
		if item.RootOnly {
			continue
		}
		allowed[name] = item
	}
	return allowed, nil
}

func redactURI(uri string) string {
	if i := strings.IndexAny(uri, "?#"); i >= 0 {
		return uri[:i]
	}
	return uri
}

// MCPAuthorize authorizes and audits one box-local MCP operation (invoke, read, or catalog)
// against live session, turn/call or workflow-agent state, current box workspace, live addon
// grants, and durable binding identity. Never infers grants from caller flags.
func (s *Service) MCPAuthorize(ctx context.Context, caller contract.Principal, req contract.MCPAuthorizeRequest) (contract.MCPAuthorizeResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.MCPAuthorizeResponse{}, forbidden()
	}
	switch req.Action {
	case "invoke", "read", "catalog":
	default:
		return contract.MCPAuthorizeResponse{}, invalid("mcp.authorize action must be invoke, read, or catalog")
	}
	if req.Workspace == "" {
		return contract.MCPAuthorizeResponse{}, invalid("workspace is required")
	}
	session, ok, err := s.store.CheckSessionWorkspace(ctx, caller.Session, req.Workspace)
	if err != nil {
		return contract.MCPAuthorizeResponse{}, failure(err)
	}
	if !ok {
		slog.Warn("mcp denied", "reason", "stale_workspace", "session", caller.Session, "workspace", req.Workspace, "action", req.Action, "server", req.Server)
		return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrStale, Message: "box workspace is no longer current"}
	}

	allowRootOnly := false
	switch {
	case req.Agent != "":
		readOnly, running, err := s.store.CheckMCPAgent(ctx, caller.Session, req.Agent, req.Workspace)
		if err != nil {
			return contract.MCPAuthorizeResponse{}, failure(err)
		}
		if !running {
			slog.Warn("mcp denied", "reason", "agent_not_running", "session", caller.Session, "room", session.Room, "agent", req.Agent, "action", req.Action, "server", req.Server)
			return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "workflow agent is no longer active"}
		}
		if readOnly {
			slog.Warn("mcp denied", "reason", "agent_read_only", "session", caller.Session, "room", session.Room, "agent", req.Agent, "action", req.Action, "server", req.Server)
			return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "read-only workflow agents cannot access MCP servers"}
		}
		allowRootOnly = false
	case req.SharedOnly:
		if req.Action != "read" {
			return contract.MCPAuthorizeResponse{}, forbidden()
		}
		allowRootOnly = false
	default:
		if req.Turn == "" || req.ToolCallID == "" || session.Turn == "" || session.Turn != req.Turn {
			slog.Warn("mcp denied", "reason", "stale_turn", "session", caller.Session, "room", session.Room, "turn", req.Turn, "activeTurn", session.Turn, "call", req.ToolCallID, "action", req.Action, "server", req.Server)
			return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrStale, Message: "MCP call is not bound to the session's active turn"}
		}
		allowRootOnly = session.Root
	}

	grants, err := s.liveMCPGrants(session.Room, session.Root, allowRootOnly)
	if err != nil {
		return contract.MCPAuthorizeResponse{}, failure(err)
	}
	if req.Action == "catalog" {
		allowed := make(map[string]string, len(grants))
		for name, item := range grants {
			if req.Server != "" && name != req.Server {
				continue
			}
			allowed[name] = item.Binding
		}
		if req.Server != "" && len(allowed) == 0 {
			slog.Warn("mcp denied", "reason", "not_granted", "session", caller.Session, "room", session.Room, "turn", req.Turn, "call", req.ToolCallID, "agent", req.Agent, "action", req.Action, "server", req.Server)
			return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: fmt.Sprintf("MCP server %s is not authorized in this scope", req.Server)}
		}
		slog.Info("mcp authorized", "session", caller.Session, "room", session.Room, "turn", req.Turn, "call", req.ToolCallID, "agent", req.Agent, "action", req.Action, "server", req.Server, "count", len(allowed))
		return contract.MCPAuthorizeResponse{Allowed: true, AllowedServers: allowed}, nil
	}
	if req.Server == "" {
		return contract.MCPAuthorizeResponse{}, invalid("server is required")
	}
	safeURI := redactURI(req.URI)
	grant, found := grants[req.Server]
	if !found {
		slog.Warn("mcp denied", "reason", "not_granted", "session", caller.Session, "room", session.Room, "turn", req.Turn, "call", req.ToolCallID, "agent", req.Agent, "action", req.Action, "server", req.Server, "tool", req.Tool, "uri", safeURI)
		return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: fmt.Sprintf("MCP server %s is not authorized in this scope", req.Server)}
	}
	if req.Binding != "" && req.Binding != grant.Binding {
		slog.Warn("mcp denied", "reason", "stale_binding", "session", caller.Session, "room", session.Room, "turn", req.Turn, "call", req.ToolCallID, "agent", req.Agent, "action", req.Action, "server", req.Server, "gotBinding", req.Binding, "wantBinding", grant.Binding)
		return contract.MCPAuthorizeResponse{}, &contract.Error{Code: contract.ErrStale, Message: fmt.Sprintf("MCP server %s binding is stale; wait for refresh", req.Server)}
	}
	slog.Info("mcp authorized", "session", caller.Session, "room", session.Room, "turn", req.Turn, "call", req.ToolCallID, "agent", req.Agent, "action", req.Action, "server", req.Server, "tool", req.Tool, "uri", safeURI, "binding", grant.Binding, "rootOnly", grant.RootOnly)
	return contract.MCPAuthorizeResponse{Allowed: true, RootOnly: grant.RootOnly, Binding: grant.Binding}, nil
}

// PackageAdd pins the source before anything else, so the owner approves what every box will get.
func (s *Service) PackageAdd(ctx context.Context, caller contract.Principal, req contract.PackageAddRequest) (contract.AddonChangeResponse, *contract.Error) {
	target, problem := s.targetOf(ctx, caller, req.Room, req.Global)
	if problem != nil {
		return contract.AddonChangeResponse{}, problem
	}
	name, source, err := s.addonSources.Resolve(ctx, req.Source)
	if err != nil {
		return contract.AddonChangeResponse{}, invalid(err.Error())
	}
	return s.addonChange(ctx, caller, target, contract.AddonGlobalArgs{Kind: contract.AddonPackage, Name: name, Source: source, RootOnly: req.RootOnly}, nil)
}

// runtimeMCP is the room MCP servers a runtime conversation may call, the same for every harness: the enabled global and room
// servers for the session's own conversation, with the root-only ones in a root session's, and the shared ones for a workflow
// agent that writes. Any other role gets none. current is the checked binding, whose role is the one that counts.
func (s *Service) runtimeMCPGrants(session store.Session, current store.Conversation) (map[string]contract.Addon, error) {
	if current.ToolPolicy != "dyna-v1" && current.ToolPolicy != "workflow" {
		return nil, nil
	}
	allowRootOnly := session.Root && current.ToolPolicy == "dyna-v1"
	return s.liveMCPGrants(session.Room, session.Root, allowRootOnly)
}

func (s *Service) runtimeMCP(session store.Session, current store.Conversation) ([]string, error) {
	grants, err := s.runtimeMCPGrants(session, current)
	if err != nil || len(grants) == 0 {
		return nil, err
	}
	names := make([]string, 0, len(grants))
	for name := range grants {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

func checkMCP(name, link, command string, args []string) *contract.Error {
	if err := contract.ValidateMCPName(name); err != nil {
		return invalid(err.Error())
	}
	switch {
	case name == "dyna" || name == "sandbox":
		return invalid(name + " is a server Dyna gives every harness")
	case (link == "") == (command == ""):
		return invalid("give a url or a command")
	case link != "" && len(args) > 0:
		return invalid("args go with a command, not a url")
	}
	if link != "" {
		if parsed, err := url.Parse(link); err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return invalid("an MCP server url is http or https")
		}
	}
	return nil
}

func (s *Service) MCPAdd(ctx context.Context, caller contract.Principal, req contract.MCPAddRequest) (contract.AddonChangeResponse, *contract.Error) {
	target, problem := s.targetOf(ctx, caller, req.Room, req.Global)
	if problem != nil {
		return contract.AddonChangeResponse{}, problem
	}
	if problem := checkMCP(req.Name, req.URL, req.Command, req.Args); problem != nil {
		return contract.AddonChangeResponse{}, problem
	}
	return s.addonChange(ctx, caller, target, contract.AddonGlobalArgs{Kind: contract.AddonMCP, Name: req.Name, URL: req.URL, Command: req.Command, Args: req.Args, RootOnly: req.RootOnly}, nil)
}

// SkillSave reads the skill now. A global save from a session keeps the archive among its room's files until the owner decides.
func (s *Service) SkillSave(ctx context.Context, caller contract.Principal, req contract.SkillSaveRequest) (contract.AddonChangeResponse, *contract.Error) {
	target, problem := s.targetOf(ctx, caller, req.Room, req.Global)
	if problem != nil {
		return contract.AddonChangeResponse{}, problem
	}
	if req.Host != "" {
		if caller.Kind != contract.PrincipalOwner {
			return contract.AddonChangeResponse{}, forbidden()
		}
		if req.URL != "" || len(req.Archive) > 0 || req.Path == "" {
			return contract.AddonChangeResponse{}, invalid("give a host and path, or a folder, or a link")
		}
	} else if (req.URL == "") == (len(req.Archive) == 0) {
		return contract.AddonChangeResponse{}, invalid("give a folder or a link")
	}
	hosts, problem := s.registeredHosts(ctx, req.Hosts)
	if problem != nil {
		return contract.AddonChangeResponse{}, problem
	}
	archive := req.Archive
	if req.Host != "" {
		if archive, problem = s.hostSkill(ctx, req.Host, req.Path); problem != nil {
			return contract.AddonChangeResponse{}, problem
		}
	}
	if req.URL != "" {
		var err error
		if archive, err = s.addonSources.Skill(ctx, req.URL); err != nil {
			return contract.AddonChangeResponse{}, invalid(err.Error())
		}
	}
	meta, err := skills.Inspect(archive)
	if err != nil {
		return contract.AddonChangeResponse{}, invalid(err.Error())
	}
	if skills.IsBuiltIn(meta.Name) {
		return contract.AddonChangeResponse{}, invalid(meta.Name + " is a built-in skill; pick another name")
	}
	change := contract.AddonGlobalArgs{Kind: contract.AddonSkill, Name: meta.Name, Description: meta.Description, Source: req.URL, Hosts: hosts, RootOnly: req.RootOnly}
	if target.ask != "" {
		if change.Bundle, _, err = s.saveFile(ctx, target.ask, bytes.NewReader(archive), 25<<20); err != nil {
			return contract.AddonChangeResponse{}, failure(err)
		}
	}
	return s.addonChange(ctx, caller, target, change, archive)
}

func (s *Service) addonRemove(ctx context.Context, caller contract.Principal, kind contract.AddonKind, req contract.AddonRemoveRequest) (contract.AddonChangeResponse, *contract.Error) {
	target, problem := s.targetOf(ctx, caller, req.Room, req.Global)
	if problem != nil {
		return contract.AddonChangeResponse{}, problem
	}
	// Asking the owner about something that is not there would only cost a card.
	found, err := s.addons.Has(target.room, kind, req.Name)
	if err != nil {
		return contract.AddonChangeResponse{}, failure(err)
	}
	if !found {
		return contract.AddonChangeResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("no %s named %s", kind, req.Name)}
	}
	return s.addonChange(ctx, caller, target, contract.AddonGlobalArgs{Remove: true, Kind: kind, Name: req.Name}, nil)
}

func (s *Service) PackageRemove(ctx context.Context, caller contract.Principal, req contract.AddonRemoveRequest) (contract.AddonChangeResponse, *contract.Error) {
	return s.addonRemove(ctx, caller, contract.AddonPackage, req)
}

func (s *Service) SkillRemove(ctx context.Context, caller contract.Principal, req contract.AddonRemoveRequest) (contract.AddonChangeResponse, *contract.Error) {
	return s.addonRemove(ctx, caller, contract.AddonSkill, req)
}

func (s *Service) MCPRemove(ctx context.Context, caller contract.Principal, req contract.AddonRemoveRequest) (contract.AddonChangeResponse, *contract.Error) {
	return s.addonRemove(ctx, caller, contract.AddonMCP, req)
}

// addonList gathers the scopes a caller can see, built-ins first, then global, then rooms. An empty kind means all three.
func (s *Service) addonList(ctx context.Context, caller contract.Principal, kind contract.AddonKind, room contract.RoomID) (contract.AddonListResponse, *contract.Error) {
	rooms := []contract.RoomID{room}
	hideRootOnly := false
	switch {
	case caller.Kind == contract.PrincipalSession:
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return contract.AddonListResponse{}, failure(err)
		}
		if room != "" && room != session.Room {
			return contract.AddonListResponse{}, forbidden()
		}
		rooms[0] = session.Room
		hideRootOnly = !session.Root
	case room == "":
		var err error
		if rooms, err = s.store.OpenRooms(ctx); err != nil {
			return contract.AddonListResponse{}, failure(err)
		}
	default:
		if err := s.store.RoomExists(ctx, room); err != nil {
			return contract.AddonListResponse{}, failure(err)
		}
	}
	items := skills.BuiltIn()
	for _, scope := range append([]contract.RoomID{""}, rooms...) {
		held, err := s.addons.List(scope)
		if err != nil {
			return contract.AddonListResponse{}, failure(err)
		}
		items = append(items, held...)
	}
	out := contract.AddonListResponse{Items: []contract.Addon{}}
	for _, item := range items {
		if (kind == "" || item.Kind == kind) && !(hideRootOnly && item.RootOnly) {
			out.Items = append(out.Items, item)
		}
	}
	return out, nil
}

func (s *Service) AddonList(ctx context.Context, caller contract.Principal, req contract.AddonListRequest) (contract.AddonListResponse, *contract.Error) {
	return s.addonList(ctx, caller, "", req.Room)
}

func (s *Service) PackageList(ctx context.Context, caller contract.Principal, req contract.AddonListRequest) (contract.AddonListResponse, *contract.Error) {
	return s.addonList(ctx, caller, contract.AddonPackage, req.Room)
}

func (s *Service) SkillList(ctx context.Context, caller contract.Principal, req contract.AddonListRequest) (contract.AddonListResponse, *contract.Error) {
	return s.addonList(ctx, caller, contract.AddonSkill, req.Room)
}

func (s *Service) MCPList(ctx context.Context, caller contract.Principal, req contract.AddonListRequest) (contract.AddonListResponse, *contract.Error) {
	return s.addonList(ctx, caller, contract.AddonMCP, req.Room)
}

// AddonSetEnabled is the owner's: the method table lets nobody else call it.
func (s *Service) AddonSetEnabled(ctx context.Context, _ contract.Principal, req contract.AddonSetEnabledRequest) (contract.AddonSetEnabledResponse, *contract.Error) {
	return contract.AddonSetEnabledResponse{}, s.addonSet(ctx, req.Room, func() error { return s.addons.SetEnabled(req.Room, req.Kind, req.Name, req.Enabled) }, fmt.Sprintf("no %s named %s", req.Kind, req.Name))
}

// AddonSetRootOnly is the owner's, like AddonSetEnabled.
func (s *Service) AddonSetRootOnly(ctx context.Context, _ contract.Principal, req contract.AddonSetRootOnlyRequest) (contract.AddonSetRootOnlyResponse, *contract.Error) {
	return contract.AddonSetRootOnlyResponse{}, s.addonSet(ctx, req.Room, func() error { return s.addons.SetRootOnly(req.Room, req.Kind, req.Name, req.RootOnly) }, fmt.Sprintf("no %s named %s", req.Kind, req.Name))
}

// AddonSetHosts is the owner's, like AddonSetRootOnly: it changes a skill's run-on hosts and leaves its files.
func (s *Service) AddonSetHosts(ctx context.Context, _ contract.Principal, req contract.AddonSetHostsRequest) (contract.AddonSetHostsResponse, *contract.Error) {
	hosts, problem := s.registeredHosts(ctx, req.Hosts)
	if problem != nil {
		return contract.AddonSetHostsResponse{}, problem
	}
	return contract.AddonSetHostsResponse{}, s.addonSet(ctx, req.Room, func() error { return s.addons.SetHosts(req.Room, req.Name, hosts) }, "no skill named "+req.Name)
}

// addonSet makes an owner's change with writeAddons. missing is the answer when the add-on does not exist.
func (s *Service) addonSet(ctx context.Context, room contract.RoomID, apply func() error, missing string) *contract.Error {
	err := s.writeAddons(ctx, room, apply)
	if errors.Is(err, addons.ErrMissing) {
		return &contract.Error{Code: contract.ErrNotFound, Message: missing}
	}
	if err != nil {
		return failure(err)
	}
	return nil
}

// writeAddons applies a change to one room's add-ons, or to the global ones with no room, and publishes the result. It
// wakes the sessions with work waiting, since one that Pi packages held may now start.
func (s *Service) writeAddons(ctx context.Context, room contract.RoomID, apply func() error) error {
	var err error
	if room == "" {
		err = apply()
	} else {
		err = s.roomWrite(ctx, room, apply)
	}
	if err != nil {
		return err
	}
	s.publishAddons(ctx)
	if err := s.store.WakeWaitingSessions(ctx); err != nil {
		log.Printf("add-ons: wake the sessions waiting for them: %v", err)
	}
	return nil
}

// registeredHosts checks a skill's run-on hosts once, where they arrive: each must be registered, and a name given twice counts once.
func (s *Service) registeredHosts(ctx context.Context, names []contract.HostName) ([]contract.HostName, *contract.Error) {
	if len(names) == 0 {
		return nil, nil
	}
	known, err := s.store.Hosts(ctx)
	if err != nil {
		return nil, failure(err)
	}
	var hosts []contract.HostName
	for _, name := range names {
		if !slices.ContainsFunc(known, func(h box.Host) bool { return h.Name == name }) {
			return nil, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("no host named %s", name)}
		}
		if !slices.Contains(hosts, name) {
			hosts = append(hosts, name)
		}
	}
	return hosts, nil
}

// AddonGlobal registers a session's global change. A skill's folder stays out of the operation's record, among the room's files.
func (s *Service) AddonGlobal() approve.Entry {
	return approve.Entry{
		Scope:        contract.ScopeAdmin,
		RootApproves: contract.RootApprovesAddons,
		Class:        func(contract.OpArgs, contract.Principal) contract.Class { return contract.ClassOwner },
		Card: func(_ context.Context, args contract.OpArgs, _ contract.Principal) contract.Card {
			input := args.(contract.AddonGlobalArgs)
			kind := map[contract.AddonKind]string{contract.AddonSkill: "a skill", contract.AddonPackage: "a Pi package", contract.AddonMCP: "an MCP server"}[input.Kind]
			if input.Remove {
				return contract.Card{Title: "asks to remove " + kind + " from every room", Body: input.Name}
			}
			detail := []string{input.Name}
			for _, part := range append([]string{input.Source, input.Description, input.URL, input.Command}, input.Args...) {
				if part != "" {
					detail = append(detail, part)
				}
			}
			if input.RootOnly {
				detail = append(detail, "root sessions only")
			}
			return contract.Card{Title: "asks to add " + kind + " for every room", Body: strings.Join(detail, "\n"), RootOnly: input.RootOnly}
		},
		Check: func(ctx context.Context, args contract.OpArgs, _ contract.Principal) error {
			input := args.(contract.AddonGlobalArgs)
			if input.Remove {
				found, err := s.addons.Has("", input.Kind, input.Name)
				if err == nil && !found {
					err = fmt.Errorf("%w: no %s named %s", approve.ErrInvalid, input.Kind, input.Name)
				}
				return err
			}
			switch input.Kind {
			case contract.AddonPackage:
				// Resolving a pinned source needs no network, and it must give the same thing back.
				name, source, err := s.addonSources.Resolve(ctx, input.Source)
				if err != nil || name != input.Name || source != input.Source {
					return approve.ErrInvalid
				}
			case contract.AddonSkill:
				if !validHash(input.Bundle) {
					return approve.ErrInvalid
				}
			case contract.AddonMCP:
				if problem := checkMCP(input.Name, input.URL, input.Command, input.Args); problem != nil {
					return fmt.Errorf("%w: %s", approve.ErrInvalid, problem.Message)
				}
			default:
				return approve.ErrInvalid
			}
			return nil
		},
		Decode: func(data json.RawMessage) (contract.OpArgs, error) {
			var input contract.AddonGlobalArgs
			err := json.Unmarshal(data, &input)
			return input, err
		},
		Execute: func(ctx context.Context, _ contract.OpID, args contract.OpArgs, who contract.Principal) contract.OpResult {
			input := args.(contract.AddonGlobalArgs)
			session, err := s.store.Session(ctx, who.Session)
			if err != nil {
				return contract.OpResult{Cause: contract.CauseInternal, Error: "the session that asked is gone"}
			}
			var archive []byte
			if input.Bundle != "" {
				if archive, err = os.ReadFile(s.layout.File(session.Room, input.Bundle)); err != nil {
					return contract.OpResult{Cause: contract.CauseInternal, Error: "the skill's folder is gone: " + err.Error()}
				}
				// The archive names the skill. The operation's own name only described it.
				meta, err := skills.Inspect(archive)
				if err != nil {
					return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
				}
				if skills.IsBuiltIn(meta.Name) {
					return contract.OpResult{Cause: contract.CauseInternal, Error: meta.Name + " is a built-in skill"}
				}
				input.Name, input.Description = meta.Name, meta.Description
			}
			if _, err := s.applyAddon(ctx, addonTarget{by: session.Name}, input, archive); err != nil {
				return contract.OpResult{Cause: contract.CauseInternal, Error: err.Error()}
			}
			return contract.OpResult{Output: input.Name + " reaches each session at its next box start."}
		},
	}
}

// BoxNotice records what a box could not set up. It waits for the session's next turn, because a failed add-on is worth
// knowing but not worth a model call by itself, and a session that keeps failing must not keep waking anybody.
func (s *Service) BoxNotice(ctx context.Context, caller contract.Principal, req contract.BoxNoticeRequest) (contract.BoxNoticeResponse, *contract.Error) {
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		return contract.BoxNoticeResponse{}, failure(err)
	}
	text := req.Text
	if len(text) > 4096 {
		text = strings.ToValidUTF8(text[:4096], "")
	}
	event, err := s.engineEvent(session.Room, contract.SessionNotice{Session: session.ID, Text: text})
	if err != nil {
		return contract.BoxNoticeResponse{}, failure(err)
	}
	if err := s.store.SendSessionNotice(ctx, event, session.ID); err != nil {
		return contract.BoxNoticeResponse{}, failure(err)
	}
	return contract.BoxNoticeResponse{}, nil
}

// hostSkill copies a skill's folder from a host over SSH as the archive a save takes, SKILL.md at its top.
func (s *Service) hostSkill(ctx context.Context, host contract.HostName, path string) ([]byte, *contract.Error) {
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return nil, failure(err)
	}
	if !slices.ContainsFunc(hosts, func(h box.Host) bool { return h.Name == host && h.State == box.HostReady }) {
		return nil, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("no ready host named %s", host)}
	}
	script := `p=$1; case $p in "~") p=$HOME;; "~/"*) p=$HOME/${p#"~/"};; esac; cd -- "$p" && test -f SKILL.md || { echo "no SKILL.md in $p" >&2; exit 2; }; find . -mindepth 1 -maxdepth 1 -printf '%P\0' | tar -czf - --null -T -`
	args := contract.HostexecRunArgs{Host: host, Argv: []string{"bash", "-c", script, "dyna-skill", path}, Timeout: boxhostexec.CollectTimeout, Collect: true}
	ctx, cancel := s.hostexecTimeout(ctx, 2*time.Minute+15*time.Second)
	defer cancel()
	out, code, truncated, err := s.hostexec.RunHostexec(ctx, args, contract.OpID(fmt.Sprintf("skill-%d", s.now().UnixNano())))
	switch {
	case err != nil:
		return nil, invalid(fmt.Sprintf("copying from %s: %v", host, err))
	case code != 0:
		return nil, invalid(fmt.Sprintf("%s:%s is not a skill folder (exit %d)", host, path, code))
	case truncated || len(out) > skills.MaxBytes:
		return nil, invalid(fmt.Sprintf("%s:%s is too large to copy", host, path))
	}
	return out, nil
}
