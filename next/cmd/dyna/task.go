package main

import (
	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func taskCommand(get func() *socketClient) *cobra.Command {
	task := &cobra.Command{Use: "task", Short: "Start and manage one-shot and standing tasks"}
	var room string
	task.PersistentFlags().StringVar(&room, "room", "", "Room ID; a session may omit it for its own")

	var f sessionStartFlags
	var clientID, goal, doneWhen, duration, every string
	var ongoing bool
	start := &cobra.Command{Use: "start", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return printCall[contract.TaskStartResponse](cmd, get(), contract.MethodTaskStart, contract.TaskStartRequest{
			Room: contract.RoomID(room), ClientID: clientID, Duration: contract.Duration(duration),
			Ongoing: ongoing, Every: contract.Duration(every),
			Repo: contract.RepoName(f.repo), Profile: contract.ProfileName(f.profile),
			Goal: goal, DoneWhen: doneWhen, Brief: f.brief, Size: contract.BoxSizeName(f.size),
			SameHost: f.sameHost, Host: contract.HostName(f.host), GPU: contract.GPUGiB(f.gpu), Compose: f.compose,
		})
	}}
	f.bind(start)
	start.Flags().StringVar(&goal, "goal", "", "What the task should reach")
	start.Flags().StringVar(&doneWhen, "done-when", "", "When the task is done")
	start.Flags().StringVar(&clientID, "client-id", "", "Unique task key; reuse it on retries")
	start.Flags().StringVar(&duration, "duration", "", "Time per cycle including waits, e.g. 45m (default and maximum 24h)")
	start.Flags().BoolVar(&ongoing, "ongoing", false, "Create a standing task that waits for its first tick")
	start.Flags().StringVar(&every, "every", "", "Interval between ticks, e.g. 15m (minimum 1m)")
	start.MarkFlagsRequiredTogether("ongoing", "every")
	for _, flag := range []string{"client-id", "profile", "goal", "done-when"} {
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
	var cycle int64
	resume := &cobra.Command{Use: "resume LEAD_ID", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return printCall[contract.TaskResumeResponse](cmd, get(), contract.MethodTaskResume, contract.TaskResumeRequest{Room: contract.RoomID(room), Lead: contract.SessionID(args[0]), Cycle: cycle})
	}}
	resume.Flags().Int64Var(&cycle, "cycle", 0, "Suspended cycle number from task list")
	_ = resume.MarkFlagRequired("cycle")
	done := &cobra.Command{Use: "done SUMMARY", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return printCall[contract.TaskDoneResponse](cmd, get(), contract.MethodTaskDone, contract.TaskDoneRequest{Summary: args[0]})
	}}
	task.AddCommand(start, list, cancel, resume, done)
	return task
}
