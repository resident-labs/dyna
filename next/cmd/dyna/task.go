package main

import (
	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func taskCommand(get func() *socketClient) *cobra.Command {
	task := &cobra.Command{Use: "task", Short: "Manage one-shot room tasks as root or owner"}
	var room string
	task.PersistentFlags().StringVar(&room, "room", "", "Room ID; a session may omit it for its own")

	var f sessionStartFlags
	var clientID, duration string
	start := &cobra.Command{Use: "start", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return printCall[contract.TaskStartResponse](cmd, get(), contract.MethodTaskStart, contract.TaskStartRequest{
			Room: contract.RoomID(room), ClientID: clientID, Duration: contract.Duration(duration),
			Name: f.name, Repo: contract.RepoName(f.repo), Profile: contract.ProfileName(f.profile),
			Goal: f.goal, DoneWhen: f.doneWhen, Brief: f.brief, Size: contract.BoxSizeName(f.size),
			SameHost: f.sameHost, Host: contract.HostName(f.host), GPU: contract.GPUGiB(f.gpu), Compose: f.compose,
		})
	}}
	f.bind(start)
	start.Flags().StringVar(&clientID, "client-id", "", "Unique task key; reuse it on retries")
	start.Flags().StringVar(&duration, "duration", "", "Time allowed including waits, e.g. 45m (default and maximum 24h)")
	for _, flag := range []string{"client-id", "name", "profile", "goal", "done-when"} {
		_ = start.MarkFlagRequired(flag)
	}

	var all bool
	list := &cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return printCall[contract.TaskListResponse](cmd, get(), contract.MethodTaskList, contract.TaskListRequest{Room: contract.RoomID(room), All: all})
	}}
	list.Flags().BoolVar(&all, "all", false, "Include ended tasks")
	cancel := &cobra.Command{Use: "cancel LEAD_ID", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return printCall[contract.TaskCancelResponse](cmd, get(), contract.MethodTaskCancel, contract.TaskCancelRequest{Room: contract.RoomID(room), Lead: contract.SessionID(args[0])})
	}}
	task.AddCommand(start, list, cancel)
	return task
}
