package main

import (
	"encoding/json"
	"fmt"

	"github.com/resident-labs/dyna/contract"
	dynaroom "github.com/resident-labs/dyna/room"
	"github.com/spf13/cobra"
)

// sessionStartFlags is shared by session start and the dedicated lead of task start.
type sessionStartFlags struct {
	repo, profile, goal, doneWhen, brief string
	size, host, compose                  string
	sameHost                             bool
	gpu                                  int
}

func (f *sessionStartFlags) bind(start *cobra.Command) {
	start.Flags().StringVar(&f.profile, "profile", "", "Profile")
	start.Flags().StringVar(&f.repo, "repo", "", "Session repository")
	start.Flags().StringVar(&f.goal, "goal", "", "Goal")
	start.Flags().StringVar(&f.doneWhen, "done-when", "", "When the goal is done")
	start.Flags().StringVar(&f.brief, "brief", "", "Brief")
	start.Flags().StringVar(&f.size, "size", "", "Box size for a lead: agent, small, medium or large")
	start.Flags().BoolVar(&f.sameHost, "same-host", false, "Place the box on its parent’s host")
	start.Flags().StringVar(&f.host, "host", "", "Pin the new box to a named host; cannot combine with same-host")
	start.Flags().StringVar(&f.compose, "compose", "", "Compose file, by name; without it the file named default, if any")
	start.Flags().IntVar(&f.gpu, "gpu", 0, "GiB of GPU memory the box asks for on a host card; 0 asks for none")
}

func sessionCommand(getClient func() client) *cobra.Command {
	session := &cobra.Command{Use: "session"}
	session.AddCommand(setAccountCommand(getClient))
	session.AddCommand(&cobra.Command{Use: "stop SESSION", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		result, err := getClient().SessionStop(cmd.Context(), contract.SessionStopRequest{Session: contract.SessionID(args[0])})
		if err != nil {
			return err
		}
		if !result.Stopping {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "No turn is running.")
		}
		return err
	}})
	var roomID, parent, clientID, briefFile, soul string
	var startJSON bool
	var f sessionStartFlags
	start := &cobra.Command{Use: "start", Short: "Start an agent with a box of its own", Long: "Start an agent with a box of its own.\n\nA new agent sees only its brief and AGENTS.md, so give it the goal, why it matters and what's known. Pick the profile by the kind of work.", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		brief := f.brief
		if briefFile != "" {
			if cmd.Flags().Changed("brief") {
				return fmt.Errorf("pass either --brief or --brief-file, not both")
			}
			var err error
			if brief, err = readFileOrStdin(cmd, briefFile); err != nil {
				return err
			}
		}
		r, err := getClient().SessionStart(cmd.Context(), contract.SessionStartRequest{
			ClientID: clientID, Room: contract.RoomID(roomID), Parent: contract.SessionID(parent),
			Repo: contract.RepoName(f.repo), Profile: contract.ProfileName(f.profile),
			Goal: f.goal, DoneWhen: f.doneWhen, Brief: brief, Size: contract.BoxSizeName(f.size),
			SameHost: f.sameHost, Host: contract.HostName(f.host), GPU: contract.GPUGiB(f.gpu), Compose: f.compose, Soul: soul,
		})
		if err != nil {
			return err
		}
		if startJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(r)
		}
		// The ID stays alone on stdout, for scripts.
		if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "Started %s\n", r.Name); err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), r.Session)
		return err
	}}
	start.Flags().StringVar(&roomID, "room", "", "Room ID")
	start.Flags().StringVar(&parent, "parent", "", "Parent session ID")
	start.Flags().StringVar(&clientID, "client-id", "", "Retry key: the same key returns the first session")
	start.Flags().StringVar(&briefFile, "brief-file", "", "Read the brief from a file, or '-' for stdin")
	start.Flags().StringVar(&soul, "soul", "", "The agent's SOUL.md: who it is, how it acts and what its job is, in at most 200 words; a short helper needs none")
	start.Flags().BoolVar(&startJSON, "json", false, "Print full JSON response ({session, name, box}) instead of the session ID alone")
	f.bind(start)
	session.AddCommand(&cobra.Command{Use: "soul SESSION [TEXT]", Short: "Replace an agent's SOUL.md", Long: "Replace an agent's SOUL.md, which says who it is, how it acts and what its job is, in at most 200 words. Pass TEXT, '-' or pipe stdin. An empty TEXT brings the default back. You can't change your own.", Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
		text, given, err := readArgOrStdin(cmd, args, 1)
		if err != nil {
			return err
		}
		if !given {
			return fmt.Errorf("pass TEXT, or '-' to read stdin")
		}
		_, err = getClient().SessionSoul(cmd.Context(), contract.SessionSoulRequest{Session: contract.SessionID(args[0]), Soul: text})
		return err
	}})
	var withHelpers bool
	closeCmd := &cobra.Command{Use: "close SESSION", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		closed, err := getClient().SessionClose(cmd.Context(), contract.SessionCloseRequest{Session: contract.SessionID(args[0]), WithHelpers: withHelpers})
		if err == nil && len(closed.Handed) > 0 {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Handed to %s: %s\n", closed.To, dynaroom.ResponsibilityNames(closed.Handed))
		}
		if err == nil && len(closed.Folded) > 0 {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Folds into %s's goal as items, with their open items as subtasks: %s.\n", closed.To, dynaroom.GoalNames(closed.Folded))
		}
		if err == nil && len(closed.Unheld) > 0 {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Left with no holder, because %s is root and root holds no goals: %s. goal list --session %s shows them; goal done ends them, and settles their open items.\n", closed.To, dynaroom.GoalNames(closed.Unheld), closed.To)
		}
		return err
	}}
	closeCmd.Flags().BoolVar(&withHelpers, "with-helpers", false, "In a room run by a council, also close helpers that are still working")
	var oldBox, newHost string
	replace := &cobra.Command{Use: "replace-box SESSION --box BOX --host HOST", Short: "Start a fresh box on another host without deleting the old workspace", Long: "Give the current box ID from session list and a different eligible host. The session must be stopped, failed or lost and the engine must confirm its old box is stopped. Only pushed work follows. Unpushed files stay on the original host; jobs and the virtual desktop do not move.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		result, err := getClient().SessionReplaceBox(cmd.Context(), contract.SessionReplaceBoxRequest{Session: contract.SessionID(args[0]), Box: contract.BoxID(oldBox), Host: contract.HostName(newHost)})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), result.Box)
		return err
	}}
	replace.Flags().StringVar(&oldBox, "box", "", "Current box ID")
	replace.Flags().StringVar(&newHost, "host", "", "Host for the fresh box")
	_ = replace.MarkFlagRequired("box")
	_ = replace.MarkFlagRequired("host")
	var restartHost string
	restart := &cobra.Command{Use: "restart SESSION", Short: "Replace a failed or never-created pending session box", Long: "Replace a failed session box, or re-place a pending box never created on any host. Pending boxes with existing files are refused. --host replaces a host/same-host pin within the room host rule; without it the pin stays. For a failed box, The old volume and unpushed work are lost. Removes the container and workspace/stack volumes on every known current or prior host before resetting the box. If cleanup on any of those hosts fails, as when it does not answer, the box stays failed and the error names the host; run restart again once that host answers (host list shows it). Deletion may already be partial; it is not rolled back.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := getClient().SessionRestart(cmd.Context(), contract.SessionRestartRequest{Session: contract.SessionID(args[0]), Host: contract.HostName(restartHost)})
		return err
	}}
	restart.Flags().StringVar(&restartHost, "host", "", "Replace the placement pin with this host, within the room host rule")
	var refreshRoom string
	refresh := &cobra.Command{Use: "refresh [SESSION]", Short: "Mark a box to restart once nothing needs it", Long: "Mark a running box to restart once no turn, job or terminal needs it. It keeps its volume, unlike session restart, which discards it.", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if (len(args) == 1) == (refreshRoom != "") {
			return fmt.Errorf("give a session or --room")
		}
		request := contract.SessionRefreshRequest{Room: contract.RoomID(refreshRoom)}
		if len(args) == 1 {
			request.Session = contract.SessionID(args[0])
		}
		r, err := getClient().SessionRefresh(cmd.Context(), request)
		if err != nil {
			return err
		}
		if len(r.Marked) == 0 {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "No running box to mark.")
		}
		for _, id := range r.Marked {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), id); err != nil {
				return err
			}
		}
		return err
	}}
	refresh.Flags().StringVar(&refreshRoom, "room", "", "Mark every open session in this room")
	setProfile := &cobra.Command{Use: "set-profile SESSION PROFILE", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		r, err := getClient().SessionSetProfile(cmd.Context(), contract.SessionSetProfileRequest{Session: contract.SessionID(args[0]), Profile: contract.ProfileName(args[1])})
		if err == nil && r.Notice != "" {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), r.Notice)
		}
		return err
	}}
	setSize := &cobra.Command{Use: "set-size SESSION SIZE", Short: "Shrink a session's box to SIZE; its limits take it at the box's next start", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := getClient().SessionSetSize(cmd.Context(), contract.SessionSetSizeRequest{Session: contract.SessionID(args[0]), Size: contract.BoxSizeName(args[1])})
		return err
	}}
	var newName string
	rename := &cobra.Command{Use: "rename SESSION", Short: "Give a session another name; without --name Dyna picks one", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		r, err := getClient().SessionRename(cmd.Context(), contract.SessionRenameRequest{Session: contract.SessionID(args[0]), Name: newName})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), r.Name)
		return err
	}}
	rename.Flags().StringVar(&newName, "name", "", "New name; mentions of the old one still reach the session unless another one takes it")
	setBranch := &cobra.Command{Use: "set-branch SESSION BRANCH", Short: "Make BRANCH the session's branch on its repository (owner socket only; renames nothing on GitHub)", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := getClient().SessionSetBranch(cmd.Context(), contract.SessionSetBranchRequest{Session: contract.SessionID(args[0]), Branch: args[1]})
		return err
	}}
	clearCmd := &cobra.Command{Use: "clear SESSION", Short: "Clear a session's conversation so its next turn starts fresh (owner only)", Long: "Clear a session's model conversation so its next turn starts fresh, keeping the session, box, files, branch, goal, children, holds, subscriptions and pending deliveries. Refuses while a turn is running (stop the turn first).", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := getClient().SessionClear(cmd.Context(), contract.SessionClearRequest{Session: contract.SessionID(args[0])})
		return err
	}}
	var listRoom, listParent, listAfter string
	var listLimit int
	var listJSON bool
	listCmd := &cobra.Command{Use: "list [ROOM]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		room, err := resolveOptionalRoom(args, listRoom)
		if err != nil {
			return err
		}
		result, err := getClient().SessionList(cmd.Context(), contract.SessionListRequest{
			Room:   room,
			Parent: contract.SessionID(listParent),
			Limit:  listLimit,
			After:  contract.SessionID(listAfter),
		})
		if err != nil {
			return err
		}
		if listJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Sessions)
	}}
	listCmd.Flags().StringVar(&listRoom, "room", "", "Room ID or name (default: yours inside a box)")
	listCmd.Flags().StringVar(&listParent, "parent", "", "List only this session's children")
	listCmd.Flags().IntVar(&listLimit, "limit", 0, "Maximum sessions to return (default 25 for a session)")
	listCmd.Flags().StringVar(&listAfter, "after", "", "Pagination cursor from a previous --json result's next field")
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Print full JSON response ({sessions, next}) including the pagination cursor")
	session.AddCommand(listCmd, &cobra.Command{Use: "responsibilities SESSION", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		result, err := getClient().SessionResponsibilities(cmd.Context(), contract.SessionResponsibilitiesRequest{Session: contract.SessionID(args[0])})
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}, &cobra.Command{Use: "move SESSION NEW_PARENT", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := getClient().SessionMove(cmd.Context(), contract.SessionMoveRequest{Session: contract.SessionID(args[0]), NewParent: contract.SessionID(args[1])})
		return err
	}})
	var composeRoom, composeRepo string
	composeList := &cobra.Command{Use: "compose-list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		r, err := getClient().ComposeList(cmd.Context(), contract.ComposeListRequest{Room: contract.RoomID(composeRoom), Repo: contract.RepoName(composeRepo)})
		if err != nil {
			return err
		}
		for _, file := range r.Files {
			line := file.Name + " (" + string(file.Level) + ")"
			if file.Problem != "" {
				line += ": " + file.Problem
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), line); err != nil {
				return err
			}
		}
		return nil
	}}
	composeList.Flags().StringVar(&composeRoom, "room", "", "Room ID")
	composeList.Flags().StringVar(&composeRepo, "repo", "", "Repository a child would use")
	session.AddCommand(start, closeCmd, restart, replace, refresh, setProfile, rename, setSize, setBranch, clearCmd, composeList)
	return session
}
