package engine

import (
	"slices"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestGroupPostSkipsEndedTasksButExplicitMentionsStillFail(t *testing.T) {
	s, room, worker, ctx := setup(t)
	tree, err := s.store.RoomTree(ctx, room)
	if err != nil {
		t.Fatal(err)
	}
	root := contract.Principal{Kind: contract.PrincipalSession, Session: tree.Root()}
	peer, e := s.SessionStart(ctx, root, contract.SessionStartRequest{Room: room, Name: "peer", Profile: "test", Goal: "Do the work"})
	if e != nil {
		t.Fatal(e)
	}
	sibling := contract.Principal{Kind: contract.PrincipalSession, Session: peer.Session}
	ended, e := s.TaskStart(ctx, root, taskRequest())
	if e != nil {
		t.Fatal(e)
	}
	if _, e := s.TaskCancel(ctx, root, contract.TaskCancelRequest{Lead: ended.Task.Lead}); e != nil {
		t.Fatal(e)
	}
	// The deadline can pass before the expiry alarm commits a terminal state.
	req := taskRequest()
	req.Name, req.ClientID = "overdue", "overdue"
	overdue, e := s.TaskStart(ctx, root, req)
	if e != nil {
		t.Fatal(e)
	}
	sqlExec(t, s.store, `UPDATE task_cycles SET deadline=1 WHERE lead=?`, overdue.Task.Lead)

	for _, tc := range []struct {
		from     contract.Principal
		mentions []string
		want     []contract.SessionID
		reply    contract.ReplyKind
	}{
		{contract.Principal{Kind: contract.PrincipalOwner}, []string{"root", "everyone", "peer"}, []contract.SessionID{root.Session, worker, peer.Session}, contract.ReplyFinal},
		{root, []string{"everyone"}, []contract.SessionID{worker, peer.Session}, contract.ReplyNone},
		{root, []string{"children"}, []contract.SessionID{worker, peer.Session}, contract.ReplyNone},
		{sibling, []string{"siblings"}, []contract.SessionID{worker}, contract.ReplyNone},
		{sibling, []string{"siblings", "worker"}, []contract.SessionID{worker}, contract.ReplyPost},
	} {
		sent, e := s.Post(ctx, tc.from, contract.PostRequest{Room: room, Text: "update", Mentions: tc.mentions})
		if e != nil {
			t.Fatalf("%v: %v", tc.mentions, e)
		}
		event, err := s.store.Event(ctx, sent.Seq)
		if err != nil {
			t.Fatal(err)
		}
		mentions := event.Body.(contract.PostCreated).Mentions
		count := rows(t, s.store, `SELECT count(*) FROM deliveries WHERE seq=?`, sent.Seq)
		if count != len(tc.want) || len(mentions) != count {
			t.Fatalf("%v: %d deliveries, mentions %+v", tc.mentions, count, mentions)
		}
		for _, id := range tc.want {
			wakes := rows(t, s.store, `SELECT count(*) FROM deliveries WHERE seq=? AND to_id=? AND reply_kind=? AND wake`, sent.Seq, id, tc.reply)
			if wakes != 1 || !slices.Contains(mentions, contract.Principal{Kind: contract.PrincipalSession, Session: id}) {
				t.Fatalf("%v to %s: %d wakes with reply %s, mentions %+v", tc.mentions, id, wakes, tc.reply, mentions)
			}
		}
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	for _, mentions := range [][]string{{"everyone", ended.Task.Name}, {overdue.Task.Name, "everyone"}} {
		if _, e := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: "explicit", Mentions: mentions}); e == nil || e.Code != contract.ErrConflict {
			t.Errorf("%v: expected task conflict, got %v", mentions, e)
		}
	}
	for _, mentions := range [][]string{{ended.Task.Name}, {"children", string(ended.Task.Lead)}, {overdue.Task.Name, "children"}} {
		if _, e := s.Post(ctx, root, contract.PostRequest{Room: room, Text: "explicit", Mentions: mentions}); e == nil || e.Code != contract.ErrConflict {
			t.Errorf("%v: expected task conflict, got %v", mentions, e)
		}
	}
}
