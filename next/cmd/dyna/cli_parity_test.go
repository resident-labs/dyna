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
	streamRoom      contract.RoomID
	roomPauseReq    contract.RoomPauseRequest
	discordSendReq  contract.DiscordSendRequest
}

func (p *parityClient) Events(_ context.Context, room contract.RoomID, _ int64, _ func(contract.Event) error) error {
	p.streamRoom = room
	return nil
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

	const parentNote = "Additional owner-only commands are hidden on the box socket. Room roots run them via the owner CLI on the engine host (see the dyna-admin skill)."
	const directNote = "This command uses the owner socket and cannot run on the box socket. Room roots run it via the owner CLI on the engine host (see the dyna-admin skill)."
	for _, tc := range []struct {
		paths []string
		want  string
	}{
		{[]string{"", "room", "room repo", "host", "session", "service", "pool"}, parentNote},
		{[]string{"room repo add", "room set", "account", "account list", "profile", "profile set", "session set-branch", "host set", "owner", "device", "connect", "agy", "vibe", "websearch", "addon", "room signing", "signing", "signing key"}, directNote},
		{[]string{"goal", "post", "pr", "room repo list", "engine", "proxy", "proxy reset", "web", "web search", "agy seed", "computer start", "subscription events"}, ""},
		{[]string{"host relocate-engine", "workflow", "workflow node", "op", "op list"}, ""},
	} {
		for _, path := range tc.paths {
			for _, scope := range []cliScope{scopeBox, scopeOwner, scopeAgent} {
				help := helpOf(scope, strings.Fields(path)...)
				if scope == scopeBox && tc.want != "" {
					if !strings.Contains(help, tc.want) || strings.Count(help, "dyna-admin") != 1 {
						t.Errorf("missing or repeated owner CLI guidance for %q:\n%s", path, help)
					}
				} else if strings.Contains(help, "dyna-admin") {
					t.Errorf("unexpected owner CLI guidance in %s help for %q:\n%s", scope, path, help)
				}
			}
		}
	}

	ownerTop := helpOf(scopeOwner)
	for _, want := range []string{"engine", "proxy", "account", "profile", "device", "post", "session"} {
		if !strings.Contains(ownerTop, want) {
			t.Fatalf("owner help missing %q:\n%s", want, ownerTop)
		}
	}

	for _, scope := range []cliScope{scopeBox, scopeAgent} {
		help := helpOf(scope, "context", "show")
		if strings.Contains(help, "preamble") != (scope == scopeBox) || strings.Contains(help, "skills") != (scope == scopeBox) {
			t.Fatalf("wrong prompt recovery help for %s: %s", scope, help)
		}
	}
	boxTop := helpOf(scopeBox)
	for _, hidden := range []string{"\n  engine ", "\n  proxy ", "\n  account ", "\n  profile ", "\n  device ", "\n  owner ", "\n  provider ", "\n  web "} {
		if strings.Contains(boxTop, hidden) {
			t.Fatalf("box help should hide %q:\n%s", strings.TrimSpace(hidden), boxTop)
		}
	}
	for _, visible := range []string{"Dyna agent harness", "commands", "post", "session", "goal", "pr", "issue", "search", "history", "transcript", "workflow", "bash"} {
		if !strings.Contains(boxTop, visible) {
			t.Fatalf("box help missing agent command %q:\n%s", visible, boxTop)
		}
	}
	if !strings.Contains(boxTop, "Search Dyna posts, sessions and rooms") {
		t.Fatalf("box help should distinguish internal dyna search:\n%s", boxTop)
	}
	// Owner-only subcommands and flags are hidden inside a box.
	if boxSession := helpOf(scopeBox, "session"); strings.Contains(boxSession, "set-branch") || strings.Contains(boxSession, "clear") || strings.Contains(boxSession, "set-account") {
		t.Fatalf("box session help should hide owner-only subcommands:\n%s", boxSession)
	}
	if boxRoom := helpOf(scopeBox, "room"); strings.Contains(boxRoom, "create") || strings.Contains(boxRoom, "delete") {
		t.Fatalf("box room help should hide owner-only subcommands:\n%s", boxRoom)
	}
	if repo := helpOf(scopeBox, "room", "repo"); !strings.Contains(repo, "\n  list ") || strings.Contains(repo, "\n  add ") || strings.Contains(repo, "\n  remove ") || strings.Contains(repo, "\n  ci ") {
		t.Fatalf("box repo help should show list only:\n%s", repo)
	}
	if host := helpOf(scopeBox, "host"); !strings.Contains(host, "\n  list ") || strings.Contains(host, "\n  add ") || strings.Contains(host, "\n  remove ") {
		t.Fatalf("box host help should hide owner-only subcommands:\n%s", host)
	}
	if boxPRTrack := helpOf(scopeBox, "pr", "track"); strings.Contains(boxPRTrack, "--session") || strings.Contains(boxPRTrack, "--room") {
		t.Fatalf("box pr track help should hide owner-only flags:\n%s", boxPRTrack)
	}
	if boxPost := helpOf(scopeBox, "post"); strings.Contains(boxPost, "(paths)") || strings.Contains(boxPost, "visualUpdate") || strings.Contains(boxPost, "--visual-reply") || !strings.Contains(boxPost, "--end-turn") {
		t.Fatalf("box post help should use CLI flags and hide owner-only --visual-reply:\n%s", boxPost)
	}
	if boxGrant := helpOf(scopeBox, "hostexec", "grant"); !strings.Contains(boxGrant, "--to") || strings.Contains(boxGrant, "--room") || strings.Contains(boxGrant, "owner only") {
		t.Fatalf("box hostexec grant help should keep --to (not owner-only) and hide --room:\n%s", boxGrant)
	}
	if agentPost := helpOf(scopeAgent, "post"); strings.Contains(agentPost, "--end-turn") || strings.Contains(agentPost, "--client-id") || strings.Contains(agentPost, "--mention") || strings.Contains(agentPost, "--home") || strings.Contains(agentPost, "--visual-reply") || strings.Contains(agentPost, "visual card") || !strings.Contains(agentPost, "--attach") {
		t.Fatalf("workflow agent post help should hide end-turn, client-id, routing flags and visual cards:\n%s", agentPost)
	}

	agentTop := helpOf(scopeAgent)
	for _, visible := range []string{"commands", "post", "session", "goal", "search", "history", "transcript"} {
		if !strings.Contains(agentTop, visible) {
			t.Fatalf("agent help missing read/post command %q:\n%s", visible, agentTop)
		}
	}
	for _, hidden := range []string{"\n  bash ", "\n  op ", "\n  engine ", "\n  web "} {
		if strings.Contains(agentTop, hidden) {
			t.Fatalf("agent help should hide non-read command %q:\n%s", strings.TrimSpace(hidden), agentTop)
		}
	}
	if !strings.Contains(ownerTop, "\n  web ") || !strings.Contains(ownerTop, "Open the web UI") {
		t.Fatalf("owner help should keep dyna web visible:\n%s", ownerTop)
	}
	if agentTask := helpOf(scopeAgent, "task"); !strings.Contains(agentTask, "list") || strings.Contains(agentTask, "start") || strings.Contains(agentTask, "cancel") {
		t.Fatalf("agent task help should show read-only list only:\n%s", agentTask)
	}
	if agentSession := helpOf(scopeAgent, "session"); !strings.Contains(agentSession, "\n  list ") || strings.Contains(agentSession, "\n  start ") || strings.Contains(agentSession, "\n  close ") {
		t.Fatalf("agent session help should show read-only session subcommands only:\n%s", agentSession)
	}
}

func TestBoxHelpIgnoresWebAndPreviouslyHiddenCommands(t *testing.T) {
	root := &cobra.Command{Use: "dyna", Long: "Existing description."}
	root.AddCommand(&cobra.Command{Use: "web"}, &cobra.Command{Use: "internal", Hidden: true})
	applyHelpScope(root, scopeBox)
	if root.Long != "Existing description." {
		t.Fatalf("unexpected owner guidance: %s", root.Long)
	}
}

func TestCommandsSearchRespectsScopeLocally(t *testing.T) {
	// Point DYNA_SOCKET at a nonexistent path to prove `dyna commands` makes zero engine requests.
	t.Setenv("DYNA_SOCKET", filepath.Join(t.TempDir(), "does-not-exist.sock"))
	run := func(scope cliScope, args ...string) (string, error) {
		root := newRootCmdForScope(scope)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(append([]string{"commands"}, args...))
		err := root.Execute()
		return out.String(), err
	}

	const footer = "Additional owner-only commands match on the engine host; room roots run dyna on the engine host (see dyna-admin)."
	for _, tc := range []struct {
		query      string
		ownerMatch bool
	}{
		{"room repo", true}, {"profile", true}, {"account", true}, {"session", true}, {"websearch", true}, {"signing key", true},
		{"host relocate-engine", false}, {"workflow node", false}, {"op list", false},
		{"history", false}, {"engine", false}, {"proxy", false}, {"web", false}, {"no-such-command", false},
	} {
		for _, scope := range []cliScope{scopeBox, scopeOwner, scopeAgent} {
			out, err := run(scope, tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if scope == scopeBox && tc.ownerMatch {
				if !strings.HasSuffix(out, footer+"\n") || strings.Count(out, "dyna-admin") != 1 {
					t.Errorf("box search for %q should end with a single owner hint: %q", tc.query, out)
				}
				for _, hidden := range []string{"room repo add", "room repo remove", "room repo ci", "account list", "profile set", "session set-branch", "websearch set-key", "signing key"} {
					if strings.Contains(out, "dyna "+hidden) {
						t.Errorf("box search for %q leaked %q", tc.query, hidden)
					}
				}
			} else if strings.Contains(out, "dyna-admin") {
				t.Errorf("unexpected owner hint in %s search for %q: %q", scope, tc.query, out)
			}
		}
	}

	// Owner sees owner-only subtrees (engine, web, session set-branch).
	ownerSession, err := run(scopeOwner, "SESSION")
	if err != nil {
		t.Fatalf("owner commands SESSION: %v", err)
	}
	for _, want := range []string{"dyna session start\t", "dyna session set-branch\t", "dyna session list\t"} {
		if !strings.Contains(ownerSession, want) {
			t.Fatalf("owner commands SESSION missing %q:\n%s", want, ownerSession)
		}
	}
	if ownerWeb, err := run(scopeOwner, "web"); err != nil || !strings.Contains(ownerWeb, "dyna web\t") || !strings.Contains(ownerWeb, "dyna web search\t") {
		t.Fatalf("owner commands web: err=%v out=%q", err, ownerWeb)
	}

	// Box hides owner-only subtrees and non-runnable group nodes.
	boxSession, err := run(scopeBox, "session")
	if err != nil {
		t.Fatalf("box commands session: %v", err)
	}
	if !strings.Contains(boxSession, "dyna session start\t") || !strings.Contains(boxSession, "dyna session list\t") {
		t.Fatalf("box commands session missing expected hits:\n%s", boxSession)
	}
	for _, forbidden := range []string{"dyna session\t", "dyna session set-branch", "dyna session clear", "dyna session set-account"} {
		if strings.Contains(boxSession, forbidden) {
			t.Fatalf("box commands session leaked %q:\n%s", forbidden, boxSession)
		}
	}
	for _, hiddenQuery := range []string{"engine", "proxy", "account", "web"} {
		if out, err := run(scopeBox, hiddenQuery); err != nil || strings.Contains(out, "dyna "+hiddenQuery) {
			t.Fatalf("box commands %s leaked hidden subtree: err=%v out=%q", hiddenQuery, err, out)
		}
	}
	if out, err := run(scopeBox, "Start", "Session"); err != nil || !strings.Contains(out, "dyna session start\t") {
		t.Fatalf("box commands Start Session: err=%v out=%q", err, out)
	}
	if out, err := run(scopeBox, "history"); err != nil || !strings.Contains(out, "dyna history\t") {
		t.Fatalf("box commands history: err=%v out=%q", err, out)
	} else {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if len([]rune(line)) > 160 {
				t.Fatalf("commands hit is not concise (%d runes): %q", len([]rune(line)), line)
			}
		}
	}

	// Workflow agent sees read-only commands and parent post only, never write commands or hidden subtrees.
	agentSession, err := run(scopeAgent, "session")
	if err != nil {
		t.Fatalf("agent commands session: %v", err)
	}
	if !strings.Contains(agentSession, "dyna session list\t") {
		t.Fatalf("agent commands session missing list:\n%s", agentSession)
	}
	for _, forbidden := range []string{"dyna session start", "dyna session close", "dyna session stop", "dyna session set-branch"} {
		if strings.Contains(agentSession, forbidden) {
			t.Fatalf("agent commands session leaked %q:\n%s", forbidden, agentSession)
		}
	}
	if out, err := run(scopeAgent, "web"); err != nil || strings.Contains(out, "dyna web") {
		t.Fatalf("agent commands web leaked hidden subtree: err=%v out=%q", err, out)
	}
	if _, err := run(scopeBox, "   "); err == nil {
		t.Fatal("blank query should fail")
	}
}

func TestHiddenWebSearchCLICompatibilityStillWorks(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "compat.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var got contract.WebSearchRequest
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/"+string(contract.MethodWebSearch) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(contract.WebSearchResponse{Provider: contract.WebSearchBrave, Results: []contract.WebSearchResult{}, Attempts: []contract.WebSearchAttempt{}})
	})}
	defer srv.Close()
	go func() { _ = srv.Serve(ln) }()

	for _, sc := range []cliScope{scopeOwner, scopeBox, scopeAgent} {
		root := newRootCmdForScope(sc)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"--socket", sock, "web", "search", "compat query", "--limit", "2"})
		if err := root.Execute(); err != nil {
			t.Fatalf("scope %s hidden dyna web search failed: %v (%s)", sc, err, out.String())
		}
		if got.Query != "compat query" || got.Limit != 2 || !strings.Contains(out.String(), `"provider":"brave"`) {
			t.Fatalf("scope %s unexpected result: req=%+v out=%q", sc, got, out.String())
		}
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
	// Default session list preserves the plain JSON array for existing callers.
	out, err := execParityCLI(p, "", "session", "list", "room_1")
	if err != nil {
		t.Fatalf("session list default: %v (%s)", err, out)
	}
	var listedArr []contract.SessionSummary
	if err := json.Unmarshal([]byte(out), &listedArr); err != nil || len(listedArr) != 1 || listedArr[0].ID != "ses_1" {
		t.Fatalf("session list default array %q: %v", out, err)
	}

	// --json returns the full response including the next pagination cursor.
	out, err = execParityCLI(p, "", "session", "list", "--parent", "ses_root", "--limit", "10", "--after", "ses_0", "--json")
	if err != nil {
		t.Fatalf("session list --json: %v (%s)", err, out)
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
	// Default session start preserves plain session ID output.
	out, err = execParityCLI(p, "", "session", "start", "--name", "worker", "--profile", "astra", "--client-id", "start_1", "--brief-file", briefPath)
	if err != nil {
		t.Fatalf("session start default: %v (%s)", err, out)
	}
	if p.start.ClientID != "start_1" || p.start.Brief != "detailed brief" || strings.TrimSpace(out) != "ses_2" {
		t.Fatalf("session start default mismatch: req=%+v out=%q", p.start, out)
	}
	// --json returns full {session, box}.
	out, err = execParityCLI(p, "", "session", "start", "--name", "worker", "--profile", "astra", "--json")
	if err != nil {
		t.Fatalf("session start --json: %v (%s)", err, out)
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
		eventsResp: contract.EventsListResponse{
			Events:   []contract.Event{{Seq: 7, ID: "ev_7", Body: contract.PostCreated{Text: "hello"}}},
			Receipts: map[int64][]contract.PostReceipt{11: {{Session: "ses_1", Name: "worker", State: "read"}}},
		},
	}
	p.submitResp = contract.OpSubmitResponse{Operation: contract.Operation{ID: "op_1", State: contract.OpDone, Result: &contract.OpResult{Output: "opened"}}}

	out, err := execParityCLI(p, "", "room", "log", "--after-seq", "5", "--home", "dm:ses_1", "--limit", "3", "--type", "post.created", "--json")
	if err != nil {
		t.Fatalf("room log after-seq: %v (%s)", err, out)
	}
	if p.eventsReq.Room != "" || p.eventsReq.AfterSeq != 5 || p.eventsReq.BeforeSeq != 0 || p.eventsReq.Event != "" || p.eventsReq.Home == nil || p.eventsReq.Home.Kind != contract.ConversationDM || p.eventsReq.Home.Session != "ses_1" || p.eventsReq.Limit != 3 || !reflect.DeepEqual(p.eventsReq.Types, []contract.EventType{"post.created"}) {
		t.Fatalf("room log after-seq req: %+v", p.eventsReq)
	}
	if _, err := execParityCLI(p, "", "room", "log", "--before-seq", "10", "--limit", "5"); err != nil || p.eventsReq.BeforeSeq != 10 || p.eventsReq.AfterSeq != 0 || p.eventsReq.Limit != 5 {
		t.Fatalf("room log before-seq: err=%v req=%+v", err, p.eventsReq)
	}
	if _, err := execParityCLI(p, "", "room", "log", "--event", "ev_7"); err != nil || p.eventsReq.Event != "ev_7" || p.eventsReq.AfterSeq != 0 || p.eventsReq.BeforeSeq != 0 || p.eventsReq.Home != nil {
		t.Fatalf("room log --event: err=%v req=%+v", err, p.eventsReq)
	}

	// --receipt-seq prints receipts JSON even without --json.
	out, err = execParityCLI(p, "", "room", "log", "--receipt-seq", "11")
	if err != nil {
		t.Fatalf("room log --receipt-seq: %v (%s)", err, out)
	}
	var receipts map[int64][]contract.PostReceipt
	if err := json.Unmarshal([]byte(out), &receipts); err != nil || len(receipts[11]) != 1 || receipts[11][0].Session != "ses_1" {
		t.Fatalf("room log receipts output %q: %v", out, err)
	}

	// --follow rejects unsupported filters instead of silently dropping them on stream.
	for _, bad := range [][]string{
		{"room", "log", "r", "--follow", "--type", "post.created"},
		{"room", "log", "r", "--follow", "--receipt-seq", "11"},
		{"room", "log", "r", "--follow", "--home", "dm:ses_1"},
	} {
		if _, err := execParityCLI(p, "", bad...); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}

	// --follow resolves canonical room ID from events when ROOM is omitted, or defaults to "here" when initial page is empty.
	pStream := &parityClient{
		eventsResp: contract.EventsListResponse{Events: []contract.Event{{Seq: 7, ID: "ev_7", Room: "room_01CANON", Body: contract.PostCreated{Text: "hello"}}}},
	}
	if _, err := execParityCLI(pStream, "", "room", "log", "--follow"); err != nil || pStream.streamRoom != "room_01CANON" {
		t.Fatalf("room log --follow omitted room: err=%v streamRoom=%q", err, pStream.streamRoom)
	}
	pStreamEmpty := &parityClient{}
	if _, err := execParityCLI(pStreamEmpty, "", "room", "log", "--follow", "--after-seq", "99"); err != nil || pStreamEmpty.streamRoom != "here" {
		t.Fatalf("room log --follow --after-seq with empty page: err=%v streamRoom=%q", err, pStreamEmpty.streamRoom)
	}
	if _, err := execParityCLI(pStreamEmpty, "", "room", "log", "dyna", "--follow"); err != nil || pStreamEmpty.streamRoom != "dyna" {
		t.Fatalf("room log --follow by name: err=%v streamRoom=%q", err, pStreamEmpty.streamRoom)
	}

	// context show accepts optional SECTION.
	if _, err := execParityCLI(p, "", "context", "show"); err != nil {
		t.Fatalf("context show without section: %v", err)
	}

	if _, err := execParityCLI(p, "", "room", "pause"); err != nil || !p.roomPauseReq.Paused || p.roomPauseReq.Room != "" {
		t.Fatalf("room pause optional room: err=%v req=%+v", err, p.roomPauseReq)
	}

	// pr open/stack --json still returns an error when the operation failed.
	p.submitResp = contract.OpSubmitResponse{Operation: contract.Operation{ID: "op_fail", State: contract.OpFailed, Result: &contract.OpResult{ExitCode: 1, Error: "branch not pushed"}}}
	if failOut, err := execParityCLI(p, "", "pr", "open", "--title", "bad", "--json"); err == nil || !strings.Contains(failOut, "branch not pushed") {
		t.Fatalf("pr open --json must fail on OpFailed while printing JSON: err=%v out=%q", err, failOut)
	}
	if failOut, err := execParityCLI(p, "", "pr", "stack", "1", "2", "--json"); err == nil || !strings.Contains(failOut, "branch not pushed") {
		t.Fatalf("pr stack --json must fail on OpFailed while printing JSON: err=%v out=%q", err, failOut)
	}
	p.submitResp = contract.OpSubmitResponse{Operation: contract.Operation{ID: "op_1", State: contract.OpDone, Result: &contract.OpResult{Output: "opened"}}}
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
		{"", []string{"transcript"}, `/v1/transcript.digest {"session":""}`},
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
	if len(seen) != 3 || seen[0] != `/v1/question.ask {"text":"what color?","meanwhile":"testing"}` || seen[1] != `/v1/workflow.run {"script":"export default function() { return 1; }\n"}` || seen[2] != `/v1/transcript.digest {"session":""}` {
		t.Fatalf("unexpected requests: %v", seen)
	}
}

func TestContextShowOnlyRequestsPromptSectionsExplicitly(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "cli.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(contract.ContextSnapshotResponse{Sections: []contract.ContextSection{{Text: r.URL.Path + " " + string(body)}}})
	})}
	defer srv.Close()
	go func() { _ = srv.Serve(ln) }()
	for _, tc := range []struct{ args, want string }{
		{"context show", `/v1/context.snapshot {}`},
		{"context show dyna_room", `/v1/context.snapshot {"section":"dyna_room"}`},
		{"context show preamble", `/v1/context.prompt {"section":"preamble"}`},
		{"context show skills", `/v1/context.prompt {"section":"skills"}`},
	} {
		cmd := newRootCmdForScope(scopeBox)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"--socket", socket}, strings.Fields(tc.args)...))
		if err := cmd.Execute(); err != nil || out.String() != tc.want+"\n" {
			t.Fatalf("%s: %q, %v", tc.args, out.String(), err)
		}
	}
}
