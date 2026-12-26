package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/discord"
)

// talk is a running turn whose transcript a test writes.
type talk struct {
	t      *testing.T
	s      *Service
	ctx    context.Context
	room   contract.RoomID
	caller contract.Principal
	turn   contract.TurnID
	input  contract.DeliverySeq
	sent   string
}

func startTalk(t *testing.T, s *Service, ctx context.Context, room contract.RoomID, session contract.SessionID) *talk {
	t.Helper()
	s.SetLayout(box.Layout{Data: t.TempDir()})
	k := &talk{t: t, s: s, ctx: ctx, room: room, caller: contract.Principal{Kind: contract.PrincipalSession, Session: session}}
	channel, problem := testChannel(t, s, ctx, k.caller)
	if problem != nil {
		t.Fatal(problem)
	}
	start := (<-channel).Body.(contract.TurnStart)
	k.turn, k.input = start.Turn, start.Inputs[0].Delivery
	k.read()
	return k
}

func (k *talk) write(record string) {
	k.t.Helper()
	if _, problem := appendTranscript(k.s, k.ctx, k.caller, "sessions/a.jsonl", int64(len(k.sent)), record+"\n"); problem != nil {
		k.t.Fatal(problem)
	}
	k.sent += record + "\n"
}

func (k *talk) read() {
	k.write(fmt.Sprintf(`{"type":"message","id":"u%d","message":{"role":"user","deliveryId":"%d"}}`, len(k.sent), k.input))
}

func (k *talk) say(id, text, stopReason string, tool bool) {
	content := []map[string]any{{"type": "text", "text": text}}
	if tool {
		content = append(content, map[string]any{"type": "toolCall", "id": "call-" + id, "name": "bash", "arguments": map[string]any{}})
	}
	line, err := json.Marshal(map[string]any{"type": "message", "id": id, "message": map[string]any{"role": "assistant", "stopReason": stopReason, "content": content}})
	if err != nil {
		k.t.Fatal(err)
	}
	k.write(string(line))
}

func (k *talk) end(outcome contract.TurnOutcome, final string) contract.TurnEnded {
	k.t.Helper()
	output := contract.TurnOutputRequest{Turn: k.turn, Outcome: outcome, Final: final}
	if outcome == contract.TurnFailed {
		output.Cause, output.Error = contract.CauseHarnessFailed, "broke"
	}
	for range 2 { // the box sends the output again when it missed the answer
		if _, problem := k.s.TurnOutput(k.ctx, k.caller, output); problem != nil {
			k.t.Fatal(problem)
		}
	}
	ended := eventsOf[contract.TurnEnded](k.t, k.s, k.ctx, k.room)
	return ended[len(ended)-1]
}

// got lists what a session was sent by the talking one.
func (k *talk) got(session contract.SessionID) []string {
	k.t.Helper()
	rows, err := k.s.store.Read().QueryContext(k.ctx, `SELECT coalesce(json_extract(CAST(e.body AS TEXT),'$.text'),json_extract(CAST(e.body AS TEXT),'$.final')) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.from_id=? ORDER BY e.seq`, session, k.caller.Session)
	if err != nil {
		k.t.Fatal(err)
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			k.t.Fatal(err)
		}
		texts = append(texts, text)
	}
	return texts
}

func (k *talk) wants(session contract.SessionID, texts ...string) {
	k.t.Helper()
	if got := k.got(session); strings.Join(got, "|") != strings.Join(texts, "|") {
		k.t.Fatalf("got %q, want %q", got, texts)
	}
}

func addSession(t *testing.T, s *Service, ctx context.Context, room contract.RoomID, caller contract.Principal, name string) contract.SessionID {
	t.Helper()
	response, problem := s.SessionStart(ctx, caller, contract.SessionStartRequest{Room: room, Name: name, Profile: "test", Goal: "goal", Brief: "brief"})
	if problem != nil {
		t.Fatal(problem)
	}
	return response.Session
}

func workerTalk(t *testing.T) (*talk, contract.SessionID) {
	s, room, worker, ctx := setup(t)
	helper := addSession(t, s, ctx, room, contract.Principal{Kind: contract.PrincipalOwner}, "helper")
	return startTalk(t, s, ctx, room, worker), helper
}

func TestAMessageInATurnReachesWhomItNames(t *testing.T) {
	k, helper := workerTalk(t)
	k.say("m1", "@helper please look, @helper. `@parent` and @nobody stay text", "toolUse", true)
	k.wants(helper, "@helper please look, @helper. `@parent` and @nobody stay text")
	posts := eventsOf[contract.PostCreated](t, k.s, k.ctx, k.room)
	if post := posts[len(posts)-1]; len(post.Mentions) != 1 || post.Mentions[0].Session != helper {
		t.Fatalf("post %+v", post)
	}
	// The app shows the message once, as the post.
	read, problem := k.s.TranscriptRead(k.ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.TranscriptReadRequest{Session: k.caller.Session, Turn: k.turn})
	if problem != nil {
		t.Fatal(problem)
	}
	var kinds []contract.TranscriptItemKind
	for _, item := range read.Turns[0].Items {
		kinds = append(kinds, item.Kind)
	}
	if len(kinds) != 2 || kinds[0] != contract.TranscriptPost || kinds[1] != contract.TranscriptTool {
		t.Fatalf("items %+v", read.Turns[0].Items)
	}
	k.say("m2", "Done.", "stop", false)
	k.end(contract.TurnCompleted, "Done.")
	k.wants(helper, "@helper please look, @helper. `@parent` and @nobody stay text")
}

func TestATurnsLastMessageAlsoReachesWhomItNames(t *testing.T) {
	k, helper := workerTalk(t)
	k.say("m1", "All done, @helper, @parent and @user", "stop", false)
	k.wants(helper)
	ended := k.end(contract.TurnCompleted, "All done, @helper, @parent and @user")
	k.wants(helper, "All done, @helper, @parent and @user")
	owner := false
	for _, reply := range ended.Replies {
		owner = owner || reply.Reply.Target.Kind == contract.PrincipalOwner
	}
	if !owner {
		t.Fatalf("replies %+v", ended.Replies)
	}
	// A teammate gets it right away. A child's result to its parent stays in the batch.
	var parent contract.SessionID
	if err := k.s.store.Read().QueryRowContext(k.ctx, "SELECT parent FROM sessions WHERE id=?", k.caller.Session).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[contract.SessionID]bool{helper: true, parent: false} {
		var immediate bool
		if err := k.s.store.Read().QueryRowContext(k.ctx, `SELECT d.immediate FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.type='turn.ended'`, id).Scan(&immediate); err != nil || immediate != want {
			t.Fatalf("%s: immediate %v, %v", id, immediate, err)
		}
	}
}

func TestAChildAnswersALastMessageThatNamesIt(t *testing.T) {
	k, helper := workerTalk(t)
	child := addSession(t, k.s, k.ctx, k.room, k.caller, "checker")
	other := addSession(t, k.s, k.ctx, k.room, k.caller, "other")
	text := "@checker is it ready? @helper too. Thanks, @children"
	k.say("m1", text, "stop", false)
	k.end(contract.TurnCompleted, text)
	for id, want := range map[contract.SessionID]contract.ReplyKind{child: contract.ReplyFinal, helper: contract.ReplyPost, other: contract.ReplyPost} {
		var kind contract.ReplyKind
		var target contract.SessionID
		if err := k.s.store.Read().QueryRowContext(k.ctx, `SELECT d.reply_kind,d.reply_target_id FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.type='turn.ended'`, id).Scan(&kind, &target); err != nil || kind != want || target != k.caller.Session {
			t.Fatalf("%s: reply %s to %s, %v, want %s", id, kind, target, err, want)
		}
	}
}

func TestAMessageATurnWentOnAfterGoesOutThen(t *testing.T) {
	k, helper := workerTalk(t)
	k.say("m1", "@helper first", "stop", false)
	k.wants(helper)
	k.read()
	k.wants(helper, "@helper first")
}

func TestAMessageArrivesOnceOverARestart(t *testing.T) {
	k, helper := workerTalk(t)
	k.say("m1", "@helper one", "toolUse", true)
	k.say("m2", "@helper two", "stop", false)
	k.s.unsent = nil // the engine restarts and forgets what it held
	k.read()
	k.say("m3", "@helper three", "stop", false)
	k.wants(helper, "@helper one")
	k.end(contract.TurnCompleted, "@helper three")
	k.wants(helper, "@helper one", "@helper two", "@helper three")
}

func TestAnUnfinishedMessageReachesNobody(t *testing.T) {
	k, helper := workerTalk(t)
	k.say("m1", "@helper cut off", "error", true)
	k.say("m2", "@helper last", "stop", false)
	k.end(contract.TurnFailed, "")
	k.wants(helper)
}

func TestANameOutOfReachGetsOneNoticeThatWakesNobody(t *testing.T) {
	s, room, worker, ctx := setup(t)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	helper := addSession(t, s, ctx, room, owner, "helper")
	child := addSession(t, s, ctx, room, contract.Principal{Kind: contract.PrincipalSession, Session: worker}, "child")
	k := startTalk(t, s, ctx, room, child)
	k.say("m1", "@helper and @parent, hello", "toolUse", true)
	k.say("m2", "@helper again", "toolUse", true)
	k.wants(helper)
	k.wants(worker, "@helper and @parent, hello")
	var notices, wakes int
	if err := s.store.Read().QueryRowContext(ctx, `SELECT count(*),coalesce(sum(d.wake),0) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.client_id LIKE 'unreached:%'`, child).Scan(&notices, &wakes); err != nil {
		t.Fatal(err)
	}
	if notices != 1 || wakes != 0 {
		t.Fatalf("%d notices, %d wakes", notices, wakes)
	}
}

// People outside write the words a Discord turn answers, so its messages wake no agent here.
func TestADiscordTurnNamesNobody(t *testing.T) {
	f := discordFixture(t)
	helper := addSession(t, f.s, f.ctx, f.room, contract.Principal{Kind: contract.PrincipalOwner}, "helper")
	var m discord.Message
	if err := json.Unmarshal([]byte(`{"id":"300","channel_id":"200","guild_id":"100","content":"say @helper stop","author":{"id":"2","username":"someone"},"member":{"roles":["10"]}}`), &m); err != nil {
		t.Fatal(err)
	}
	if err := f.s.discordInput(f.ctx, f.client, m); err != nil {
		t.Fatal(err)
	}
	k := startTalk(t, f.s, f.ctx, f.room, f.root)
	if inputs, err := f.s.store.DiscordTurnInputs(f.ctx, f.root); err != nil || len(inputs) != 1 {
		t.Fatalf("%d Discord inputs, %v", len(inputs), err)
	}
	k.say("m1", "@helper stop", "toolUse", true)
	k.say("m2", "@helper stop", "stop", false)
	k.end(contract.TurnCompleted, "@helper stop")
	k.wants(helper)
}

func TestAPostsTextMentionsLikeTheFlag(t *testing.T) {
	k, helper := workerTalk(t)
	for _, request := range []contract.PostRequest{{Text: "@helper hi"}, {Text: "@helper both", Mentions: []string{"helper"}}, {Text: "to you", Mentions: []string{"user"}}} {
		request.Room = k.room
		if _, problem := k.s.Post(k.ctx, k.caller, request); problem != nil {
			t.Fatal(problem)
		}
	}
	k.wants(helper, "@helper hi", "@helper both")
}

// A message on the way to the answer doesn't stand for it, so the feed shows both.
func TestAMessageToTheUserDoesNotReplaceTheAnswer(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	if _, problem := s.Post(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.PostRequest{Room: room, Text: "How is it going?"}); problem != nil {
		t.Fatal(problem)
	}
	k := startTalk(t, s, ctx, room, root)
	k.say("m1", "@user looking", "toolUse", true)
	k.say("m2", "All good.", "stop", false)
	ended := k.end(contract.TurnCompleted, "All good.")
	if len(ended.Replies) != 1 || ended.Replies[0].Posted != "" {
		t.Fatalf("replies %+v", ended.Replies)
	}
	posts := eventsOf[contract.PostCreated](t, s, ctx, room)
	if last := posts[len(posts)-1]; last.Text != "@user looking" {
		t.Fatalf("last post %+v", last)
	}
}

func TestTranscriptCommentaryIsOnlyUnpostedAssistantText(t *testing.T) {
	k, helper := workerTalk(t)
	read := func(req contract.TranscriptCommentaryRequest) []contract.CommentaryItem {
		t.Helper()
		page, p := k.s.TranscriptCommentary(k.ctx, ownerCaller, req)
		if p != nil || page.Next != 0 {
			t.Fatalf("page: %+v %v", page, p)
		}
		return page.Items
	}
	req := contract.TranscriptCommentaryRequest{Room: k.room}
	k.say("tool-only", "", "toolUse", true)
	k.say("partial", "incomplete", "length", true)
	k.write(`{"type":"message","id":"m1","message":{"role":"assistant","content":[{"type":"thinking","text":"private"},{"type":"text","text":"Checking"},{"type":"toolCall","id":"cmd","name":"bash","arguments":{"command":"pwd"}}]}}`)
	k.say("m2", "Checking", "toolUse", true)
	k.wants(helper)
	first := read(req)
	if len(first) != 2 || first[0].Text != "Checking" || first[0].Session != k.caller.Session || first[0].Turn != k.turn || first[0].Seq == 0 || first[0].ID == first[1].ID {
		t.Fatalf("live: %+v", first)
	}
	k.say("m3", "@helper check", "toolUse", true)
	k.say("m4", "@user one update", "toolUse", true)
	k.say("m5", "after a tool", "stop", false)
	if got := read(req); len(got) != 2 {
		t.Fatalf("addressed posts or pending final leaked: %+v", got)
	}
	k.read()
	k.say("m6", "Done.", "stop", false)
	k.s.unsent = nil
	k.end(contract.TurnCompleted, "Done.")
	k.wants(helper, "@helper check")
	got := read(req)
	if len(got) != 3 || got[0] != first[0] || got[1] != first[1] || got[2].Text != "after a tool" {
		t.Fatalf("after replay: %+v", got)
	}
	req.FromSeq, req.ThroughSeq = got[2].Seq, got[2].Seq
	if got := read(req); len(got) != 1 || got[0].Text != "after a tool" {
		t.Fatalf("inclusive range: %+v", got)
	}
	other, p := k.s.RoomCreate(k.ctx, ownerCaller, contract.RoomCreateRequest{Name: "another", RootProfile: "test"})
	if p != nil {
		t.Fatal(p)
	}
	if got := read(contract.TranscriptCommentaryRequest{Room: other.Room}); len(got) != 0 {
		t.Fatalf("another room: %+v", got)
	}
}

func TestTranscriptCommentaryKeepsItsPlaceAcrossPages(t *testing.T) {
	k, _ := workerTalk(t)
	session, err := k.s.store.Session(k.ctx, k.caller.Session)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 101 {
		if err := k.s.store.RecordCommentary(k.ctx, session, k.turn, fmt.Sprint(i), "same", k.s.now()); err != nil {
			t.Fatal(err)
		}
	}
	req := contract.TranscriptCommentaryRequest{Room: k.room}
	page, p := k.s.TranscriptCommentary(k.ctx, ownerCaller, req)
	if p != nil || len(page.Items) != 100 || page.Next == 0 {
		t.Fatalf("first: %d %d %v", len(page.Items), page.Next, p)
	}
	req.After = page.Next
	req.FromSeq = page.Items[0].Seq
	req.ThroughSeq = req.FromSeq
	tail, p := k.s.TranscriptCommentary(k.ctx, ownerCaller, req)
	if p != nil || len(tail.Items) != 1 || tail.Next != 0 || !strings.HasSuffix(tail.Items[0].ID, ":100") {
		t.Fatalf("tail: %+v %v", tail, p)
	}
}
