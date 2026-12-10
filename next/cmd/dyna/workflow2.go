package main

import (
	"os"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

// workflow2Command is workflows v2 beside v1, until it replaces it: hidden, and used through the draft skill in room dyna.
func workflow2Command(get func() *socketClient) *cobra.Command {
	c := &cobra.Command{Use: "workflow2", Hidden: true, Short: "Workflows v2: scripts whose agents run in your own box"}
	var args, continued, clientID string
	run := &cobra.Command{Use: "run FILE", Short: "Run a workflow script in your box. Its result reaches you as an input.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, files []string) error {
		script, err := os.ReadFile(files[0])
		if err != nil {
			return err
		}
		return printCall[contract.Workflow2RunResponse](cmd, get(), contract.MethodWorkflow2Run, contract.Workflow2RunRequest{Script: string(script), Args: args, Continue: contract.WorkflowRunID(continued), ClientID: clientID})
	}}
	run.Flags().StringVar(&args, "args", "", "JSON the script reads as args")
	run.Flags().StringVar(&continued, "continue", "", "A run of yours to give this script as its next version: a live run runs it in place, an ended one opens again; finished agent nodes keep their results")
	run.Flags().StringVar(&clientID, "client-id", "", "Retry key: the same key returns the first run")
	var room, data, key string
	send := &cobra.Command{Use: "send NAME TEXT", Short: "Add an item to the inbox of the persistent run named NAME", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, a []string) error {
		return printCall[contract.Workflow2SendResponse](cmd, get(), contract.MethodWorkflow2Send, contract.Workflow2SendRequest{Room: contract.RoomID(room), Name: a[0], Text: a[1], Data: contract.JSONData(data), Key: key})
	}}
	send.Flags().StringVar(&room, "room", "", "Room; a session may omit it for its own")
	send.Flags().StringVar(&data, "data", "", "JSON the item carries")
	send.Flags().StringVar(&key, "key", "", "The item's key, such as a PR")
	var node string
	steer := &cobra.Command{Use: "steer RUN TEXT", Short: "Steer a run's running agents, or one with --node (key, label or agent name; an idle named agent reads it at its next turn)", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, a []string) error {
		return printCall[contract.Workflow2SteerResponse](cmd, get(), contract.MethodWorkflow2Steer, contract.Workflow2SteerRequest{Run: contract.WorkflowRunID(a[0]), Node: node, Text: a[1]})
	}}
	steer.Flags().StringVar(&node, "node", "", "Node key, label or named agent")
	stop := &cobra.Command{Use: "stop RUN", Short: "Stop a run, or one running node with --node, whose call then throws in the script", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, a []string) error {
		return printCall[contract.Workflow2StopResponse](cmd, get(), contract.MethodWorkflow2Stop, contract.Workflow2StopRequest{Run: contract.WorkflowRunID(a[0]), Node: node})
	}}
	stop.Flags().StringVar(&node, "node", "", "Node key, label or named agent")
	var session string
	list := &cobra.Command{Use: "list", Short: "List a room's runs: live first, then newest", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return printCall[contract.Workflow2ListResponse](cmd, get(), contract.MethodWorkflow2List, contract.Workflow2ListRequest{Room: contract.RoomID(room), Session: contract.SessionID(session)})
	}}
	list.Flags().StringVar(&room, "room", "", "Room; a session may omit it for its own")
	list.Flags().StringVar(&session, "session", "", "Only this owner session's runs")
	var items int
	var before string
	status := &cobra.Command{Use: "status RUN", Short: "Show one run, its nodes and its recent inbox items", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, a []string) error {
		return printCall[contract.Workflow2StatusResponse](cmd, get(), contract.MethodWorkflow2Status, contract.Workflow2StatusRequest{Run: contract.WorkflowRunID(a[0]), Items: items, Before: contract.WorkflowItemID(before)})
	}}
	status.Flags().IntVar(&items, "items", 0, "How many recent items (default 30, at most 200)")
	status.Flags().StringVar(&before, "before", "", "Items older than this item ID")
	nodeCmd := &cobra.Command{Use: "node RUN KEY", Short: "Show a node's prompt or command and its result", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, a []string) error {
		return printCall[contract.Workflow2NodeResponse](cmd, get(), contract.MethodWorkflow2Node, contract.Workflow2NodeRequest{Run: contract.WorkflowRunID(a[0]), Key: a[1]})
	}}
	c.AddCommand(run, send, steer, stop, list, status, nodeCmd)
	return c
}
