package main

import (
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

func questionCommand(get func() *socketClient) *cobra.Command {
	c := &cobra.Command{Use: "question"}
	var clientID, meanwhile string
	var blocked bool
	ask := &cobra.Command{Use: "ask [TEXT]", Short: "Ask the owner a question and keep working. It needs the ask-owner grant.", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		text, ok, err := readArgOrStdin(cmd, args, 0)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("question text is required: pass TEXT or pipe it on stdin")
		}
		return printCall[contract.QuestionAskResponse](cmd, get(), contract.MethodQuestionAsk, contract.QuestionAskRequest{Text: text, Meanwhile: meanwhile, Blocked: blocked, ClientID: clientID})
	}}
	ask.Flags().StringVar(&clientID, "client-id", "", "Retry key: the same key returns the first question")
	ask.Flags().StringVar(&meanwhile, "meanwhile", "", "Useful safe work you will do while you wait (required); with --blocked, why there is none")
	ask.Flags().BoolVar(&blocked, "blocked", false, "Nothing safe is left to do until the answer")
	var room string
	list := &cobra.Command{Use: "list", Short: "List a room's waiting questions and its latest answered ones", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return printCall[contract.QuestionListResponse](cmd, get(), contract.MethodQuestionList, contract.QuestionListRequest{Room: contract.RoomID(room)})
	}}
	list.Flags().StringVar(&room, "room", "", "Room; a session may omit it for its own")
	answer := &cobra.Command{Use: "answer ID TEXT", Short: "Answer a waiting question", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := call[contract.QuestionAnswerRequest, contract.QuestionAnswerResponse](cmd.Context(), get(), contract.MethodQuestionAnswer, contract.QuestionAnswerRequest{ID: contract.QuestionID(args[0]), Text: args[1]})
		return err
	}}
	withdraw := &cobra.Command{Use: "withdraw ID", Short: "Take back a waiting question you asked. Nobody is woken.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		_, err := call[contract.QuestionWithdrawRequest, contract.QuestionWithdrawResponse](cmd.Context(), get(), contract.MethodQuestionWithdraw, contract.QuestionWithdrawRequest{ID: contract.QuestionID(args[0])})
		return err
	}}
	c.AddCommand(ask, list, answer, withdraw)
	return c
}
