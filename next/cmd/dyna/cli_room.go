package main

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/dustin/go-humanize"
	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func roomCommand(getClient func() client) *cobra.Command {
	room := &cobra.Command{Use: "room"}
	room.AddCommand(roomGitHubCommand(getClient))
	room.AddCommand(roomDiscordCommand(getClient))
	for _, paused := range []bool{true, false} {
		name := "resume"
		if paused {
			name = "pause"
		}
		var pauseRoom string
		cmd := &cobra.Command{Use: name + " [ROOM]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			target, err := resolveOptionalRoom(args, pauseRoom)
			if err != nil {
				return err
			}
			_, err = getClient().RoomPause(cmd.Context(), contract.RoomPauseRequest{Room: target, Paused: paused})
			return err
		}}
		cmd.Flags().StringVar(&pauseRoom, "room", "", "Room ID or name (default: yours inside a box)")
		room.AddCommand(cmd)
	}
	var limitCPUs int
	var limitMem string
	limit := &cobra.Command{Use: "limit ROOM --cpus N --mem SIZE", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		mem, err := humanize.ParseBytes(limitMem)
		if err != nil || mem > math.MaxInt64 {
			return fmt.Errorf("invalid memory size %q", limitMem)
		}
		_, err = getClient().RoomSetLimits(cmd.Context(), contract.RoomSetLimitsRequest{Room: contract.RoomID(args[0]), CPUs: limitCPUs, MemBytes: int64(mem)})
		return err
	}}
	limit.Flags().IntVar(&limitCPUs, "cpus", 0, "CPU limit; 0 means unlimited")
	limit.Flags().StringVar(&limitMem, "mem", "", "Memory limit; 0 means unlimited")
	_ = limit.MarkFlagRequired("cpus")
	_ = limit.MarkFlagRequired("mem")
	var githubWrites, wants string
	rootApproves := map[contract.RootApproval]*string{}
	for _, kind := range contract.AllRootApprovals {
		rootApproves[kind] = new(string)
	}
	setRoom := &cobra.Command{Use: "set ROOM [--root-approves-KIND on|off] [--github-writes GROUPS@REPOS|off] [--wants TEXT]", Short: "Change a room setting", Long: "Change a room setting; a setting left out stays. --github-writes lets the room's sessions make GitHub writes without a host grant: GROUPS are issues, pulls, branches (git push to any branch but the default, main and master), projects and actions, comma-separated, and REPOS are repositories of the room or *, comma-separated, as in issues,projects@owner/repo; off turns it off. A new room has every group on *, and merges, deletes and everything else stay refused. With --root-approves-KIND on, the room's root decides that kind of its sessions' requests with op approve and op deny, as the owner can, and the owner still can. KIND is addons (global skills, packages and MCP servers), hosts (room hosts rules) or pools (pool add). Each is on by default, and the request still waits for a decision. --wants says what the roots of other rooms should send this room's root, such as complaints about a tool it looks after. They see it in dyna_contacts, and an empty text clears it.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		req := contract.RoomSetRequest{Room: contract.RoomID(args[0]), RootApproves: map[contract.RootApproval]bool{}}
		for _, kind := range contract.AllRootApprovals {
			if *rootApproves[kind] == "" {
				continue
			}
			on, err := hostSwitch("root-approves-"+string(kind), *rootApproves[kind])
			if err != nil {
				return err
			}
			req.RootApproves[kind] = *on
		}
		if githubWrites != "" {
			writes, err := parseGitHubWrites(githubWrites)
			if err != nil {
				return err
			}
			req.GitHubWrites = &writes
		}
		if cmd.Flags().Changed("wants") {
			req.Wants = &wants
		}
		if len(req.RootApproves) == 0 && req.GitHubWrites == nil && req.Wants == nil {
			return fmt.Errorf("set at least one --root-approves-KIND on|off, --github-writes or --wants")
		}
		_, err := getClient().RoomSet(cmd.Context(), req)
		return err
	}}
	for _, kind := range contract.AllRootApprovals {
		setRoom.Flags().StringVar(rootApproves[kind], "root-approves-"+string(kind), "", "on or off: whether the room's root may decide its sessions' "+string(kind)+" requests")
	}
	setRoom.Flags().StringVar(&wants, "wants", "", "What the roots of other rooms should send this room's root, at most 200 characters")
	setRoom.Flags().StringVar(&githubWrites, "github-writes", "", "GROUPS@REPOS (issues,pulls,branches,projects,actions @ repositories of the room or *), or off: the GitHub writes the room's sessions may make")
	signing := &cobra.Command{Use: "signing ROOM on|off", Short: "Turn the signing of a room's commits and tags on or off", Long: "With signing on, the room's boxes sign their commits and tags as the owner with the engine's key (print its public half with dyna signing key). A box's git follows at its next box start; session refresh restarts a box. Off by default.", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		on := args[1] == "on"
		if !on && args[1] != "off" {
			return fmt.Errorf("signing is on or off, not %q", args[1])
		}
		_, err := getClient().RoomSet(cmd.Context(), contract.RoomSetRequest{Room: contract.RoomID(args[0]), GitSigning: &on})
		return err
	}}
	browser := &cobra.Command{
		Use:   "browser ROOM NAME|none",
		Short: "Set the room's shared browser profile, or none",
		Long:  "Set the room's shared browser profile (created with dyna browser create NAME), or none to turn it off. Every session in rooms sharing a profile shares its cookie jar concurrently. Pin rooms sharing a profile to one host with dyna room hosts if a site binds sessions to IP or device.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[1]
			if name == "none" {
				name = ""
			}
			_, err := getClient().RoomSet(cmd.Context(), contract.RoomSetRequest{Room: contract.RoomID(args[0]), Browser: &name})
			return err
		},
	}
	room.AddCommand(limit, setRoom, signing, browser, roomHostsCommand(getClient))
	var rootProfile string
	create := &cobra.Command{Use: "create NAME", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		r, err := getClient().RoomCreate(cmd.Context(), contract.RoomCreateRequest{Name: args[0], RootProfile: contract.ProfileName(rootProfile)})
		if err == nil {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), r.Room)
		}
		return err
	}}
	create.Flags().StringVar(&rootProfile, "root-profile", "", "Root session profile")
	var discardRoom bool
	deleteRoom := &cobra.Command{Use: "delete ROOM --discard", Short: "Delete a room and all its data", Long: "Delete a room: its sessions, boxes, posts, files, transcripts and shared folder. Unpushed work is lost and archive refs are deleted. The deletion runs in the background; it resumes after a restart. A host that is offline is cleaned when it returns; host list counts what it still holds. It refuses while an account or host is limited to this room alone, because an empty limit means every room: change those limits first.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !discardRoom {
			return fmt.Errorf("deleting a room discards all its work; pass --discard to confirm")
		}
		_, err := getClient().RoomDelete(cmd.Context(), contract.RoomDeleteRequest{Room: contract.RoomID(args[0]), Discard: true})
		return err
	}}
	deleteRoom.Flags().BoolVar(&discardRoom, "discard", false, "Confirm that all the room's work is discarded")
	var follow, logJSON bool
	var logRoom, logEvent, logHome string
	var logAfterSeq, logBeforeSeq int64
	var logLimit int
	var logTypes []string
	var logReceiptSeqs []int64
	log := &cobra.Command{Use: "log [ROOM]", Short: "Read room events; list event types with dyna subscription events", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c := getClient()
		room, err := resolveOptionalRoom(args, logRoom)
		if err != nil {
			return err
		}
		if follow && (logBeforeSeq != 0 || logEvent != "" || logHome != "" || logLimit != 0 || len(logReceiptSeqs) > 0 || len(logTypes) > 0 || logJSON) {
			return fmt.Errorf("--follow cannot be combined with --before-seq, --event, --home, --limit, --receipt-seq, --type or --json")
		}
		var homePtr *contract.Conversation
		if logHome != "" {
			home, err := parseHomeFlag(logHome)
			if err != nil {
				return err
			}
			homePtr = &home
		}
		var types []contract.EventType
		for _, t := range logTypes {
			types = append(types, contract.EventType(t))
		}
		printEvent := func(e contract.Event) error {
			if e.Seq == 0 {
				return nil
			}
			data, err := json.Marshal(e)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return err
		}
		filtered := logAfterSeq != 0 || logBeforeSeq != 0 || logEvent != "" || homePtr != nil || logLimit != 0 || len(logReceiptSeqs) > 0 || len(types) > 0 || logJSON
		if filtered && !follow {
			r, err := c.EventsList(cmd.Context(), contract.EventsListRequest{
				Room:        room,
				AfterSeq:    logAfterSeq,
				BeforeSeq:   logBeforeSeq,
				Event:       contract.EventID(logEvent),
				Home:        homePtr,
				Limit:       logLimit,
				ReceiptSeqs: logReceiptSeqs,
				Types:       types,
			})
			if err != nil {
				return err
			}
			if logJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r)
			}
			if len(logReceiptSeqs) > 0 {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r.Receipts)
			}
			for _, e := range r.Events {
				if err := printEvent(e); err != nil {
					return err
				}
			}
			return nil
		}
		after := logAfterSeq
		streamRoom := room
		for {
			r, err := c.EventsList(cmd.Context(), contract.EventsListRequest{
				Room:        room,
				AfterSeq:    after,
				BeforeSeq:   logBeforeSeq,
				Event:       contract.EventID(logEvent),
				Home:        homePtr,
				Limit:       256,
				ReceiptSeqs: logReceiptSeqs,
				Types:       types,
			})
			if err != nil {
				return err
			}
			for _, e := range r.Events {
				if e.Room != "" {
					streamRoom = e.Room
				}
				if err := printEvent(e); err != nil {
					return err
				}
				after = e.Seq
			}
			if len(r.Events) < 256 {
				break
			}
		}
		if follow {
			if streamRoom == "" {
				streamRoom = "here"
			}
			return c.Events(cmd.Context(), streamRoom, after, printEvent)
		}
		return nil
	}}
	log.Flags().StringVar(&logRoom, "room", "", "Room ID or name (default: yours inside a box)")
	log.Flags().BoolVar(&follow, "follow", false, "Follow new events")
	log.Flags().Int64Var(&logAfterSeq, "after-seq", 0, "Only events after this sequence number")
	log.Flags().Int64Var(&logBeforeSeq, "before-seq", 0, "Only events before this sequence number")
	log.Flags().StringVar(&logEvent, "event", "", "Read one event by ID")
	log.Flags().StringVar(&logHome, "home", "", "Filter to one session's DM: dm:<session> or JSON {\"kind\":\"dm\",\"session\":\"...\"}")
	log.Flags().IntVar(&logLimit, "limit", 0, "Maximum events to return")
	log.Flags().Int64SliceVar(&logReceiptSeqs, "receipt-seq", nil, "Delivery receipt sequence numbers to inspect")
	log.Flags().StringSliceVar(&logTypes, "type", nil, "Filter by event type (repeatable or comma-separated)")
	log.Flags().BoolVar(&logJSON, "json", false, "Print the full EventsListResponse as JSON")
	repo := &cobra.Command{Use: "repo"}
	var makeDefault bool
	var prEvents, stepBranchExpiry string
	addRepo := &cobra.Command{Use: "add ROOM REPO", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		req := contract.RoomRepoAddRequest{Room: contract.RoomID(args[0]), Repo: contract.RepoName(args[1]), Default: makeDefault}
		for _, flag := range []struct {
			name, value string
			field       **bool
		}{{"pr-events", prEvents, &req.PREvents}, {"step-branch-expiry", stepBranchExpiry, &req.StepBranchExpiry}} {
			if cmd.Flags().Changed(flag.name) {
				if flag.value != "on" && flag.value != "off" {
					return fmt.Errorf("--%s is on or off", flag.name)
				}
				enabled := flag.value == "on"
				*flag.field = &enabled
			}
		}
		_, err := getClient().RoomRepoAdd(cmd.Context(), req)
		return err
	}}
	addRepo.Flags().BoolVar(&makeDefault, "default", false, "Make this the room default")
	addRepo.Flags().StringVar(&prEvents, "pr-events", "off", "Room-wide PR events: on or off; left as it is when omitted.")
	addRepo.Flags().StringVar(&stepBranchExpiry, "step-branch-expiry", "off", "Delete expired workflow step branches: on or off; left as it is when omitted. An open PR into a repository the room's GitHub account cannot read is not seen.")
	removeRepo := &cobra.Command{Use: "remove ROOM REPO", Short: "Remove a repository from the room", Long: "Remove the room's repository link, PR event snapshots and closed tracking entries. Refuses the room default or a repository used by open sessions, PRs or issues. Other rooms keep their links; the last link cannot be removed while Dyna CI is on. Wait for running jobs, then use room repo ci REPO --off. Feed cursors stay if another room still tracks a PR or issue there.", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := getClient().RoomRepoRemove(cmd.Context(), contract.RoomRepoRemoveRequest{Room: contract.RoomID(args[0]), Repo: contract.RepoName(args[1])})
		return err
	}}
	var listReposRoom string
	var listReposJSON bool
	listRepos := &cobra.Command{Use: "list [ROOM]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		target, err := resolveOptionalRoom(args, listReposRoom)
		if err != nil {
			return err
		}
		r, err := getClient().RoomRepos(cmd.Context(), contract.RoomReposRequest{Room: target})
		if err != nil {
			return err
		}
		if listReposJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(r)
		}
		for _, repo := range r.Repos {
			name := string(repo.Repo)
			if repo.Default {
				name += " (default)"
			}
			if repo.StepBranchExpiry {
				name += " (step branch expiry on)"
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), name); err != nil {
				return err
			}
		}
		return nil
	}}
	listRepos.Flags().StringVar(&listReposRoom, "room", "", "Room ID or name (default: yours inside a box)")
	listRepos.Flags().BoolVar(&listReposJSON, "json", false, "Print the full response as JSON")
	var ciOn, ciOff bool
	var ciMax int
	var ciHosts string
	repoCI := &cobra.Command{Use: "ci REPO", Short: "Turn a repository's CI runners on or off", Long: "--on serves the repository's jobs that say runs-on: dyna-small, dyna-medium, dyna-large or dyna-xlarge, each from a runner of that size, on a host with ci on allowed by --hosts (comma-separated hosts and at most one pool), or by the room's host rule when no repository list is set. --hosts '' clears the list; omitting it keeps the list, picked as admission picks one for a box, or on a node of the room's pool. --max bounds its runners across sizes. --off removes them at once. See next/docs/ci-runners.md.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var hosts []string
		if cmd.Flags().Changed("hosts") {
			hosts = []string{}
			if ciHosts != "" {
				hosts = strings.Split(ciHosts, ",")
			}
		}
		_, err := getClient().RepoCISet(cmd.Context(), contract.RepoCISetRequest{Repo: contract.RepoName(args[0]), On: ciOn, Max: ciMax, Hosts: hosts})
		return err
	}}
	repoCI.Flags().BoolVar(&ciOn, "on", false, "Serve the repository's jobs from Dyna's runners")
	repoCI.Flags().BoolVar(&ciOff, "off", false, "Stop its runners, even mid-job, and leave its jobs to GitHub-hosted runners")
	repoCI.Flags().IntVar(&ciMax, "max", 0, "Most runners at once across sizes; none means as many as admission allows")
	repoCI.Flags().StringVar(&ciHosts, "hosts", "", "CI hosts and at most one pool, comma-separated; empty clears the override")
	repoCI.MarkFlagsOneRequired("on", "off")
	repoCI.MarkFlagsMutuallyExclusive("on", "off")
	repoCI.MarkFlagsMutuallyExclusive("off", "max")
	repo.AddCommand(addRepo, removeRepo, listRepos, repoCI)
	room.AddCommand(create, deleteRoom, log, repo)
	return room
}

// parseGitHubWrites reads --github-writes: `off`, or GROUPS@REPOS with one @, both comma-separated lists with no empty element. A
// group is a known one and a repository is owner/name or *; the engine checks the repositories against the room's.
func parseGitHubWrites(value string) (contract.GitHubWrites, error) {
	writes := contract.GitHubWrites{Repos: []contract.RepoName{}, Groups: []contract.GitHubWriteGroup{}}
	if value == "off" {
		return writes, nil
	}
	groups, repos, found := strings.Cut(value, "@")
	if !found || strings.Contains(repos, "@") {
		return writes, fmt.Errorf("--github-writes is GROUPS@REPOS with one @, such as issues,projects@owner/repo, or off; %q is not", value)
	}
	for _, group := range strings.Split(groups, ",") {
		if !slices.Contains(contract.AllGitHubWriteGroups, contract.GitHubWriteGroup(group)) {
			return writes, fmt.Errorf("--github-writes group %q is not one of %v", group, contract.AllGitHubWriteGroups)
		}
		writes.Groups = append(writes.Groups, contract.GitHubWriteGroup(group))
	}
	for _, repo := range strings.Split(repos, ",") {
		owner, name, slash := strings.Cut(repo, "/")
		if strings.ContainsAny(repo, " \t\r\n") || repo != contract.GitHubWriteAllRepos && (!slash || owner == "" || name == "" || strings.Contains(name, "/")) {
			return writes, fmt.Errorf("--github-writes repository %q is not owner/name or *", repo)
		}
		writes.Repos = append(writes.Repos, contract.RepoName(repo))
	}
	return writes, nil
}
