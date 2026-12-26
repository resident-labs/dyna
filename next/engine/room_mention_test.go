package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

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

// The list of rooms an agent sees used to give them as ROOM:root, and older conversations still hold that form. Anything else
// after a colon only looks like an address.
func TestARoomNameWithRootReachesItsCouncil(t *testing.T) {
	r := setupCouncil(t)
	tools, member := r.other("tools")
	session, err := r.s.store.Session(r.ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	if _, problem := r.s.Post(r.ctx, as(r.a), contract.PostRequest{Room: r.room, Text: "@tools:root Hi, please look"}); problem != nil {
		t.Fatal(problem)
	}
	r.s.say(r.ctx, session, "turn_x", said{id: "m1", text: "@Tools:root: this too"})
	r.other("12")
	for i, text := range []string{"@nowhere:root", "@room:root", "Meet @12:30 tomorrow", "See @tools:443", "Path @tools:folder\\file", "Path @tools:root\\file", "Path @tools\\file", "@tools:root+oops", "@tools:root~1/src", "@tools=1", "@tools:Brecken"} {
		r.s.say(r.ctx, session, "turn_x", said{id: fmt.Sprintf("plain%d", i), text: text})
	}
	for _, name := range []string{"tools:src/main.go", "tools:../doc", "tools:root+oops", "tools:Brecken"} {
		if _, problem := r.s.Post(r.ctx, as(r.a), contract.PostRequest{Room: r.room, Text: "look", Mentions: []string{name}}); problem == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if n := countRows(t, r.s, r.ctx, "SELECT COUNT(*) FROM events WHERE room=? AND type='post.sent'", r.room); n != 2 {
		t.Fatalf("%d messages left the room", n)
	}
	if to, texts := r.got(tools); strings.Join(texts, "|") != "@tools:root Hi, please look|@Tools:root: this too" || len(to) != 2 || to[0] != member || to[1] != member {
		t.Fatalf("%v %q", to, texts)
	}
}

// What Ken found in review: a message never lands in a room that it wasn't written to.
func TestARoomNameNeverMisroutes(t *testing.T) {
	r := setupCouncil(t)
	tools, _ := r.other("tools")
	none := func(what string) {
		t.Helper()
		if _, texts := r.got(tools); len(texts) != 0 {
			t.Fatalf("%s: the room got %q", what, texts)
		}
	}
	rename := func(name string) {
		t.Helper()
		if _, problem := r.s.SessionRename(r.ctx, ari, contract.SessionRenameRequest{Session: r.worker, Name: name}); problem != nil {
			t.Fatal(problem)
		}
	}
	session, err := r.s.store.Session(r.ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	// Said to an agent here, which closes before the turn's end reads the message again.
	rename("tools")
	rename("local")
	r.s.say(r.ctx, session, "turn_x", said{id: "m1", text: "@tools local only"})
	r.exec("UPDATE sessions SET closed_at=? WHERE id=?", r.s.now().UnixMilli(), r.worker)
	r.s.say(r.ctx, session, "turn_x", said{id: "m1", text: "@tools local only"})
	r.s.say(r.ctx, session, "turn_x", said{id: "m2", text: "@tools one more"})
	none("a closed agent's name")
	r.exec("UPDATE sessions SET closed_at=? WHERE id=?", r.s.now().Add(-25*time.Hour).UnixMilli(), r.worker)

	for what, req := range map[string]contract.PostRequest{
		"a name with more to it":    {Text: "private", Mentions: []string{"tools+worker"}},
		"an unknown name beside it": {Text: "@tools look", Mentions: []string{"nobody"}},
		"a reply":                   {Text: "look", Mentions: []string{"tools"}, ReplyTo: "ev_missing"},
		"a file":                    {Text: "look", Mentions: []string{"tools"}, Attachments: []contract.Attachment{{Name: "x"}}},
	} {
		req.Room = r.room
		if _, problem := r.s.Post(r.ctx, as(r.a), req); problem == nil {
			t.Fatalf("%s was accepted", what)
		}
		none(what)
	}
	if n := countRows(t, r.s, r.ctx, "SELECT COUNT(*) FROM events WHERE room=? AND type='post.sent'", r.room); n != 0 {
		t.Fatalf("%d copies of refused posts", n)
	}
	if _, problem := r.s.RoomCreate(r.ctx, ari, contract.RoomCreateRequest{Name: "Tools", RootProfile: "test"}); problem == nil {
		t.Fatal("two rooms differ only in letter case")
	}
	// Older rooms may, and then only the exact name counts.
	second, _ := r.other("second")
	r.exec("UPDATE rooms SET name='Tools' WHERE id=?", second)
	if _, problem := r.s.Post(r.ctx, as(r.a), contract.PostRequest{Room: r.room, Text: "look", Mentions: []string{"TOOLS"}}); problem == nil {
		t.Fatal("an ambiguous name was accepted")
	}
	none("an ambiguous name")

	// Both an agent here and the room get a mixed message, each once.
	for range 2 {
		r.s.say(r.ctx, session, "turn_x", said{id: "m3", text: "@" + r.session(r.b).Name + " and @tools"})
	}
	if _, texts := r.got(tools); len(texts) != 1 {
		t.Fatalf("the room got %q", texts)
	}
	if n := countRows(t, r.s, r.ctx, "SELECT COUNT(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.type='post.created' AND e.room=?", r.b, r.room); n != 1 {
		t.Fatalf("the agent here got it %d times", n)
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

// An agent's name with a space is mentioned with a hyphen, also right after it closed.
func TestAClosedAgentsMentionStaysHere(t *testing.T) {
	for what, names := range map[string][]string{"its name": {"Brother Opus"}, "its old name": {"Brother Opus", "Sam"}} {
		t.Run(what, func(t *testing.T) {
			r := setupCouncil(t)
			other, _ := r.other("brother-opus")
			for _, name := range names {
				if _, problem := r.s.SessionRename(r.ctx, ari, contract.SessionRenameRequest{Session: r.worker, Name: name}); problem != nil {
					t.Fatal(problem)
				}
			}
			r.exec("UPDATE sessions SET closed_at=? WHERE id=?", r.s.now().UnixMilli(), r.worker)
			for _, mention := range []string{"Brother-Opus", "Brother Opus"} {
				if _, problem := r.s.Post(r.ctx, as(r.a), contract.PostRequest{Room: r.room, Text: "private", Mentions: []string{mention}}); problem == nil {
					t.Errorf("%q was accepted", mention)
				}
			}
			if _, texts := r.got(other); len(texts) != 0 {
				t.Fatalf("the room got %q", texts)
			}
		})
	}
}
