package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

type postStubClient struct {
	parityClient
	err error
}

func (c *postStubClient) Post(_ context.Context, req contract.PostRequest) (contract.PostResponse, error) {
	c.post = req
	if c.err != nil {
		return contract.PostResponse{}, c.err
	}
	return c.postResp, nil
}

func runPostCLI(c client, args ...string) (stdout, stderr string, err error) {
	root := &cobra.Command{Use: "dyna", SilenceUsage: true, SilenceErrors: true}
	var socket string
	root.PersistentFlags().StringVar(&socket, "socket", defaultSocket(), "Engine socket")
	var out, errBuf bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errBuf)
	addCLI(root, func() client { return c })
	root.SetArgs(args)
	err = root.Execute()
	return out.String(), errBuf.String(), err
}

func TestPostHelpByScope(t *testing.T) {
	helpOf := func(scope cliScope) string {
		root := newRootCmdForScope(scope)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"post", "--help"})
		if err := root.Execute(); err != nil {
			t.Fatalf("scope %s: %v", scope, err)
		}
		return out.String()
	}

	box := helpOf(scopeBox)
	for _, want := range []string{`dyna post --mention reviewer`, `@name`, `A post in your room that names no session goes to the user.`} {
		if !strings.Contains(box, want) {
			t.Fatalf("box post help missing %q:\n%s", want, box)
		}
	}

	owner := helpOf(scopeOwner)
	for _, want := range []string{`dyna post --room myroom --mention reviewer`, `@name`, `--mention`} {
		if !strings.Contains(owner, want) {
			t.Fatalf("owner post help missing %q:\n%s", want, owner)
		}
	}

	agent := helpOf(scopeAgent)
	if !strings.Contains(agent, "parent session") {
		t.Fatalf("agent post help should stay parent-only:\n%s", agent)
	}
	for _, forbidden := range []string{"--mention", "@name", "reviewer", "notify"} {
		if strings.Contains(agent, forbidden) {
			t.Fatalf("agent post help leaked %q:\n%s", forbidden, agent)
		}
	}
}
