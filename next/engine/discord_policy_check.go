package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/discord"
	"github.com/resident-labs/dyna/engine/discord/policy"
)

func (s *Service) DiscordCheck(ctx context.Context, caller contract.Principal, req contract.DiscordCheckRequest) (contract.DiscordCheckResponse, *contract.Error) {
	if caller.Kind == contract.PrincipalOwner && req.Room == "" {
		return contract.DiscordCheckResponse{}, invalid("room is required for owner callers")
	}
	roomID := req.Room
	if caller.Kind == contract.PrincipalOwner && roomID != "" {
		resolved, _, err := s.store.ResolveRoom(ctx, string(roomID))
		if err != nil {
			return contract.DiscordCheckResponse{}, invalid("unknown room")
		}
		roomID = resolved
	}
	if caller.Kind != contract.PrincipalOwner {
		scope, problem := s.discordReadScope(ctx, caller)
		if problem != nil {
			return contract.DiscordCheckResponse{}, problem
		}
		if scope.confined != "" {
			return contract.DiscordCheckResponse{}, confinedDiscordRefusal()
		}
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return contract.DiscordCheckResponse{}, failure(err)
		}
		roomID = session.Room
		tree, err := s.store.RoomTree(ctx, roomID)
		if err != nil {
			return contract.DiscordCheckResponse{}, failure(err)
		}
		if !tree.IsMember(caller.Session) {
			return contract.DiscordCheckResponse{}, forbidden()
		}
	}
	read, problem := s.DiscordPolicy(ctx, caller, contract.DiscordPolicyRequest{Room: roomID, Server: req.Server})
	if problem != nil {
		return contract.DiscordCheckResponse{}, problem
	}
	routes, err := s.store.DiscordRoutes(ctx, roomID)
	if err != nil {
		return contract.DiscordCheckResponse{}, failure(err)
	}
	guildID := req.Server
	for _, r := range routes {
		if r.Channel == "" && (guildID == "" || guildID == r.Guild) {
			guildID = r.Guild
		}
	}
	server, ok := s.discordDirectory.Server(guildID)
	if !ok {
		return contract.DiscordCheckResponse{}, invalid("server directory unavailable")
	}
	out := contract.DiscordCheckResponse{}
	var problems, confirmations []string
	var lost []string
	if count := s.discordEventsLost.Load(); count > 0 {
		lost = []string{fmt.Sprintf("%d server events (members, channels, roles) were lost since the engine started, because their queue was full or the room could not store them; see the engine log.", count)}
	}
	if read.Text == "" {
		out.Lines = append([]string{"No problems found.", "No front policy is set."}, lost...)
		return out, nil
	}
	p, err := policy.Decode(read.Text)
	if err != nil {
		return out, failure(err)
	}
	bot, err := s.store.DiscordBot(ctx)
	if err != nil {
		return out, failure(err)
	}
	client, err := s.machineDiscordClient(ctx)
	if err != nil {
		return out, failure(err)
	}
	result, err := client.API(ctx, "GET", "/api/v10/guilds/"+guildID+"/members/"+bot.ID, nil, "")
	if err != nil {
		return out, failure(err)
	}
	var member struct {
		Roles []string `json:"roles"`
	}
	if result.Status != 200 || json.Unmarshal(result.Body, &member) != nil {
		return out, invalid("cannot read the bot's server member roles")
	}
	mine := map[string]bool{guildID: true}
	for _, id := range member.Roles {
		mine[id] = true
	}
	var permissions uint64
	highest := -1
	for _, r := range server.Roles {
		if mine[r.ID] {
			permissions |= r.Permissions
			if r.Position > highest {
				highest = r.Position
			}
		}
	}
	for kind, roles := range [][]string{p.Front.Roles, p.Front.Team} {
		roleKind := "role"
		if kind == 1 {
			roleKind = "team role"
		}
		for _, name := range roles {
			var found []discord.Role
			for _, r := range server.Roles {
				if r.Name == name {
					found = append(found, r)
				}
			}
			if len(found) != 1 {
				problems = append(problems, fmt.Sprintf("The policy %s %q no longer resolves uniquely; set the policy again.", roleKind, name))
				continue
			}
			if kind == 1 {
				continue
			}
			role := found[0]
			if highest <= role.Position {
				problems = append(problems, fmt.Sprintf("Drag the dyna role above %s in Server Settings > Roles.", name))
			} else {
				confirmations = append(confirmations, fmt.Sprintf("The dyna role is above %s.", name))
			}
			if role.Managed {
				problems = append(problems, fmt.Sprintf("The role %s is managed by an integration and cannot be assigned.", name))
			}
			if role.Permissions&policy.DangerousPermissions != 0 {
				problems = append(problems, fmt.Sprintf("The role %s carries dangerous permissions and the answering session cannot manage it.", name))
			}
		}
	}
	names := append([]string{}, p.Front.Quiet...)
	if p.Log != "" {
		names = append(names, p.Log)
	}
	for _, name := range names {
		count := 0
		category := strings.HasSuffix(name, "/*")
		for _, c := range s.discordDirectory.Channels() {
			if c.Guild != guildID {
				continue
			}
			if c.Name == strings.TrimSuffix(name, "/*") && ((c.Type == 4) == category) {
				count++
			}
		}
		if count != 1 {
			problems = append(problems, fmt.Sprintf("The policy channel %q no longer resolves uniquely; set the policy again.", name))
		}
	}
	required := []struct {
		name string
		bit  uint64
	}{{"View Channels", 1 << 10}, {"Send Messages", 1 << 11}, {"Read Message History", 1 << 16}, {"Add Reactions", 1 << 6}, {"Pin Messages", 1 << 51}}
	if p.Front.Delete {
		required = append(required, struct {
			name string
			bit  uint64
		}{"Manage Messages", 1 << 13})
	}
	if p.Front.TimeoutMax != "" {
		required = append(required, struct {
			name string
			bit  uint64
		}{"Moderate Members", 1 << 40})
	}
	if len(p.Front.Roles) > 0 {
		required = append(required, struct {
			name string
			bit  uint64
		}{"Manage Roles", 1 << 28})
	}
	if len(p.Front.Channels) > 0 {
		required = append(required, struct {
			name string
			bit  uint64
		}{"Manage Channels", policy.ManageChannels})
	}
	if p.Front.Threads {
		required = append(required, struct {
			name string
			bit  uint64
		}{"Create Public Threads", 1 << 35}, struct {
			name string
			bit  uint64
		}{"Create Private Threads", 1 << 36})
	}
	for _, need := range required {
		if permissions&(1<<3) == 0 && permissions&need.bit == 0 {
			problems = append(problems, "Grant the bot "+need.name+" in Server Settings > Roles.")
		}
	}
	heading := "No problems found."
	if len(problems) > 0 {
		heading = fmt.Sprintf("%d problems:", len(problems))
	}
	out.Lines = append([]string{heading}, problems...)
	out.Lines = append(out.Lines, confirmations...)
	out.Lines = append(out.Lines, lost...)
	return out, nil
}
