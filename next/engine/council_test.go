package engine

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

var ari = contract.Principal{Kind: contract.PrincipalOwner}

func as(id contract.SessionID) contract.Principal {
	return contract.Principal{Kind: contract.PrincipalSession, Session: id}
}

type councilRoom struct {
	*testing.T
	s    *Service
	ctx  context.Context
	room contract.RoomID
	// The members, first the old root, and the session under it.
	a, b, c, worker contract.SessionID
}

// setupCouncil makes a room with three idle members and one worker under the first.
func setupCouncil(t *testing.T) councilRoom {
	s, id, root, ctx := setupRoot(t)
	r := councilRoom{T: t, s: s, ctx: ctx, room: id, a: root}
	if err := s.store.Read().QueryRowContext(ctx, "SELECT id FROM sessions WHERE parent=?", root).Scan(&r.worker); err != nil {
		t.Fatal(err)
	}
	r.b = r.add("Try to break it.")
	r.c = r.add("Count the cost.")
	passLifecycle(t, s, ctx)
	r.exec("UPDATE deliveries SET state='read'")
	return r
}

func (r councilRoom) exec(query string, args ...any) {
	r.Helper()
	if err := r.s.store.Write(r.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.ctx, query, args...)
		return err
	}); err != nil {
		r.Fatal(err)
	}
}

func (r councilRoom) add(soul string) contract.SessionID {
	r.Helper()
	added, e := r.s.CouncilAdd(r.ctx, as(r.a), contract.CouncilAddRequest{Room: r.room, Soul: soul})
	if e != nil {
		r.Fatal(e)
	}
	return added.Session
}

// post sends a post and returns the session it wakes.
func (r councilRoom) post(from contract.Principal, req contract.PostRequest) contract.SessionID {
	r.Helper()
	req.Room = r.room
	posted, e := r.s.Post(r.ctx, from, req)
	if e != nil {
		r.Fatal(e)
	}
	var to contract.SessionID
	if err := r.s.store.Read().QueryRowContext(r.ctx, "SELECT to_id FROM deliveries WHERE seq=? AND to_kind='session' AND wake=1", posted.Seq).Scan(&to); err != nil {
		r.Fatal(err)
	}
	return to
}

func (r councilRoom) session(id contract.SessionID) contract.SessionSummary {
	r.Helper()
	list, e := r.s.SessionList(r.ctx, ari, contract.SessionListRequest{Room: r.room})
	if e != nil {
		r.Fatal(e)
	}
	for _, session := range list.Sessions {
		if session.ID == id {
			return session
		}
	}
	r.Fatalf("no session %s", id)
	return contract.SessionSummary{}
}

func TestCouncilPicksAFreeMemberAndAFollowUpReachesTheSameOne(t *testing.T) {
	r := setupCouncil(t)
	first := r.post(ari, contract.PostRequest{Text: "Look at the build", Mentions: []string{"council"}})
	if again := r.post(ari, contract.PostRequest{Text: "And the docs"}); again != first {
		t.Fatalf("the follow-up went to %s, not %s", again, first)
	}
	if other := r.post(ari, contract.PostRequest{Text: "Something else", Mentions: []string{"council"}}); other == first {
		t.Fatalf("@council picked %s, who is busy", other)
	}
	// A member that asks for the council means another one.
	if to := r.post(as(first), contract.PostRequest{Text: "Take this", Mentions: []string{"council"}}); to == first {
		t.Fatal("@council reached the member that wrote it")
	}
	// A reply goes to whoever wrote the post.
	said, e := r.s.Post(r.ctx, as(r.b), contract.PostRequest{Room: r.room, Text: "Done"})
	if e != nil {
		t.Fatal(e)
	}
	if to := r.post(ari, contract.PostRequest{Text: "Nice", ReplyTo: said.Event}); to != r.b {
		t.Fatalf("the reply went to %s, not %s", to, r.b)
	}
}

func TestCouncilAllReachesEveryMemberAndNoCrew(t *testing.T) {
	r := setupCouncil(t)
	for _, tc := range []struct {
		from contract.Principal
		want []contract.SessionID
	}{
		{ari, []contract.SessionID{r.a, r.b, r.c}},
		{as(r.b), []contract.SessionID{r.a, r.c}},
	} {
		posted, e := r.s.Post(r.ctx, tc.from, contract.PostRequest{Room: r.room, Text: "Hello", Mentions: []string{"council-all"}})
		if e != nil {
			t.Fatal(e)
		}
		for _, id := range []contract.SessionID{r.a, r.b, r.c, r.worker} {
			var got int
			if err := r.s.store.Read().QueryRowContext(r.ctx, "SELECT count(*) FROM deliveries WHERE seq=? AND to_kind='session' AND to_id=? AND wake=1", posted.Seq, id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want := slices.Contains(tc.want, id); (got == 1) != want {
				t.Fatalf("from %v: %s got %d deliveries, want one: %v", tc.from, id, got, want)
			}
		}
	}
}

func TestAMemberThatCannotReceiveIsSkipped(t *testing.T) {
	r := setupCouncil(t)
	first := r.post(ari, contract.PostRequest{Text: "Look at the build"})
	r.exec("UPDATE boxes SET state='failed' WHERE session=?", first)
	if to := r.post(ari, contract.PostRequest{Text: "And the docs"}); to == first {
		t.Fatal("the follow-up went to a member whose box failed")
	}
	// What a worker says to a failed parent reaches another member.
	r.exec("UPDATE boxes SET state='failed' WHERE session=?", r.a)
	if to := r.post(as(r.worker), contract.PostRequest{Text: "I am stuck", Mentions: []string{"parent"}}); to == r.a || to == r.worker {
		t.Fatalf("the worker's post went to %s", to)
	}
}

// A helper reaches every member, not only its parent, and still no helper of another member.
func TestAHelperReachesEveryMember(t *testing.T) {
	r := setupCouncil(t)
	for _, member := range []contract.SessionID{r.a, r.b, r.c} {
		if to := r.post(as(r.worker), contract.PostRequest{Text: "Please look", Mentions: []string{r.session(member).Name}}); to != member {
			t.Fatalf("the post went to %s, not %s", to, member)
		}
	}
	other, e := r.s.SessionStart(r.ctx, as(r.b), contract.SessionStartRequest{Room: r.room, Profile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	_, e = r.s.Post(r.ctx, as(r.worker), contract.PostRequest{Room: r.room, Text: "Please look", Mentions: []string{r.session(other.Session).Name}})
	if e == nil || e.Code != contract.ErrForbidden || !strings.Contains(e.Message, "any member of the council") {
		t.Fatalf("another member's helper: %+v", e)
	}
}

func TestAMemberReadsWhatWasSaidWithoutIt(t *testing.T) {
	r := setupCouncil(t)
	first := r.post(ari, contract.PostRequest{Text: "Look at the build"})
	name := r.session(first).Name
	if _, e := r.s.Post(r.ctx, as(first), contract.PostRequest{Room: r.room, Text: "The build is fixed"}); e != nil {
		t.Fatal(e)
	}
	other := r.b
	if first == r.b {
		other = r.c
	}
	posted, e := r.s.Post(r.ctx, ari, contract.PostRequest{Room: r.room, Text: "Check that", Mentions: []string{r.session(other).Name}})
	if e != nil {
		t.Fatal(e)
	}
	event, err := r.s.store.Event(r.ctx, posted.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := event.Body.(contract.PostCreated).Council, "the owner: Look at the build\n"+name+": The build is fixed"; got != want {
		t.Fatalf("history %q, want %q", got, want)
	}
}

func TestEveryMemberManagesTheCrewAndSharesHosts(t *testing.T) {
	r := setupCouncil(t)
	if to := r.post(as(r.b), contract.PostRequest{Text: "Stop that", Mentions: []string{"worker"}}); to != r.worker {
		t.Fatalf("went to %s", to)
	}
	grants, err := r.s.store.ListActiveGrants(r.ctx, r.room, as(r.b), r.s.now())
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants of a second member: %+v %v", grants, err)
	}
	r.exec("INSERT INTO operations(id,kind,room,by_kind,by_id,class,state,card,args,args_sha256,created_at,expires_at) VALUES('op','hostexec.run',?,'session',?,'auto','approved',x'00',x'00',x'00',0,1)", r.room, r.b)
	if err := r.s.store.StartHostexec(r.ctx, store.HostexecRun{Op: "op", Grant: grants[0].ID, Host: "host"}, as(r.b), r.room, r.s.now()); err != nil {
		t.Fatal(err)
	}
	if grants, err = r.s.store.ListActiveGrants(r.ctx, r.room, as(r.worker), r.s.now()); err != nil || len(grants) != 0 {
		t.Fatalf("grants of a worker: %+v %v", grants, err)
	}
	if _, e := r.s.SessionClose(r.ctx, as(r.worker), contract.SessionCloseRequest{Session: r.b}); e == nil {
		t.Fatal("a worker closed a member")
	}
	helper, e := r.s.SessionStart(r.ctx, as(r.worker), contract.SessionStartRequest{Room: r.room, Name: "helper", Profile: "test", Goal: "Help"})
	if e != nil {
		t.Fatal(e)
	}
	r.exec("INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('t1',?,1,'','',0,0,0,0)", helper.Session)
	if _, e := r.s.SessionClose(r.ctx, as(r.c), contract.SessionCloseRequest{Session: r.worker}); e == nil || !strings.Contains(e.Message, "helper still working") {
		t.Fatalf("closing over a working helper: %v", e)
	}
	if _, e := r.s.SessionClose(r.ctx, as(r.c), contract.SessionCloseRequest{Session: r.worker, WithHelpers: true}); e != nil {
		t.Fatal(e)
	}
}

func TestMembersJoinAndLeave(t *testing.T) {
	r := setupCouncil(t)
	if name := r.session(r.a).Name; name == "root" {
		t.Fatal("a member is still called root")
	}
	if !strings.Contains(r.session(r.b).Soul, "break it") {
		t.Fatalf("%+v", r.session(r.b))
	}
	if _, e := r.s.CouncilAdd(r.ctx, as(r.worker), contract.CouncilAddRequest{Room: r.room, Soul: "Me too."}); e == nil {
		t.Fatal("a worker added a member")
	}
	if _, e := r.s.CouncilAdd(r.ctx, ari, contract.CouncilAddRequest{Room: r.room, Soul: "Come as a newcomer.", Session: "worker"}); e != nil {
		t.Fatal(e)
	}
	if got := r.session(r.worker); got.Parent != "" || got.Soul != "Come as a newcomer." {
		t.Fatalf("%+v", got)
	}
	job, e := r.s.SessionStart(r.ctx, as(r.worker), contract.SessionStartRequest{Room: r.room, Profile: "test", Goal: "Help"})
	if e != nil {
		t.Fatal(e)
	}
	removed, e := r.s.CouncilRemove(r.ctx, ari, contract.CouncilRemoveRequest{Session: r.worker})
	if e != nil {
		t.Fatal(e)
	}
	left, moved := r.session(r.worker), r.session(job.Session)
	if left.Parent == "" || moved.Parent != left.Parent || removed.To != r.session(left.Parent).Name {
		t.Fatalf("left %+v, its job %+v, to %s", left, moved, removed.To)
	}
	for _, id := range []contract.SessionID{r.b, r.c} {
		if _, e := r.s.CouncilRemove(r.ctx, ari, contract.CouncilRemoveRequest{Session: id}); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := r.s.CouncilRemove(r.ctx, ari, contract.CouncilRemoveRequest{Session: r.a}); e == nil {
		t.Fatal("the last member left")
	}
	grants, err := r.s.store.ListActiveGrants(r.ctx, r.room, as(r.a), r.s.now())
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants after going back to one member: %+v %v", grants, err)
	}
}

func TestRootMeansAMemberAfterTheFirstRootLeft(t *testing.T) {
	r := setupCouncil(t)
	asked, e := r.s.CouncilAsk(r.ctx, as(r.a), contract.CouncilAskRequest{Room: r.room, Question: "Drop the cache?"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e := r.s.CouncilRemove(r.ctx, ari, contract.CouncilRemoveRequest{Session: r.a}); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"root", "council"} {
		if got, err := r.s.store.SessionByName(r.ctx, r.room, name); err != nil || got.ID != r.b && got.ID != r.c {
			t.Fatalf("%s is %+v: %v", name, got, err)
		}
	}
	if _, e := r.s.SessionClose(r.ctx, as(r.b), contract.SessionCloseRequest{Session: "root"}); e == nil {
		t.Fatal("close root closed a session")
	}
	// The vote it asked for reaches a member.
	for _, id := range []contract.SessionID{r.b, r.c} {
		r.answer(asked.Vote, id, contract.VoteYes)
	}
	if n := len(r.closed(r.b)) + len(r.closed(r.c)); n != 1 || len(r.closed(r.a)) != 0 {
		t.Fatalf("%d members read the result", n)
	}
}

func TestAVoteClosesInARoomWithNobodyLeft(t *testing.T) {
	r := setupCouncil(t)
	asked, e := r.s.CouncilAsk(r.ctx, as(r.a), contract.CouncilAskRequest{Room: r.room, Question: "Drop the cache?"})
	if e != nil {
		t.Fatal(e)
	}
	r.exec("UPDATE sessions SET closed_at=1 WHERE room=?", r.room)
	if err := r.s.store.CloseVotes(r.ctx, r.s.now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := r.s.store.Read().QueryRowContext(r.ctx, "SELECT COUNT(*) FROM votes WHERE id=? AND closed_at=0", asked.Vote).Scan(&open); err != nil || open != 0 {
		t.Fatalf("%d votes are open: %v", open, err)
	}
}

// closed returns the closed vote each session was told about, newest last.
func (r councilRoom) closed(to contract.SessionID) []contract.VoteClosed {
	r.Helper()
	rows, err := r.s.store.Read().QueryContext(r.ctx, "SELECT e.seq FROM events e JOIN deliveries d ON d.seq=e.seq WHERE e.type='vote.closed' AND d.to_id=? ORDER BY e.seq", to)
	if err != nil {
		r.Fatal(err)
	}
	defer rows.Close()
	var out []contract.VoteClosed
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			r.Fatal(err)
		}
		event, err := r.s.store.Event(r.ctx, seq)
		if err != nil {
			r.Fatal(err)
		}
		out = append(out, event.Body.(contract.VoteClosed))
	}
	return out
}

func (r councilRoom) answer(vote contract.VoteID, member contract.SessionID, answer contract.VoteAnswer) {
	r.Helper()
	if _, e := r.s.CouncilAnswer(r.ctx, as(member), contract.CouncilAnswerRequest{Vote: vote, Answer: answer, Reason: "because"}); e != nil {
		r.Fatal(e)
	}
}

func TestAVoteOpensWhenAllAnswered(t *testing.T) {
	for _, tc := range []struct {
		b, c   contract.VoteAnswer
		passed bool
	}{
		{contract.VoteYes, contract.VoteNo, true},
		{contract.VoteFix, contract.VoteFix, true},
		{contract.VoteNo, contract.VoteNo, false},
	} {
		r := setupCouncil(t)
		asked, e := r.s.CouncilAsk(r.ctx, as(r.a), contract.CouncilAskRequest{Room: r.room, Question: "Drop the cache?"})
		if e != nil {
			t.Fatal(e)
		}
		r.answer(asked.Vote, r.b, tc.b)
		if got := r.closed(r.a); len(got) != 0 {
			t.Fatalf("opened early: %+v", got)
		}
		if _, e := r.s.CouncilAnswer(r.ctx, as(r.b), contract.CouncilAnswerRequest{Vote: asked.Vote, Answer: contract.VoteNo, Reason: "again"}); e == nil {
			t.Fatal("a member answered twice")
		}
		if _, e := r.s.CouncilAnswer(r.ctx, as(r.worker), contract.CouncilAnswerRequest{Vote: asked.Vote, Answer: contract.VoteNo, Reason: "me"}); e == nil {
			t.Fatal("a worker answered")
		}
		r.answer(asked.Vote, r.c, tc.c)
		if got := r.closed(r.a); len(got) != 1 || got[0].Passed != tc.passed || len(got[0].Answers) != 3 {
			t.Fatalf("%s and %s: %+v", tc.b, tc.c, got)
		}
	}
}

func TestAVoteOpensAfterTenMinutesAndALateAnswerStillArrives(t *testing.T) {
	r := setupCouncil(t)
	asked, e := r.s.CouncilAsk(r.ctx, as(r.a), contract.CouncilAskRequest{Room: r.room, Question: "Drop the cache?"})
	if e != nil {
		t.Fatal(e)
	}
	r.answer(asked.Vote, r.b, contract.VoteNo)
	start := r.s.now()
	r.s.now = func() time.Time { return start.Add(9 * time.Minute) }
	if err := r.s.FailureNotices(r.ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.closed(r.a); len(got) != 0 {
		t.Fatalf("opened early: %+v", got)
	}
	r.s.now = func() time.Time { return start.Add(10 * time.Minute) }
	if err := r.s.FailureNotices(r.ctx); err != nil {
		t.Fatal(err)
	}
	// One yes, the asker's, and one no is a tie.
	if got := r.closed(r.a); len(got) != 1 || got[0].Passed || len(got[0].Answers) != 3 {
		t.Fatalf("%+v", got)
	}
	r.answer(asked.Vote, r.c, contract.VoteYes)
	if got := r.closed(r.a); len(got) != 2 || !got[1].Late || len(got[1].Answers) != 1 {
		t.Fatalf("late: %+v", got)
	}
}

func TestOneMemberReceivesPostsButCannotHoldAVote(t *testing.T) {
	s, id, root, ctx := setupRoot(t)
	if _, e := s.CouncilAsk(ctx, as(root), contract.CouncilAskRequest{Room: id, Question: "Anyone?"}); e == nil || !strings.Contains(e.Message, "one member") {
		t.Fatalf("%v", e)
	}
	r := councilRoom{T: t, s: s, ctx: ctx, room: id, a: root}
	r.exec("UPDATE boxes SET state='failed' WHERE session=?", root)
	// A post still queues for the only member while its box is down.
	if to := r.post(ari, contract.PostRequest{Text: "Hello"}); to != root {
		t.Fatalf("went to %s", to)
	}
	session, err := s.store.Session(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	vars, err := s.sessionPrompt(ctx, session, contract.BoxSize{}, nil)
	if err != nil || len(vars.Council) != 0 {
		t.Fatalf("%+v %v", vars, err)
	}
}

func TestANameWithASpaceIsMentionedWithAHyphen(t *testing.T) {
	r := setupCouncil(t)
	rename := func(id contract.SessionID, name string) *contract.Error {
		_, problem := r.s.SessionRename(r.ctx, ari, contract.SessionRenameRequest{Session: id, Name: name})
		return problem
	}
	if problem := rename(r.b, "Brother Opus"); problem != nil {
		t.Fatal(problem)
	}
	for _, mention := range []string{"Brother-Opus", "brother-opus", "Brother Opus"} {
		found, err := r.s.store.SessionByName(r.ctx, r.room, mention)
		if err != nil || found.ID != r.b || found.Name != "Brother Opus" {
			t.Fatalf("%q found %+v %v", mention, found, err)
		}
	}
	if to := r.post(ari, contract.PostRequest{Text: "@Brother-Opus hello", Mentions: []string{"Brother-Opus"}}); to != r.b {
		t.Fatalf("went to %s", to)
	}
	for _, mention := range []string{"Brother-Opus", "Brother Opus", "@Brother Opus"} {
		if to := r.post(as(r.c), contract.PostRequest{Text: "Hello", Mentions: []string{mention}}); to != r.b {
			t.Fatalf("%q went to %s", mention, to)
		}
		if found, err := r.s.store.SessionInRoom(r.ctx, r.room, strings.TrimPrefix(mention, "@")); err != nil || found != r.b {
			t.Fatalf("history of %q: %s %v", mention, found, err)
		}
	}
	if problem := rename(r.c, "brother-opus"); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("two agents share a mention: %v", problem)
	}
	for _, name := range []string{"Brother  Opus", " Opus", "Opus ", "council all"} {
		if problem := rename(r.c, name); problem == nil || problem.Code != contract.ErrInvalid {
			t.Fatalf("%q: %v", name, problem)
		}
	}
	// The same agent may swap the hyphen for a space, and its old name keeps reaching it.
	if problem := rename(r.b, "Brother-Opus"); problem != nil {
		t.Fatal(problem)
	}
	if problem := rename(r.b, "Brother Opus"); problem != nil {
		t.Fatal(problem)
	}
	if problem := rename(r.b, "Sam"); problem != nil {
		t.Fatal(problem)
	}
	if found, err := r.s.store.SessionByName(r.ctx, r.room, "Brother-Opus"); err != nil || found.ID != r.b {
		t.Fatalf("the old name found %+v %v", found, err)
	}
}

func TestOneMemberProtectsWorkingHelpersAndRepliesReachTheirAuthor(t *testing.T) {
	s, id, member, worker, kid, ctx := receiveTree(t)
	r := councilRoom{T: t, s: s, ctx: ctx, room: id, a: member}
	said, e := s.Post(ctx, as(kid), contract.PostRequest{Room: id, Text: "Finished"})
	if e != nil {
		t.Fatal(e)
	}
	if to := r.post(ari, contract.PostRequest{Text: "Thanks", ReplyTo: said.Event}); to != kid {
		t.Fatalf("reply went to %s", to)
	}
	r.exec("INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('t1',?,1,'','',0,0,0,0)", kid)
	if _, e := s.SessionClose(ctx, as(member), contract.SessionCloseRequest{Session: worker}); e == nil || !strings.Contains(e.Message, "still working") {
		t.Fatalf("closing over a working helper: %v", e)
	}
}

func TestLegacyMemberKeepsAnAddressableNameAfterLeaving(t *testing.T) {
	for _, path := range []string{"add", "promote"} {
		t.Run(path, func(t *testing.T) {
			s, id, first, ctx := setupRoot(t)
			r := councilRoom{T: t, s: s, ctx: ctx, room: id, a: first}
			r.exec("UPDATE sessions SET name='root' WHERE id=?", first)
			if path == "add" {
				r.add("Check the build.")
			} else if _, e := s.CouncilAdd(ctx, ari, contract.CouncilAddRequest{Room: id, Session: "worker", Soul: "Check the build."}); e != nil {
				t.Fatal(e)
			}
			name := r.session(first).Name
			if _, e := s.CouncilRemove(ctx, ari, contract.CouncilRemoveRequest{Session: first}); e != nil {
				t.Fatal(e)
			}
			if got := r.post(ari, contract.PostRequest{Text: "Hello", Mentions: []string{name}}); got != first {
				t.Fatalf("%s reached %s, want %s", name, got, first)
			}
		})
	}
}
