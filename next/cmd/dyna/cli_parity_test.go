package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/spf13/cobra"
)

type parityClient struct {
	fakeClient
	sessionListReq  contract.SessionListRequest
	sessionListResp contract.SessionListResponse
	sessionStartRes contract.SessionStartResponse
	goalDoneResp    contract.GoalDoneResponse
	postResp        contract.PostResponse
	eventsReq       contract.EventsListRequest
	eventsResp      contract.EventsListResponse
	roomPauseReq    contract.RoomPauseRequest
	discordSendReq  contract.DiscordSendRequest
}

func (p *parityClient) SessionList(_ context.Context, q contract.SessionListRequest) (contract.SessionListResponse, error) {
	p.sessionListReq = q
	return p.sessionListResp, nil
}
func (p *parityClient) SessionStart(_ context.Context, q contract.SessionStartRequest) (contract.SessionStartResponse, error) {
	p.start = q
	return p.sessionStartRes, nil
}
func (p *parityClient) GoalDone(_ context.Context, q contract.GoalDoneRequest) (contract.GoalDoneResponse, error) {
	p.goalDone = q
	return p.goalDoneResp, nil
}
func (p *parityClient) Post(_ context.Context, q contract.PostRequest) (contract.PostResponse, error) {
	p.post = q
	return p.postResp, nil
}
func (p *parityClient) EventsList(_ context.Context, q contract.EventsListRequest) (contract.EventsListResponse, error) {
	p.eventsReq = q
	return p.eventsResp, nil
}
func (p *parityClient) RoomPause(_ context.Context, q contract.RoomPauseRequest) (contract.RoomPauseResponse, error) {
	p.roomPauseReq = q
	return contract.RoomPauseResponse{}, nil
}
func (p *parityClient) DiscordSend(_ context.Context, q contract.DiscordSendRequest) (contract.DiscordSendResponse, error) {
	p.discordSendReq = q
	return contract.DiscordSendResponse{Messages: []string{"msg_1"}}, nil
}

func execParityCLI(p *parityClient, stdin string, args ...string) (string, error) {
	root := &cobra.Command{Use: "dyna", SilenceUsage: true, SilenceErrors: true}
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(strings.NewReader(stdin))
	addCLI(root, func() client { return p })
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func TestCLIScopeHelpHidesOwnerCommandsInBoxAndAgentScopes(t *testing.T) {
	helpOf := func(scope cliScope, args ...string) string {
		root := newRootCmdForScope(scope)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(append(args, "--help"))
		if err := root.Execute(); err != nil {
			t.Fatalf("scope %s %v: %v", scope, args, err)
		}
		return out.String()
	}

	ownerTop := helpOf(scopeOwner)
	for _, want := range []string{"engine", "proxy", "account", "profile", "device", "post", "session"} {
		if !strings.Contains(ownerTop, want) {
			t.Fatalf("owner help missing %q:\n%s", want, ownerTop)
		}
	}

	boxTop := helpOf(scopeBox)
	for _, hidden := range []string{"\n  engine ", "\n  proxy ", "\n  account ", "\n  profile ", "\n  device ", "\n  owner ", "\n  provider "} {
		if strings.Contains(boxTop, hidden) {
			t.Fatalf("box help should hide %q:\n%s", strings.TrimSpace(hidden), boxTop)
		}
	}
	for _, visible := range []string{"post", "session", "goal", "pr", "issue", "search", "history", "transcript", "workflow", "bash"} {
		if !strings.Contains(boxTop, visible) {
			t.Fatalf("box help missing agent command %q:\n%s", visible, boxTop)
		}
	}
	// Owner-only subcommands and flags are hidden inside a box.
	if boxSession := helpOf(scopeBox, "session"); strings.Contains(boxSession, "set-branch") || strings.Contains(boxSession, "clear") || strings.Contains(boxSession, "set-account") {
		t.Fatalf("box session help should hide owner-only subcommands:\n%s", boxSession)
	}
	if boxRoom := helpOf(scopeBox, "room"); strings.Contains(boxRoom, "create") || strings.Contains(boxRoom, "delete") {
		t.Fatalf("box room help should hide owner-only subcommands:\n%s", boxRoom)
	}
	if boxPRTrack := helpOf(scopeBox, "pr", "track"); strings.Contains(boxPRTrack, "--session") || strings.Contains(boxPRTrack, "--room") {
		t.Fatalf("box pr track help should hide owner-only flags:\n%s", boxPRTrack)
	}

	agentTop := helpOf(scopeAgent)
	for _, visible := range []string{"post", "session", "goal", "search", "history", "transcript"} {
		if !strings.Contains(agentTop, visible) {
			t.Fatalf("agent help missing read/post command %q:\n%s", visible, agentTop)
		}
	}
	for _, hidden := range []string{"\n  bash ", "\n  op ", "\n  engine "} {
		if strings.Contains(agentTop, hidden) {
			t.Fatalf("agent help should hide non-read command %q:\n%s", strings.TrimSpace(hidden), agentTop)
		}
	}
	if agentTask := helpOf(scopeAgent, "task"); !strings.Contains(agentTask, "list") || strings.Contains(agentTask, "start") || strings.Contains(agentTask, "cancel") {
		t.Fatalf("agent task help should show read-only list only:\n%s", agentTask)
	}
	if agentSession := helpOf(scopeAgent, "session"); !strings.Contains(agentSession, "\n  list ") || strings.Contains(agentSession, "\n  start ") || strings.Contains(agentSession, "\n  close ") {
		t.Fatalf("agent session help should show read-only session subcommands only:\n%s", agentSession)
	}
}

func TestPostParityFlagsStdinAndJSON(t *testing.T) {
	p := &parityClient{postResp: contract.PostResponse{Event: "ev_42", Seq: 9, EndedTurn: "turn_1"}}
	out, err := execParityCLI(p, "from stdin\n", "post", "-", "--end-turn", "--reply-to", "ev_1", "--home", "dm", "--visual-reply", "ev_v", "--client-id", "cid_1", "--mention", "alice", "--json")
	if err != nil {
		t.Fatalf("post: %v (%s)", err, out)
	}
	if p.post.Text != "from stdin" || !p.post.EndTurn || p.post.ReplyTo != "ev_1" || p.post.Home != (contract.Conversation{Kind: contract.ConversationDM}) || p.post.VisualReply != "ev_v" || p.post.ClientID != "cid_1" || !reflect.DeepEqual(p.post.Mentions, []string{"alice"}) {
		t.Fatalf("unexpected post request: %+v", p.post)
	}
	var got contract.PostResponse
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("invalid json %q: %v", out, err)
	}
	if got.Event != "ev_42" || got.Seq != 9 || got.EndedTurn != "turn_1" {
		t.Fatalf("unexpected post json: %+v", got)
	}

	// Omitted positional TEXT reads piped stdin automatically.
	p2 := &parityClient{postResp: contract.PostResponse{Event: "ev_43"}}
	out2, err := execParityCLI(p2, "piped body\n", "post", "--home", `{"kind":"dm","session":"ses_9"}`)
	if err != nil {
		t.Fatalf("piped post: %v (%s)", err, out2)
	}
	if p2.post.Text != "piped body" || p2.post.Home != (contract.Conversation{Kind: contract.ConversationDM, Session: "ses_9"}) || strings.TrimSpace(out2) != "ev_43" {
		t.Fatalf("piped post mismatch: req=%+v out=%q", p2.post, out2)
	}

	if _, err := execParityCLI(&parityClient{}, "", "post", "hi", "--home", "bogus"); err == nil {
		t.Fatal("expected invalid --home error")
	}
}

func TestSessionListAndStartParity(t *testing.T) {
	p := &parityClient{
		sessionListResp: contract.SessionListResponse{
			Sessions: []contract.SessionSummary{{ID: "ses_1", Name: "lead"}},
			Next:     "ses_1",
		},
		sessionStartRes: contract.SessionStartResponse{Session: "ses_2", Box: "box_2"},
	}
	out, err := execParityCLI(p, "", "session", "list", "--parent", "ses_root", "--limit", "10", "--after", "ses_0")
	if err != nil {
		t.Fatalf("session list: %v (%s)", err, out)
	}
	if p.sessionListReq != (contract.SessionListRequest{Parent: "ses_root", Limit: 10, After: "ses_0"}) {
		t.Fatalf("session list req: %+v", p.sessionListReq)
	}
	var listed contract.SessionListResponse
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("session list json %q: %v", out, err)
	}
	if len(listed.Sessions) != 1 || listed.Sessions[0].ID != "ses_1" || listed.Next != "ses_1" {
		t.Fatalf("session list resp: %+v", listed)
	}

	briefPath := filepath.Join(t.TempDir(), "brief.md")
	if err := os.WriteFile(briefPath, []byte("detailed brief"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err = execParityCLI(p, "", "session", "start", "--name", "worker", "--profile", "astra", "--client-id", "start_1", "--brief-file", briefPath)
	if err != nil {
		t.Fatalf("session start: %v (%s)", err, out)
	}
	if p.start.ClientID != "start_1" || p.start.Brief != "detailed brief" {
		t.Fatalf("session start req: %+v", p.start)
	}
	var started contract.SessionStartResponse
	if err := json.Unmarshal([]byte(out), &started); err != nil {
		t.Fatalf("session start json %q: %v", out, err)
	}
	if started.Session != "ses_2" || started.Box != "box_2" {
		t.Fatalf("session start resp: %+v", started)
	}
}

func TestGoalDoneOutputsResponseAndReadsStdin(t *testing.T) {
	p := &parityClient{goalDoneResp: contract.GoalDoneResponse{CompletedTurn: "turn_99"}}
	out, err := execParityCLI(p, "all checks green\n", "goal", "done", "g1673")
	if err != nil {
		t.Fatalf("goal done: %v (%s)", err, out)
	}
	if p.goalDone != (contract.GoalDoneRequest{Goal: "g1673", Summary: "all checks green"}) {
		t.Fatalf("goal done req: %+v", p.goalDone)
	}
	var got contract.GoalDoneResponse
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("goal done json %q: %v", out, err)
	}
	if got.CompletedTurn != "turn_99" {
		t.Fatalf("goal done resp: %+v", got)
	}
}

func TestRoomLogAndPRAndHostexecParity(t *testing.T) {
	p := &parityClient{
		eventsResp: contract.EventsListResponse{Events: []contract.Event{{Seq: 7, ID: "ev_7", Body: contract.PostCreated{Text: "hello"}}}},
	}
	p.submitResp = contract.OpSubmitResponse{Operation: contract.Operation{ID: "op_1", State: contract.OpDone, Result: &contract.OpResult{Output: "opened"}}}

	out, err := execParityCLI(p, "", "room", "log", "--after-seq", "5", "--before-seq", "10", "--event", "ev_7", "--home", "feed", "--limit", "3", "--receipt-seq", "11,12", "--type", "post.created", "--json")
	if err != nil {
		t.Fatalf("room log: %v (%s)", err, out)
	}
	if p.eventsReq.Room != "" || p.eventsReq.AfterSeq != 5 || p.eventsReq.BeforeSeq != 10 || p.eventsReq.Event != "ev_7" || p.eventsReq.Home == nil || p.eventsReq.Home.Kind != contract.ConversationFeed || p.eventsReq.Limit != 3 || !reflect.DeepEqual(p.eventsReq.ReceiptSeqs, []int64{11, 12}) || !reflect.DeepEqual(p.eventsReq.Types, []contract.EventType{"post.created"}) {
		t.Fatalf("room log req: %+v", p.eventsReq)
	}

	if _, err := execParityCLI(p, "", "room", "pause"); err != nil || !p.roomPauseReq.Paused || p.roomPauseReq.Room != "" {
		t.Fatalf("room pause optional room: err=%v req=%+v", err, p.roomPauseReq)
	}

	out, err = execParityCLI(p, "stdin pr body", "pr", "open", "--title", "feat: parity", "--body-file", "-", "--client-id", "pr_1", "--json")
	if err != nil {
		t.Fatalf("pr open: %v (%s)", err, out)
	}
	if p.submit.ClientID != "pr_1" {
		t.Fatalf("pr open clientId: %+v", p.submit)
	}
	args, ok := p.submit.Operation.Args.(contract.PrOpenArgs)
	if !ok || args.Body != "stdin pr body" || args.Title != "feat: parity" {
		t.Fatalf("pr open args: %#v", p.submit.Operation.Args)
	}

	out, err = execParityCLI(p, "", "hostexec", "grant", "--host", "desktop", "--host", "hermeslab", "--reason", "test", "--client-id", "hg_1", "--json")
	if err != nil {
		t.Fatalf("hostexec grant: %v (%s)", err, out)
	}
	hg, ok := p.submit.Operation.Args.(contract.HostexecGrantArgs)
	if !ok || p.submit.ClientID != "hg_1" || !reflect.DeepEqual(hg.Hosts, []contract.HostName{"desktop", "hermeslab"}) {
		t.Fatalf("hostexec grant args: %#v clientId=%q", p.submit.Operation.Args, p.submit.ClientID)
	}

	out, err = execParityCLI(p, "discord body\n", "discord", "send", "chan_1", "--reply-to", "msg_0", "--attach", "shot.png")
	if err != nil {
		t.Fatalf("discord send: %v (%s)", err, out)
	}
	if p.discordSendReq.Channel != "chan_1" || p.discordSendReq.Text != "discord body" || p.discordSendReq.ReplyTo != "msg_0" || len(p.discordSendReq.Attachments) != 1 || p.discordSendReq.Attachments[0].Name != "shot.png" {
		t.Fatalf("discord send req: %+v", p.discordSendReq)
	}
}

func TestQuestionAndWorkflowReadStdin(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.URL.Path+" "+strings.TrimSpace(string(body)))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	// Use a Unix socket server matching socketClient.
	sock := filepath.Join(t.TempDir(), "dyna.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: srv.Config.Handler}
	defer s.Close()
	go func() { _ = s.Serve(ln) }()

	for _, tc := range []struct {
		stdin string
		args  []string
		want  string
	}{
		{"what color?\n", []string{"question", "ask", "--meanwhile", "testing"}, `/v1/question.ask {"text":"what color?","meanwhile":"testing"}`},
		{"export default function() { return 1; }\n", []string{"workflow", "run", "-"}, `/v1/workflow.run {"script":"export default function() { return 1; }\n"}`},
	} {
		root := newRootCmdForScope(scopeOwner)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetIn(strings.NewReader(tc.stdin))
		root.SetArgs(append([]string{"--socket", sock}, tc.args...))
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v (%s)", tc.args, err, out.String())
		}
	}
	if len(seen) != 2 || seen[0] != `/v1/question.ask {"text":"what color?","meanwhile":"testing"}` || seen[1] != `/v1/workflow.run {"script":"export default function() { return 1; }\n"}` {
		t.Fatalf("unexpected requests: %v", seen)
	}
}
