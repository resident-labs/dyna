package main

import (
	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func councilCommand(get func() *socketClient) *cobra.Command {
	council := &cobra.Command{Use: "council", Short: "Members and votes of a room that several equal sessions run"}
	var room, perspective, session, profile string
	add := &cobra.Command{Use: "add", Short: "Add a member, as the owner or because the owner asked: a new session, or one of the crew with --session", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return printCall[contract.CouncilAddResponse](cmd, get(), contract.MethodCouncilAdd, contract.CouncilAddRequest{Room: contract.RoomID(room), Perspective: perspective, Session: contract.SessionID(session), Profile: contract.ProfileName(profile)})
	}}
	add.Flags().StringVar(&perspective, "perspective", "", "Where the member looks first, in at most 25 words")
	add.Flags().StringVar(&session, "session", "", "Open session that becomes the member and keeps its conversation")
	add.Flags().StringVar(&profile, "profile", "", "A new member's profile; without it, the first member's")
	_ = add.MarkFlagRequired("perspective")
	add.MarkFlagsMutuallyExclusive("session", "profile")
	set := &cobra.Command{Use: "set SESSION PERSPECTIVE", Short: "Change where a member looks first", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		return printCall[contract.CouncilSetResponse](cmd, get(), contract.MethodCouncilSet, contract.CouncilSetRequest{Session: contract.SessionID(args[0]), Perspective: args[1]})
	}}
	remove := &cobra.Command{Use: "remove SESSION", Short: "Move a member into the crew; another member takes over its jobs", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return printCall[contract.CouncilRemoveResponse](cmd, get(), contract.MethodCouncilRemove, contract.CouncilRemoveRequest{Session: contract.SessionID(args[0])})
	}}
	ask := &cobra.Command{Use: "ask [QUESTION]", Short: "Ask every member; all answers come back in one message", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		text, _, err := readArgOrStdin(cmd, args, 0)
		if err != nil {
			return err
		}
		return printCall[contract.CouncilAskResponse](cmd, get(), contract.MethodCouncilAsk, contract.CouncilAskRequest{Room: contract.RoomID(room), Question: text})
	}}
	for _, c := range []*cobra.Command{add, ask} {
		c.Flags().StringVar(&room, "room", "", "Room; a session may omit it for its own")
	}
	var reason string
	answer := &cobra.Command{Use: "answer VOTE yes|fix|no", Short: "Answer a vote once; fix means yes, but fix this", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		return printCall[contract.CouncilAnswerResponse](cmd, get(), contract.MethodCouncilAnswer, contract.CouncilAnswerRequest{Vote: contract.VoteID(args[0]), Answer: contract.VoteAnswer(args[1]), Reason: reason})
	}}
	answer.Flags().StringVar(&reason, "reason", "", "Your reasons; fix and no name what breaks")
	_ = answer.MarkFlagRequired("reason")
	council.AddCommand(add, set, remove, ask, answer)
	return council
}
