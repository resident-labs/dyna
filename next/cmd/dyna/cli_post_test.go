package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	for _, want := range []string{`dyna post --mention reviewer`, `@name`, `Without --mention, a post in your room goes to the owner.`} {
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

func TestPostNoMentionNote(t *testing.T) {
	const secretText = "Hey @secret-reviewer! Please check secret-token-42."

	t.Run("box without mention warns on stderr without changing stdout or echoing text", func(t *testing.T) {
		t.Setenv(cliScopeEnv, string(scopeBox))
		c := &postStubClient{parityClient: parityClient{postResp: contract.PostResponse{Event: "ev_10"}}}
		out, errOut, err := runPostCLI(c, "post", secretText)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if out != "ev_10\n" {
			t.Fatalf("stdout = %q, want %q", out, "ev_10\n")
		}
		if len(c.post.Mentions) != 0 || c.post.Text != secretText {
			t.Fatalf("post request altered: %+v", c.post)
		}
		for _, want := range []string{"--mention", "dyna post --mention NAME", "does not notify a session"} {
			if !strings.Contains(errOut, want) {
				t.Fatalf("stderr missing %q: %q", want, errOut)
			}
		}
		for _, leak := range []string{"secret-reviewer", "secret-token-42"} {
			if strings.Contains(errOut, leak) {
				t.Fatalf("stderr echoed private text %q: %q", leak, errOut)
			}
		}
		for _, claim := range []string{"Posted without", "Delivered", "was not sent"} {
			if strings.Contains(errOut, claim) {
				t.Fatalf("stderr made delivery/storage claim %q: %q", claim, errOut)
			}
		}
	})

	t.Run("box with client-id describes command rather than replayed post", func(t *testing.T) {
		t.Setenv(cliScopeEnv, string(scopeBox))
		c := &postStubClient{parityClient: parityClient{postResp: contract.PostResponse{Event: "ev_replay"}}}
		out, errOut, err := runPostCLI(c, "post", "--client-id", "cid_1", "Hey @reviewer!")
		if err != nil || out != "ev_replay\n" {
			t.Fatalf("out=%q err=%v", out, err)
		}
		if !strings.Contains(errOut, "omitted on this command") || strings.Contains(errOut, "Posted without") {
			t.Fatalf("unexpected replay note: %q", errOut)
		}
	})

	t.Run("box with mention stays quiet", func(t *testing.T) {
		t.Setenv(cliScopeEnv, string(scopeBox))
		c := &postStubClient{parityClient: parityClient{postResp: contract.PostResponse{Event: "ev_11"}}}
		out, errOut, err := runPostCLI(c, "post", "--mention", "reviewer", secretText)
		if err != nil || out != "ev_11\n" || errOut != "" {
			t.Fatalf("out=%q errOut=%q err=%v", out, errOut, err)
		}
	})

	t.Run("box with json stays quiet", func(t *testing.T) {
		t.Setenv(cliScopeEnv, string(scopeBox))
		c := &postStubClient{parityClient: parityClient{postResp: contract.PostResponse{Event: "ev_12", Seq: 3}}}
		out, errOut, err := runPostCLI(c, "post", "--json", secretText)
		if err != nil || errOut != "" {
			t.Fatalf("out=%q errOut=%q err=%v", out, errOut, err)
		}
		var got contract.PostResponse
		if err := json.Unmarshal([]byte(out), &got); err != nil || got.Event != "ev_12" {
			t.Fatalf("invalid json stdout %q: %v", out, err)
		}
	})

	t.Run("box with explicit room stays quiet", func(t *testing.T) {
		t.Setenv(cliScopeEnv, string(scopeBox))
		c := &postStubClient{parityClient: parityClient{postResp: contract.PostResponse{Event: "ev_13"}}}
		out, errOut, err := runPostCLI(c, "post", "--room", "other", "Hey @root!")
		if err != nil || out != "ev_13\n" || errOut != "" {
			t.Fatalf("out=%q errOut=%q err=%v", out, errOut, err)
		}
	})

	for _, scope := range []cliScope{scopeOwner, scopeAgent} {
		t.Run(string(scope)+" scope stays quiet", func(t *testing.T) {
			t.Setenv(cliScopeEnv, string(scope))
			c := &postStubClient{parityClient: parityClient{postResp: contract.PostResponse{Event: "ev_14"}}}
			out, errOut, err := runPostCLI(c, "post", "Hey @reviewer!")
			if err != nil || out != "ev_14\n" || errOut != "" {
				t.Fatalf("out=%q errOut=%q err=%v", out, errOut, err)
			}
		})
	}

	t.Run("owner socket flag overrides box detection", func(t *testing.T) {
		t.Setenv(cliScopeEnv, "")
		c := &postStubClient{parityClient: parityClient{postResp: contract.PostResponse{Event: "ev_15"}}}
		out, errOut, err := runPostCLI(c, "--socket", "/tmp/owner.sock", "post", "Hey @reviewer!")
		if err != nil || out != "ev_15\n" || errOut != "" {
			t.Fatalf("out=%q errOut=%q err=%v", out, errOut, err)
		}
	})

	t.Run("failed post does not print note", func(t *testing.T) {
		t.Setenv(cliScopeEnv, string(scopeBox))
		c := &postStubClient{err: errors.New("boom")}
		_, errOut, err := runPostCLI(c, "post", "Hey @reviewer!")
		if err == nil || errOut != "" {
			t.Fatalf("err=%v errOut=%q", err, errOut)
		}
	})
}

func TestLooksLikeMention(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"Hey @reviewer! Please review.", true},
		{"@reviewer please look", true},
		{"line one\n@review-lead done", true},
		{"cc (@parent)", true},
		{"ask @root:", true},
		{"ping @ses_01M9", true},
		{"plain text without at", false},
		{"email user@example.com", false},
		{"https://user@example.com/repo", false},
		{`escaped \@reviewer`, false},
		{"inline `@reviewer` code", false},
		{"```\n@reviewer\n```", false},
		{"install @types/node", false},
		{"just @ alone", false},
		{"double @@reviewer", false},
		{"punctuation @. and @-", false},
		{"weird @foo@bar", false},
	} {
		if got := looksLikeMention(tc.text); got != tc.want {
			t.Errorf("looksLikeMention(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}
