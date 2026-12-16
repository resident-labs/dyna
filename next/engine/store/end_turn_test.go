package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

var (
	endTurnParent = contract.Principal{Kind: contract.PrincipalSession, Session: "parent"}
	endTurnChild  = contract.Principal{Kind: contract.PrincipalSession, Session: "child"}
	endTurnOwner  = contract.Principal{Kind: contract.PrincipalOwner}
	endTurnFeed   = contract.Conversation{Kind: contract.ConversationFeed}
	endTurnDM     = contract.Conversation{Kind: contract.ConversationDM, Session: "child"}
)

// endTurnFixture runs child's turn up to its last post, with one input for each channel.
func endTurnFixture(t *testing.T, channels []contract.ReplyChannel, sent contract.PostCreated) (*Store, contract.Event) {
	t.Helper()
	ctx := context.Background()
	now := time.Unix(1000, 0)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateRoom(ctx, "room", "room", now); err != nil {
		t.Fatal(err)
	}
	if _, err = s.writer.ExecContext(ctx, "INSERT INTO sessions(id,room,name,profile,state,goal,created_at,parent) VALUES('parent','room','parent','p','open','',0,NULL),('child','room','child','p','open','',0,'parent'); INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at) VALUES('a','parent','','agent','ready','','',0,0),('b','child','','agent','ready','','',0,0)"); err != nil {
		t.Fatal(err)
	}
	for i, channel := range channels {
		input := contract.Event{ID: contract.EventID(fmt.Sprintf("input%d", i)), Time: now, Room: "room", From: endTurnParent, Body: contract.PostCreated{Text: "work", Home: endTurnFeed}}
		if _, err := s.Post(ctx, input, []contract.Delivery{{To: endTurnChild, Surface: contract.SurfaceFeed, Reply: channel, Wake: true}}); err != nil {
			t.Fatal(err)
		}
	}
	start := contract.Event{ID: "start", Time: now, Room: "room", From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
	if _, _, _, err := s.Dispatch(ctx, "child", "turn", start, false); err != nil {
		t.Fatal(err)
	}
	var deliveries []contract.Delivery
	for _, mention := range sent.Mentions {
		deliveries = append(deliveries, contract.Delivery{To: mention, Surface: contract.SurfaceFeed, Reply: contract.ReplyChannel{Kind: contract.ReplyPost, Target: endTurnChild}, Wake: true})
	}
	post := contract.Event{ID: "reply", Time: now, Room: "room", From: endTurnChild, Body: sent}
	if post.Seq, err = s.Post(ctx, post, deliveries); err != nil {
		t.Fatal(err)
	}
	return s, post
}

func endChildTurn(t *testing.T, s *Store, output contract.TurnOutputRequest) (contract.TurnEnded, int64) {
	t.Helper()
	ctx := context.Background()
	output.Turn = "turn"
	end := contract.Event{ID: "end", Time: time.Unix(1000, 0), Room: "room", From: endTurnChild, Body: contract.TurnEnded{Session: "child", Turn: "turn", Outcome: output.Outcome, Final: output.Final, Error: output.Error, Cause: output.Cause}}
	if err := s.EndTurn(ctx, "child", output, end); err != nil {
		t.Fatal(err)
	}
	events, err := s.Events(ctx, "room", 0, 100, []contract.EventType{"turn.ended"})
	if err != nil || len(events) != 1 {
		t.Fatalf("events %+v %v", events, err)
	}
	return events[0].Body.(contract.TurnEnded), events[0].Seq
}

// parentDeliveries lists the parent's deliveries as "seq wake".
func parentDeliveries(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.Read().Query("SELECT seq,wake FROM deliveries WHERE to_id='parent' ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var seq int64
		var wake bool
		if err := rows.Scan(&seq, &wake); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %v", seq, wake))
	}
	return got
}

// A parent the endTurn post never mentioned still gets its answer: the post itself, which wakes it.
func TestEndPostAnswersAWaitingParent(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, post := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "report", Home: endTurnDM})
	body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, EndPosts: []contract.EventID{post.ID}})
	if body.Final != "" || len(body.Replies) != 1 || body.Replies[0].Posted != post.ID {
		t.Fatalf("turn %+v", body)
	}
	if got, want := parentDeliveries(t, s), []string{fmt.Sprintf("%d true", post.Seq)}; !slices.Equal(got, want) {
		t.Fatalf("deliveries %v, want %v", got, want)
	}
	var reply string
	if err := s.Read().QueryRow("SELECT reply_kind FROM deliveries WHERE to_id='parent'").Scan(&reply); err != nil || reply != string(contract.ReplyPost) {
		t.Fatalf("reply %q: %v", reply, err)
	}
}

func TestEndPostThatMentionedTheParentArrivesOnce(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, post := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "report", Home: endTurnFeed, Mentions: []contract.Principal{endTurnParent}})
	body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, EndPosts: []contract.EventID{post.ID}})
	if len(body.Replies) != 1 || body.Replies[0].Posted != post.ID {
		t.Fatalf("turn %+v", body)
	}
	if got, want := parentDeliveries(t, s), []string{fmt.Sprintf("%d true", post.Seq)}; !slices.Equal(got, want) {
		t.Fatalf("deliveries %v, want %v", got, want)
	}
}

func TestEndPostLinksEveryOpenFinalChannel(t *testing.T) {
	channels := []contract.ReplyChannel{{Kind: contract.ReplyFinal, Target: endTurnOwner, Home: endTurnFeed}, {Kind: contract.ReplyFinal, Target: endTurnOwner, Home: endTurnDM}, {Kind: contract.ReplyPost, Target: endTurnParent, Home: endTurnFeed}}
	s, post := endTurnFixture(t, channels, contract.PostCreated{Text: "report", Home: endTurnDM})
	body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, EndPosts: []contract.EventID{post.ID}})
	if len(body.Replies) != 2 || body.Replies[0].Posted != post.ID || body.Replies[1].Posted != post.ID {
		t.Fatalf("replies %+v", body.Replies)
	}
}

func TestEndPostOnPostChannelOwesNothing(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyPost, Target: endTurnParent, Home: endTurnFeed}
	s, post := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "report", Home: endTurnFeed})
	body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, EndPosts: []contract.EventID{post.ID}})
	if len(body.Replies) != 0 {
		t.Fatalf("replies %+v", body.Replies)
	}
	if got := parentDeliveries(t, s); len(got) != 0 {
		t.Fatalf("deliveries %v", got)
	}
}

// A failed post, a sibling tool or steering keeps the turn going, so the box reports no end post and
// the final text is the reply.
func TestTurnThatContinuedPastAPostEndsOnItsText(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, _ := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "report", Home: endTurnDM})
	body, seq := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, Final: "the answer"})
	if body.Final != "the answer" || len(body.Replies) != 1 || body.Replies[0].Posted != "" {
		t.Fatalf("turn %+v", body)
	}
	if got, want := parentDeliveries(t, s), []string{fmt.Sprintf("%d true", seq)}; !slices.Equal(got, want) {
		t.Fatalf("deliveries %v, want %v", got, want)
	}
}

func TestEndPostsMustBeTheSessionsOwn(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, _ := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "report", Home: endTurnDM})
	body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, Final: "the answer", EndPosts: []contract.EventID{"input0", "missing"}})
	if len(body.Replies) != 1 || body.Replies[0].Posted != "" {
		t.Fatalf("turn %+v", body)
	}
}

func TestEndPostsIgnoreOtherRoom(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, _ := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "report", Home: endTurnDM})
	ctx := context.Background()
	if err := s.CreateRoom(ctx, "other", "other", time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	post := contract.Event{ID: "foreign", Time: time.Unix(1000, 0), Room: "other", From: endTurnChild, Body: contract.PostCreated{Text: "cross-room", Home: endTurnFeed}}
	if _, err := s.Post(ctx, post, nil); err == nil {
		t.Fatal("accepted a forged cross-room post without a source")
	}
	body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, Final: "answer", EndPosts: []contract.EventID{post.ID}})
	if len(body.Replies) != 1 || body.Replies[0].Posted != "" {
		t.Fatalf("turn %+v", body)
	}
}

func TestModelFailedTurnDeliveryHidesProviderError(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, _ := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "work", Home: endTurnFeed})
	if _, err := s.writer.Exec("UPDATE sessions SET model_retries=8 WHERE id='child'"); err != nil {
		t.Fatal(err)
	}
	raw := `503 {"error":{"code":"auth_unavailable","message":"no auth available"}}`
	body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, Error: raw})
	if body.Error != raw || body.Cause != contract.CauseModelFailed {
		t.Fatalf("stored metadata %+v", body)
	}
	var seq int64
	if err := s.Read().QueryRow("SELECT seq FROM deliveries WHERE to_id='parent'").Scan(&seq); err != nil {
		t.Fatal(err)
	}
	event, err := s.Event(context.Background(), seq)
	if err != nil {
		t.Fatal(err)
	}
	text, err := room.RenderDelivery(event.Body)
	if err != nil {
		t.Fatal(err)
	}
	if want := "turn failed: The provider could not complete that task. Switch to another model or another provider."; text != want {
		t.Fatalf("got %q, want %q", text, want)
	}
	if strings.Contains(text, "auth_unavailable") {
		t.Fatalf("delivery leaked raw provider error: %s", text)
	}
}

func TestFailedTurnIgnoresEndPosts(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, post := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "report", Home: endTurnDM})
	// A failure only answers its input after the model retries are exhausted.
	if _, err := s.writer.Exec("UPDATE sessions SET model_retries=8 WHERE id='child'"); err != nil {
		t.Fatal(err)
	}
	body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, EndPosts: []contract.EventID{post.ID}})
	if len(body.Replies) != 1 || body.Replies[0].Posted != "" {
		t.Fatalf("turn %+v", body)
	}
}

func TestEmptyFinalAfterPostDoesNotWake(t *testing.T) {
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, post := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "answer", Home: endTurnFeed, Mentions: []contract.Principal{endTurnParent}})
	_, seq := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	if got, want := parentDeliveries(t, s), []string{fmt.Sprintf("%d true", post.Seq), fmt.Sprintf("%d false", seq)}; !slices.Equal(got, want) {
		t.Fatalf("deliveries %v, want %v", got, want)
	}
}

func TestEndPostPaysSessionDebtWhileWaiting(t *testing.T) {
	ctx := context.Background()
	channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
	s, progress := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{Text: "progress", Home: endTurnFeed, Mentions: []contract.Principal{endTurnParent}})
	endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, ShellJobs: 2})
	if owed, err := s.RepliesOwed(ctx, "child"); err != nil || !slices.Equal(owed, []contract.ReplyChannel{channel}) {
		t.Fatalf("owed after progress: %v: %v", owed, err)
	}
	now := progress.Time
	jobTurn := func(job contract.ShellJobID) contract.TurnID {
		t.Helper()
		now = now.Add(InputBatchWindow)
		event := contract.Event{ID: contract.EventID(job) + "-end", Time: now, Room: "room", From: endTurnChild, Body: contract.ShellJobEnded{Session: "child", Job: job}}
		if err := s.ShellJobEnded(ctx, "child", job, event, false); err != nil {
			t.Fatal(err)
		}
		turn := contract.TurnID(job) + "-turn"
		start := contract.Event{ID: contract.EventID(job) + "-start", Time: now, Room: "room", From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
		if active, inputs, _, err := s.Dispatch(ctx, "child", turn, start, false); err != nil || active != turn || len(inputs) != 1 || inputs[0].Reply.Kind != contract.ReplyNone {
			t.Fatalf("job %q dispatched %q with %+v: %v", job, active, inputs, err)
		}
		return turn
	}
	turn := jobTurn("first")
	// This post does not mention the parent. Only the reply debt identifies its target.
	post := contract.Event{ID: "answer", Time: now, Room: "room", From: endTurnChild, Body: contract.PostCreated{Text: "answer", Home: endTurnFeed}}
	seq, err := s.Post(ctx, post, nil)
	if err != nil {
		t.Fatal(err)
	}
	end := contract.Event{ID: "answer-end", Time: now, Room: "room", From: endTurnChild, Body: contract.TurnEnded{Session: "child", Turn: turn, Outcome: contract.TurnCompleted, ShellJobs: 1}}
	if err := s.EndTurn(ctx, "child", contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnCompleted, ShellJobs: 1, EndPosts: []contract.EventID{post.ID}}, end); err != nil {
		t.Fatal(err)
	}
	if owed, err := s.RepliesOwed(ctx, "child"); err != nil || len(owed) != 0 {
		t.Fatalf("owed after end post: %v: %v", owed, err)
	}
	turn = jobTurn("second")
	end = contract.Event{ID: "last-end", Time: now, Room: "room", From: endTurnChild, Body: contract.TurnEnded{Session: "child", Turn: turn, Outcome: contract.TurnCompleted, Final: "done"}}
	if err := s.EndTurn(ctx, "child", contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnCompleted, Final: "done"}, end); err != nil {
		t.Fatal(err)
	}
	if got, want := parentDeliveries(t, s), []string{fmt.Sprintf("%d true", progress.Seq), fmt.Sprintf("%d true", seq)}; !slices.Equal(got, want) {
		t.Fatalf("deliveries %v, want only the progress and result posts %v", got, want)
	}
}
