package engine

import (
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// got lists who in another room was woken by the posts in it, and the texts.
func (r councilRoom) got(room contract.RoomID) (to []contract.SessionID, texts []string) {
	r.Helper()
	events, err := r.s.store.Events(r.ctx, room, 0, 100, []contract.EventType{"post.created"})
	if err != nil {
		r.Fatal(err)
	}
	for _, event := range events {
		rows, err := r.s.store.Read().QueryContext(r.ctx, "SELECT to_id FROM deliveries WHERE seq=? AND wake=1", event.Seq)
		if err != nil {
			r.Fatal(err)
		}
		for rows.Next() {
			var id contract.SessionID
			if err := rows.Scan(&id); err != nil {
				r.Fatal(err)
			}
			to = append(to, id)
		}
		if err := rows.Close(); err != nil {
			r.Fatal(err)
		}
		texts = append(texts, event.Body.(contract.PostCreated).Text)
	}
	return to, texts
}

func (r councilRoom) other(name string) (contract.RoomID, contract.SessionID) {
	r.Helper()
	made, problem := r.s.RoomCreate(r.ctx, ari, contract.RoomCreateRequest{Name: name, RootProfile: "test"})
	if problem != nil {
		r.Fatal(problem)
	}
	tree, err := r.s.store.RoomTree(r.ctx, made.Room)
	if err != nil {
		r.Fatal(err)
	}
	return made.Room, tree.Root()
}

// The name of another room reaches one member there, from a post, from a message and from the owner.
func TestARoomNameReachesItsCouncil(t *testing.T) {
	r := setupCouncil(t)
	tools, member := r.other("tools")
	if _, problem := r.s.Post(r.ctx, as(r.a), contract.PostRequest{Room: r.room, Text: "@Tools please look"}); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := r.s.Post(r.ctx, as(r.a), contract.PostRequest{Room: r.room, Text: "this too", Mentions: []string{"tools"}}); problem != nil {
		t.Fatal(problem)
	}
	session, err := r.s.store.Session(r.ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r.s.say(r.ctx, session, "turn_x", said{id: "m1", text: "Once, @tools."})
	}
	r.s.say(r.ctx, session, "turn_x", said{id: "m2", text: "Not for `@tools` in code"})
	to, texts := r.got(tools)
	if strings.Join(texts, "|") != "@Tools please look|this too|Once, @tools." || len(to) != 3 || to[0] != member || to[2] != member {
		t.Fatalf("%v %q", to, texts)
	}
	if n := countRows(t, r.s, r.ctx, "SELECT COUNT(*) FROM events WHERE room=? AND type='post.sent'", r.room); n != 3 {
		t.Fatalf("%d copies in the sender's feed", n)
	}
	posted, problem := r.s.Post(r.ctx, ari, contract.PostRequest{Room: r.room, Text: "Look, @tools", Mentions: []string{"tools"}})
	if problem != nil {
		t.Fatal(problem)
	}
	event, err := r.s.store.Event(r.ctx, posted.Seq)
	if err != nil {
		t.Fatal(err)
	}
	frame, _, err := r.s.inputFrame(r.ctx, member, event, contract.Delivery{Surface: contract.SurfaceFeed, Reply: contract.ReplyChannel{Kind: contract.ReplyFinal, Target: ari}})
	if err != nil || !strings.Contains(frame, "From the owner, in the feed of room room.") {
		t.Fatalf("%s %v", frame, err)
	}
	if body := event.Body.(contract.PostCreated); len(body.Rooms) != 1 || body.Rooms[0] != tools || len(body.Mentions) != 1 || body.Mentions[0].Session != member {
		t.Fatalf("%+v", body)
	}
}

// A helper passes it to its parent, and an agent here comes before a room of that name.
func TestARoomNameIsForMembersAndAfterLocalNames(t *testing.T) {
	r := setupCouncil(t)
	tools, _ := r.other("tools")
	if _, problem := r.s.Post(r.ctx, as(r.worker), contract.PostRequest{Room: r.room, Text: "hello", Mentions: []string{"tools"}}); problem == nil || !strings.Contains(problem.Message, "--mention parent") {
		t.Fatalf("a helper reached another room: %+v", problem)
	}
	if _, problem := r.s.SessionRename(r.ctx, ari, contract.SessionRenameRequest{Session: r.worker, Name: "tools"}); problem != nil {
		t.Fatal(problem)
	}
	if to := r.post(as(r.a), contract.PostRequest{Text: "hello", Mentions: []string{"tools"}}); to != r.worker {
		t.Fatalf("it went to %s", to)
	}
	if _, texts := r.got(tools); len(texts) != 0 {
		t.Fatalf("the room got %q", texts)
	}
	for _, name := range []string{"council", "Everyone", "user", "root"} {
		if _, problem := r.s.RoomCreate(r.ctx, ari, contract.RoomCreateRequest{Name: name, RootProfile: "test"}); problem == nil || problem.Code != contract.ErrInvalid {
			t.Fatalf("a room is named %s: %+v", name, problem)
		}
	}
}
