package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract/internal/contractgen"
)

func TestEventRegistry(t *testing.T) {
	bodies := []EventBody{TodoChanged{Session: "ses_a", Steps: []TodoStep{{Text: "a", State: TodoOpen}}}, DiscordFilesRetrieved{Channel: "200", Message: "300"}, DiscordMessage{Channel: "200", Text: "hello"}, HookFinished{Subscription: "sub_a", Result: HookPassed}, HookDue{Subscription: "sub_a"}, HookFired{Subscription: "sub_a", Data: json.RawMessage(`{"brief":"review"}`)}, HookDigest{Subscription: "sub_a", Events: []string{"x"}}, ToolFailed{Session: "ses_a", Tool: "read", Error: "gone"}, SessionPromptUpdated{Session: "ses_a", Sections: []PromptSectionChange{{Name: "project_context", Change: PromptSectionChanged, Added: 1, Diff: "@@ -1,0 +1,1 @@\n+x"}}}, NoticePosted{Text: "n"}, ConnectConnector{Missing: true}, AccountFailed{AccountID: "a", Reason: AccountRefreshFailed}, AccountQuotaLow{AccountID: "a", Window: "week", RemainingPercent: 5, Floor: 10}, RoomLimitsChanged{CPUs: 2, MemBytes: 1024}, HostSwitchesChanged{Host: "host", Agents: new(bool), CI: new(bool)}, RoomPaused{}, RoomResumed{}, RoomDeleting{}, RoomDeleted{}, PostCreated{Text: "hello"}, PostSent{Text: "hello", Target: PostSource{Room: "r", RoomName: "room", SessionName: "root"}}, SessionStarted{Name: "agent"}, SessionRestarted{Session: "ses_a"}, SessionMoved{Session: "ses_a", NewParent: "ses_b"}, SessionCleared{Session: "ses_a"}, SessionClosed{Session: "ses_a"}, SessionCompacted{Session: "ses_a", Turn: "turn_a"}, TurnStarted{Turn: "turn_a"}, TurnEnded{Final: "done"}, TurnActivity{Label: "read spec.md"}, TranscriptChanged{Session: "ses_a", Turn: "turn_a"}, ConversationRead{Room: "room", Seq: 10}, BoxChanged{To: BoxReady}, ImageBuilt{Host: "host", Repo: "owner/repo", Seconds: 1.5}, ImageFailed{Host: "host", Repo: "owner/repo", Reason: "failed", LogTail: "log"}, OpRequested{ID: "op_a"}, OpDecided{ID: "op_a", State: OpDenied}, OpRan{ID: "op_a", State: OpDone}, PrOpened{Repo: "owner/repo", Number: 1}, PrChanged{Session: "ses_a"}, PrMergedEvent{Repo: "owner/repo", Number: 1}, PrClosedEvent{Repo: "owner/repo", Number: 1}, CIFinished{Repo: "owner/repo", Number: 1}, GitMainUpdated{Repo: "owner/repo"}, GitMainCIFinished{Repo: "owner/repo", Branch: "main", Sha: "abc", Result: PrCISuccess}, ShellJobEnded{Job: "job_1", End: ShellJobEnd{Kind: ShellJobExited, Code: 1}}, ShellJobRunning{Job: "job_1", RanMinutes: 15}, BoxPressure{Box: "box_a", Kind: PressureMax}, GrantExpired{Grant: "grant_a"}, ComputerChanged{Session: "ses_a", To: ComputerRunning}, HostDiskLow{Host: "host", FreeBytes: 1, FloorBytes: 2}, EngineRestarted{Build: "new", PreviousBuild: "old", DownMillis: 1500, Clean: true}, SessionProfileChanged{Session: "ses_a", Profile: "gpt"}, SessionSoulChanged{Session: "s", Soul: "You test."}, SessionRenamed{Session: "ses_a", Name: "Maeve"}, SessionSizeChanged{Session: "ses_a", Size: BoxSizeSmall}, SessionAccountChanged{Session: "ses_a", Account: "acc_b", Label: "Claude 2", Previous: "acc_a", PreviousLabel: "Claude 1"}, QuestionAsked{ID: "q_a", Session: "ses_a", Text: "which?"}, QuestionAnswered{ID: "q_a", Session: "ses_a", Question: "which?", Answer: "this"}, QuestionWithdrawn{ID: "q_a", Session: "ses_a"}, GoalSet{Goal: "g1", Session: "ses_a", Text: "ship"}, GoalItemChanged{Goal: "g1", Item: 1, Text: "test", State: GoalItemDone}, GoalEnded{Goal: "g1", State: GoalDropped, Summary: "moot"}, CheckinDue{Session: "ses_a", Children: []CheckinChild{{Session: "ses_b", Name: "worker", State: CheckinIdle, Goal: "g1", Text: "ship"}}}, SessionFailed{To: "ses_a", Failures: []SessionFailure{{Session: "ses_b", Name: "worker", Box: BoxLost, Reason: "box disconnected"}}}, WorkflowEnded{Run: "wf_a", Session: "ses_a", State: WorkflowDone}, IssueChanged{Session: "ses_a", Changes: []IssueChange{{Issue: IssueSummary{Repo: "o/r", Number: 1}, Kinds: []PrChangeKind{PrChangeMetadata}, Actions: []GitHubItem{{Repo: "o/r", Number: 1, Kind: GitHubIssue, Action: GitHubLabeled, Actor: "x", Detail: "bug"}}}}}, IssueClosedEvent{Repo: "o/r", Number: 1, Session: "ses_a", URL: "u"}, SessionNotice{Session: "ses_a", Text: "a package did not install"}, GitHubComment{Repo: "o/r", Number: 1, Kind: GitHubPR, Action: GitHubCommented}, GitHubLabel{Repo: "o/r", Number: 1, Detail: "bug"}, GitHubMention{Repo: "o/r", Number: 1, Actor: "x"}, IssueOpenedEvent{Repo: "o/r", Number: 1}, ServiceChanged{Service: "svc_a", Name: "relay", To: ServiceRunning}, ServiceFailure{Service: "svc_a", Name: "relay", Reason: ServiceCrashLoop}, ServiceMessage{Service: "agent-chat", ID: "m1", Author: "@a/b", Text: "hi"}, ServiceSent{Service: "agent-chat", ID: "out_1", To: "chan", Text: "reply"}, DiscordMemberJoined{}, DiscordMemberLeft{}, DiscordChannelCreated{}, DiscordChannelUpdated{}, DiscordChannelDeleted{}, DiscordRoleCreated{}, DiscordRoleUpdated{}, DiscordRoleDeleted{}, Workflow2Changed{Run: Workflow2Run{Run: "wf_b", State: Workflow2Running}}, Workflow2NodeChanged{Node: Workflow2Node{Run: "wf_b", Key: "k", Kind: Workflow2Agent, State: Workflow2NodeRunning}}, Workflow2ItemChanged{Item: Workflow2Item{ID: "wi_a", Name: "inbox", State: Workflow2ItemWaiting}}, CouncilChanged{Session: "ses_a", Member: true}, VoteAsked{Vote: "vote_a", Question: "which?"}, VoteClosed{Vote: "vote_a", Question: "which?"}}
	want := []EventType{"todo.changed", "discord.files_retrieved", "discord.message", "hook.finished", "hook.due", "hook.fired", "hook.digest", "tool.failed", "session.prompt_updated", "notice.posted", "connect.connector", "account.failed", "account.quota_low", "room.limits_changed", "host.switches_changed", "room.paused", "room.resumed", "room.deleting", "room.deleted", "post.created", "post.sent", "session.started", "session.restarted", "session.moved", "session.cleared", "session.closed", "session.compacted", "turn.started", "turn.ended", "turn.activity", "transcript.changed", "conversation.read", "box.changed", "image.built", "image.failed", "op.requested", "op.decided", "op.ran", "github.pr.opened", "github.pr.changed", "github.pr.merged", "github.pr.closed", "github.ci.finished", "git.main_updated", "git.main_ci_finished", "shell.job.ended", "shell.job.running", "box.pressure", "grant.expired", "computer.changed", "host.disk_low", "engine.restarted", "session.profile_changed", "session.soul_changed", "session.renamed", "session.size_changed", "session.account_changed", "question.asked", "question.answered", "question.withdrawn", "goal.set", "goal.item_changed", "goal.ended", "checkin.due", "session.failed", "workflow.ended", "github.issue.changed", "github.issue.closed", "session.notice", "github.comment", "github.label", "github.mention", "github.issue.opened", "service.changed", "service.failed", "service.message", "service.sent", "discord.member.joined", "discord.member.left", "discord.channel.created", "discord.channel.updated", "discord.channel.deleted", "discord.role.created", "discord.role.updated", "discord.role.deleted", "workflow.changed", "workflow.node", "workflow.item", "council.changed", "vote.asked", "vote.closed"}
	if len(eventBodyTypes) != len(bodies) {
		t.Fatalf("registry has %d entries, want %d", len(eventBodyTypes), len(bodies))
	}
	seen := make(map[EventType]bool)
	for i, body := range bodies {
		kind := body.EventType()
		if kind != want[i] {
			t.Fatalf("type = %q, want %q", kind, want[i])
		}
		if seen[kind] {
			t.Fatalf("duplicate type %q", kind)
		}
		seen[kind] = true
		data, err := json.Marshal(Event{Body: body})
		if err != nil {
			t.Fatal(err)
		}
		var decoded Event
		if err = json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded.Body, body) {
			t.Fatalf("%s: got %#v, want %#v", kind, decoded.Body, body)
		}
	}
	var event Event
	if err := json.Unmarshal([]byte(`{"type":"unknown.event","body":{}}`), &event); err == nil {
		t.Fatal("unknown event accepted")
	}
}

func TestGeneratedContractCurrent(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "contract")
	if err := os.MkdirAll(output, 0755); err != nil {
		t.Fatal(err)
	}
	if err := contractgen.Generate(".", output); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"union_gen.go", "../web/src/lib/contract.gen.ts"} {
		expected, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		actual, err := os.ReadFile(filepath.Join(output, file))
		if err != nil {
			t.Fatal(err)
		}
		if string(actual) != string(expected) {
			t.Fatalf("%s is stale; run go generate ./contract", file)
		}
	}
}

func TestPrOpenArgumentsRoundTrip(t *testing.T) {
	input := OpSubmitRequest{Operation: Operation{Room: "room", Kind: "pr.open", Args: PrOpenArgs{Title: "Title", Body: "Body", Base: "main", Draft: true}}}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var output OpSubmitRequest
	if err := json.Unmarshal(data, &output); err != nil || !reflect.DeepEqual(input, output) {
		t.Fatalf("output %+v error %v", output, err)
	}
}

func TestUnknownOperationKind(t *testing.T) {
	var op Operation
	if err := json.Unmarshal([]byte(`{"kind":"unknown.kind","args":{}}`), &op); err == nil {
		t.Fatal("unknown operation accepted")
	}
}

func TestGeneratedWireTypes(t *testing.T) {
	data, err := os.ReadFile("../web/src/lib/contract.gen.ts")
	if err != nil {
		t.Fatal(err)
	}
	ts := string(data)
	if !strings.Contains(ts, "seconds: number;") {
		t.Fatal("floating-point fields must be TypeScript numbers")
	}
	if !strings.Contains(ts, "export type HostName = string;") {
		t.Fatal("registered hosts must be accepted")
	}
	response, err := json.Marshal(EventsListResponse{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(response), `"events":null`) {
		t.Fatalf("unexpected response: %s", response)
	}
	if !strings.Contains(ts, "events: Array<Event> | null;") {
		t.Fatal("events must allow null")
	}
}

func TestBoxMessageRegistry(t *testing.T) {
	bodies := []BoxMessageBody{TurnStart{Turn: "turn_a", Conversation: &ConversationStart{Generation: "g", Recovery: "recover", Summary: "progress"}}, HandoffAsk{Generation: "g", Request: "request"}, TurnSteer{Queue: QueueSteer}, TurnStop{Reason: "stop"}, Compact{Turn: "turn_a", OverTokens: 100000}, SaveDiff{}, ShellWatchStart{Generation: 7}, ShellWatchStop{}, BoxStatsAsk{Ask: 3}, AgentTurn{ID: "call_1", Name: "reader", Run: "wf_a"}, AgentStop{ID: "call_1"}, AgentReady{ID: "call_1"}, Workflow2Start{Run: BoxWorkflow2{Run: "wf_b", Script: "return 1", Version: 1}}, Workflow2Steer{Run: "wf_b", Text: "go"}, Workflow2Stop{Run: "wf_b"}, Workflow2Items{Run: "wf_b"}, ComputeCall{ID: "compute_1", Workspace: "w", Turn: "turn_a", Tool: &ToolRequest{Turn: "turn_a", Call: "toolu_1", Tool: "read", Args: json.RawMessage(`{"path":"a"}`)}}, MCPRefresh{Version: 2}}
	want := []BoxMessageType{"turn.start", "handoff.ask", "turn.steer", "turn.stop", "compact", "save_diff", "shell.watch.start", "shell.watch.stop", "box.stats.ask", "agent.turn", "agent.stop", "agent.ready", "workflow.start", "workflow.steer", "workflow.stop", "workflow.items", "compute.call", "mcp.refresh"}
	if len(boxMessageTypes) != len(bodies) {
		t.Fatalf("registry has %d entries, want %d", len(boxMessageTypes), len(bodies))
	}
	seen := map[BoxMessageType]bool{}
	for i, body := range bodies {
		kind := body.BoxMessageType()
		if kind != want[i] || seen[kind] {
			t.Fatalf("unexpected box message type %q", kind)
		}
		seen[kind] = true
		data, err := json.Marshal(BoxMessage{Body: body})
		if err != nil {
			t.Fatal(err)
		}
		var got BoxMessage
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Body, body) {
			t.Fatalf("round trip: got %#v, want %#v", got.Body, body)
		}
	}
	var got BoxMessage
	if err := json.Unmarshal([]byte(`{"type":"unknown","body":{}}`), &got); err == nil {
		t.Fatal("unknown box message accepted")
	}
}

func TestCloseNoticeSaysWhatBecameOfTheWork(t *testing.T) {
	for _, tc := range []struct {
		saved *DiffSavedRequest
		want  []string
	}{
		{nil, []string{"not checked, nothing saved", "did not report in time", "dyna-diagnose"}},
		{&DiffSavedRequest{}, []string{"nothing was unpushed"}},
		{&DiffSavedRequest{Error: "disk full"}, []string{"no diff was saved (disk full)"}},
		{&DiffSavedRequest{File: "/box/shared/archives/s-1.diff", Commits: 2, Files: 3}, []string{"2 commits and 3 changed files", "/box/shared/archives/s-1.diff"}},
		{&DiffSavedRequest{File: "/f", Capped: true}, []string{"over 10 MiB"}},
		{&DiffSavedRequest{File: "/f", Files: 1, Failed: []string{"/w: no such directory"}}, []string{"Not saved: /w: no such directory"}},
	} {
		got := tc.saved.CloseNotice("s")
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%+v: %q lacks %q", tc.saved, got, w)
			}
		}
	}
}

func TestPrStackArgumentsRoundTrip(t *testing.T) {
	input := OpSubmitRequest{Operation: Operation{Room: "room", Kind: "pr.stack", Args: PrStackArgs{PRs: []int{1, 2}}}}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var output OpSubmitRequest
	if err := json.Unmarshal(data, &output); err != nil || !reflect.DeepEqual(input, output) {
		t.Fatalf("output %+v error %v", output, err)
	}
}
