package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestRecordPROpenIsAtomic(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRoom(ctx, "room", "room", now); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRoomRepo(ctx, "room", "owner/repo", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.ExecContext(ctx, "INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s','room','s','p','ready','',0)"); err != nil {
		t.Fatal(err)
	}
	from := contract.Principal{Kind: contract.PrincipalSession, Session: "s"}
	event := contract.Event{ID: "opened", Time: now, Room: "room", From: from, Body: contract.PostCreated{Text: "PR opened"}}
	delivery := contract.Delivery{To: from, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}}

	// The second delivery repeats the first, so the transaction fails after the owner and event rows are written.
	failing := contract.Event{ID: "failing", Time: now, Room: "room", From: from, Body: contract.PostCreated{Text: "PR opened"}}
	if err := s.RecordPROpen(ctx, "owner/repo", 2, "s", "v2/test", "title", "url", failing, []contract.Delivery{delivery, delivery}); err == nil {
		t.Fatal("duplicate delivery accepted")
	}
	var owners, events, deliveries int
	if err := s.Read().QueryRowContext(ctx, "SELECT count(*) FROM pr_owners WHERE number=2").Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if err := s.Read().QueryRowContext(ctx, "SELECT count(*) FROM events WHERE id='failing'").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if owners != 0 || events != 0 {
		t.Fatalf("failed open kept owner %d and event %d", owners, events)
	}

	if err := s.RecordPROpen(ctx, "owner/repo", 1, "s", "v2/test", "title", "url", event, []contract.Delivery{delivery}); err != nil {
		t.Fatal(err)
	}
	var session, goal, approved string
	if err := s.Read().QueryRowContext(ctx, "SELECT session,goal,approved_head FROM pr_owners WHERE repo='owner/repo' AND number=1").Scan(&session, &goal, &approved); err != nil {
		t.Fatal(err)
	}
	if session != "s" || goal != "" || approved != "" {
		t.Fatalf("owner %q goal %q approved %q", session, goal, approved)
	}
	if err := s.Read().QueryRowContext(ctx, "SELECT count(*) FROM deliveries WHERE to_id='s' AND seq=(SELECT seq FROM events WHERE id='opened')").Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", deliveries)
	}
}

func TestCloseHandsPRsThroughSubtree(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRoom(ctx, "room", "room", now); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRoomRepo(ctx, "room", "owner/repo", true); err != nil {
		t.Fatal(err)
	}
	_, err = s.writer.ExecContext(ctx, "INSERT INTO sessions(id,room,name,parent,profile,state,goal,created_at) VALUES ('root','room','root',NULL,'p','ready','',0),('parent','room','parent','root','p','ready','',0),('leaf','room','leaf','parent','p','ready','',0)")
	if err != nil {
		t.Fatal(err)
	}
	event := func(id string) contract.Event {
		return contract.Event{ID: contract.EventID(id), Time: now, Room: "room", From: contract.Principal{Kind: contract.PrincipalOwner}, Body: contract.PostCreated{Text: id}}
	}
	if err := s.RecordPROpen(ctx, "owner/repo", 1, "leaf", "v2/test", "title", "url", event("open-leaf"), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordPROpen(ctx, "owner/repo", 2, "parent", "v2/test", "title", "url", event("open-parent"), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseSession(ctx, "leaf", event("close-leaf")); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseSession(ctx, "parent", event("close-parent")); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.Read().QueryRowContext(ctx, "SELECT count(*) FROM pr_owners WHERE session='root'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("handed off %d PRs: %v", count, err)
	}
	if err := s.RecordPROpen(ctx, "owner/repo", 3, "leaf", "v2/test", "title", "url", event("late-open"), nil); err != nil {
		t.Fatal(err)
	}
	var owner string
	if err := s.Read().QueryRowContext(ctx, "SELECT session FROM pr_owners WHERE number=3").Scan(&owner); err != nil || owner != "root" {
		t.Fatalf("late PR owner = %q: %v", owner, err)
	}
	if err := s.CloseSession(ctx, "root", event("close-root")); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordPROpen(ctx, "owner/repo", 4, "leaf", "v2/test", "title", "url", event("no-owner"), nil); err == nil {
		t.Fatal("accepted PR with no open ancestor")
	}
}

func TestTrackPRKeepsAnOpenOwnerAndRetakesAFinishedRow(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRoom(ctx, "room", "room", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.writer.ExecContext(ctx, "INSERT INTO sessions(id,room,name,parent,profile,state,goal,created_at) VALUES ('a','room','a',NULL,'p','ready','',0),('b','room','b','a','p','ready','',0)"); err != nil {
		t.Fatal(err)
	}
	row := func(session contract.SessionID) TrackedPR {
		return TrackedPR{HeadRepo: "fork/repo", PrSummary: contract.PrSummary{Repo: "upstream/repo", Number: 1, URL: "u", Title: "t", Author: "x", Session: session, State: contract.PrOpen, Head: "h"}}
	}
	if err := s.TrackPR(ctx, row("a"), false); err != nil {
		t.Fatal("a repository no room lists must be trackable:", err)
	}
	if err := s.TrackPR(ctx, row("a"), false); err != nil {
		t.Fatal(err)
	}
	if err := s.TrackPR(ctx, row("b"), false); !errors.Is(err, ErrPRTracked) {
		t.Fatal(err)
	}
	if _, err := s.writer.ExecContext(ctx, "UPDATE pr_owners SET state='merged',branch='old',ci='success',own_wake_at=5,baseline=0"); err != nil {
		t.Fatal(err)
	}
	if err := s.TrackPR(ctx, row("b"), false); err != nil {
		t.Fatal(err)
	}
	got, err := s.PR(ctx, "upstream/repo", 1)
	if err != nil || got.Session != "b" || got.State != contract.PrOpen || got.CI != "" || got.OwnWakeAt != 0 || !got.Baseline {
		t.Fatalf("%+v %v", got, err)
	}
	if owns, err := s.OwnsPRBranch(ctx, "upstream/repo", "b", "old"); err != nil || owns {
		t.Fatalf("a new owner inherited the branch: %v %v", owns, err)
	}
}

func TestOwnsPRUsesRecordedSessionOnly(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRoom(ctx, "room", "room", time.Now()); err != nil {
		t.Fatal(err)
	}
	_, err = s.writer.ExecContext(ctx, "INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES ('lead','room','lead','p','ready','',0),('sibling','room','sibling','p','ready','',0)")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.writer.ExecContext(ctx, "INSERT INTO sessions(id,room,parent,name,profile,state,goal,created_at) VALUES ('mid','room','lead','mid','p','ready','',0),('owner','room','mid','owner','p','ready','',0),('child','room','owner','child','p','ready','',0)")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.TrackPR(ctx, TrackedPR{PrSummary: contract.PrSummary{Repo: "Acme/App", Number: 7, Session: "owner", State: "closed"}}, false); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		repo    contract.RepoName
		session contract.SessionID
		number  int
		want    bool
	}{
		{"acme/app", "owner", 7, true}, {"ACME/APP", "owner", 7, true}, {"acme/app", "sibling", 7, false},
		{"acme/app", "mid", 7, true}, {"acme/app", "lead", 7, true}, {"acme/app", "child", 7, false}, {"acme/app", "", 7, false}, {"acme/other", "owner", 7, false}, {"acme/app", "owner", 8, false},
	} {
		got, err := s.OwnsPR(ctx, tt.repo, tt.session, tt.number)
		if err != nil || got != tt.want {
			t.Errorf("%+v: %v %v", tt, got, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OwnsPR(ctx, "acme/app", "owner", 7); err == nil {
		t.Fatal("closed store hid error")
	}
}

// Open PR push rights cover the parent team and ancestors, not unrelated trees.
// Closed PRs grant no push rights, even to their owner.
func TestOwnsPRBranchFollowsAncestors(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRoom(ctx, "room", "room", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.writer.ExecContext(ctx, "INSERT INTO sessions(id,room,name,parent,profile,state,goal,created_at) VALUES ('lead','room','lead',NULL,'p','ready','',0),('w','room','w','lead','p','ready','',0),('ww','room','ww','w','p','ready','',0),('peer','room','peer',NULL,'p','ready','',0),('sibling','room','sibling','lead','p','ready','',0),('cousin','room','cousin','sibling','p','ready','',0)"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.writer.ExecContext(ctx, "INSERT INTO pr_owners(repo,number,session,goal,approved_head,head_repo,url,title,author,draft,state,head,meta,branch) VALUES ('o/r',1,'lead','','','o/r','u','t','x',0,'open','h','{}','feature'),('o/r',2,'lead','','','o/r','u','t','x',0,'merged','h','{}','done'),('o/r',3,'w','','','o/r','u','t','x',0,'open','h','{}','mine'),('o/r',4,'cousin','','','o/r','u','t','x',0,'open','h','{}','cousin-pr'),('o/r',5,'sibling','','','o/r','u','t','x',0,'closed','h','{}','closed-pr')"); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		session contract.SessionID
		branch  string
		want    bool
	}{
		{"w", "cousin-pr", true}, {"sibling", "mine", true}, {"ww", "cousin-pr", false}, {"lead", "cousin-pr", true}, {"peer", "cousin-pr", false}, {"unknown", "feature", false}, {"w", "closed-pr", false}, {"lead", "closed-pr", false},
		{"lead", "feature", true}, {"w", "feature", true}, {"ww", "feature", true}, {"peer", "feature", false},
		{"w", "done", false}, {"lead", "done", false}, {"w", "mine", true}, {"lead", "mine", true}, {"peer", "mine", false}, {"ww", "mine", true}, {"", "feature", false},
	} {
		if got, err := s.OwnsPRBranch(ctx, "o/r", tt.session, tt.branch); err != nil || got != tt.want {
			t.Errorf("%+v: %v %v", tt, got, err)
		}
	}
}

func TestTrackPRRetakePreservesKnownBranchAndRecoversOnlyTrustedRef(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRoom(ctx, "room", "room", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.ExecContext(ctx, `INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s','room','s','p','ready','',0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.AddBranch(ctx, "Owner/Repo", "s", "feature", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	for i, headRepo := range []contract.RepoName{"", "fork/repo", "OWNER/REPO"} {
		pr := TrackedPR{HeadRepo: headRepo, HeadBranch: "feature", PrSummary: contract.PrSummary{Repo: "owner/repo", Number: i + 1, Session: "s", State: contract.PrOpen}}
		if err := s.TrackPR(ctx, pr, false); err != nil {
			t.Fatal(err)
		}
		var branch string
		if err := s.Read().QueryRowContext(ctx, "SELECT branch FROM pr_owners WHERE number=?", i+1).Scan(&branch); err != nil {
			t.Fatal(err)
		}
		if (branch == "feature") != (i == 2) {
			t.Fatalf("head repo %q gave branch %q", headRepo, branch)
		}
	}
	// Retaking a finished row as the same owner keeps a previously recorded nonempty branch.
	if _, err := s.writer.ExecContext(ctx, "UPDATE pr_owners SET state='closed' WHERE number=3"); err != nil {
		t.Fatal(err)
	}
	if err := s.TrackPR(ctx, TrackedPR{PrSummary: contract.PrSummary{Repo: "OWNER/REPO", Number: 3, Session: "s", State: contract.PrOpen}}, false); err != nil {
		t.Fatal(err)
	}
	var branch string
	if err := s.Read().QueryRowContext(ctx, "SELECT branch FROM pr_owners WHERE number=3").Scan(&branch); err != nil || branch != "feature" {
		t.Fatalf("branch %q: %v", branch, err)
	}
}

func TestTaskSettlementTransfersWatchesAndWithdrawsQuestions(t *testing.T) {
	ctx, s := t.Context(), responsibilityStore(t)
	if _, err := s.writer.Exec(addOperationTask + ";" + addPR + `;
INSERT INTO issue_owners(repo,number,session,url,title,author,state) VALUES('repo',2,'c','','','','closed'),('repo',3,'other','','','','open');
INSERT INTO questions(id,room,session,text,state,asked_at) VALUES('q','r','c','private','pending',1),('old','r','s','old','answered',1),('other','r','other','other','pending',1)`); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelTask(ctx, "r", contract.Principal{Kind: contract.PrincipalOwner}, "s"); err != nil {
		t.Fatal(err)
	}
	if pr, err := s.PR(ctx, "repo", 1); err != nil || pr.Session != "root" {
		t.Fatalf("lead PR: %+v, %v", pr, err)
	}
	for number, want := range map[int]contract.SessionID{2: "root", 3: "other"} {
		if issue, err := s.Issue(ctx, "repo", number); err != nil || issue.Session != want {
			t.Fatalf("issue %d: %+v, %v", number, issue, err)
		}
	}
	for id, want := range map[contract.QuestionID]contract.QuestionState{"q": contract.QuestionStateWithdrawn, "old": contract.QuestionStateAnswered, "other": contract.QuestionStatePending} {
		if q, err := s.Question(ctx, id); err != nil || q.State != want {
			t.Fatalf("question %s: %+v, %v", id, q, err)
		}
	}
	var home contract.SessionID
	var deliveries int
	if err := s.Read().QueryRow(`SELECT home,(SELECT count(*) FROM deliveries WHERE seq=e.seq) FROM events e WHERE type='question.withdrawn'`).Scan(&home, &deliveries); err != nil || home != "c" || deliveries != 0 {
		t.Fatalf("withdrawal home=%q deliveries=%d: %v", home, deliveries, err)
	}
	if err := s.AnswerQuestion(ctx, "q", "late", contract.Event{}, nil); !errors.Is(err, ErrQuestionNotWaiting) {
		t.Fatalf("late answer: %v", err)
	}
	if _, err := s.AskQuestion(ctx, contract.Question{Room: "r", Session: "c"}, contract.Event{}, ""); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("late question: %v", err)
	}
}

func TestTaskLateGitHubResponses(t *testing.T) {
	ctx, s, now := t.Context(), responsibilityStore(t), time.Now()
	if _, err := s.writer.Exec(addOperationTask + ";" + addPR + "; UPDATE task_cycles SET deadline=2"); err != nil {
		t.Fatal(err)
	}
	// Before the expiry timer runs, a poll must already wake root.
	pr := contract.PrSummary{Repo: "repo", Number: 1, Session: "s", State: contract.PrOpen, CI: contract.PrCISuccess}
	change := contract.PrChange{PR: pr, Kinds: []contract.PrChangeKind{contract.PrChangeCIPassed}}
	if err := s.ApplyPRPoll(ctx, GitHubPass{PRs: []PRUpdate{{PR: pr, Was: contract.PrOpen, Change: &change}}}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ExpireTasks(ctx, now); err != nil {
		t.Fatal(err)
	}
	// New watches are refused. A PR that GitHub already created needs an owner.
	if err := s.TrackPR(ctx, TrackedPR{PrSummary: contract.PrSummary{Repo: "repo", Number: 2, Session: "c", State: contract.PrOpen}}, false); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("late PR track: %v", err)
	}
	if err := s.TrackIssue(ctx, TrackedIssue{IssueSummary: contract.IssueSummary{Repo: "repo", Number: 3, Session: "s", State: contract.IssueOpen}}, false); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("late issue track: %v", err)
	}
	event := contract.Event{ID: "opened", Time: now, Room: "r", From: contract.Principal{Kind: contract.PrincipalSession, Session: "c"}, Body: contract.PrOpened{Repo: "repo", Number: 2, Session: "c", URL: "url"}}
	if err := s.RecordPROpen(ctx, "repo", 2, "c", "branch", "title", "url", event, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PR(ctx, "repo", 2); err != nil || got.Session != "root" {
		t.Fatalf("late PR: %+v, %v", got, err)
	}
	var wakes int
	if err := s.Read().QueryRow(`SELECT count(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE e.type IN ('github.pr.opened','github.pr.changed') AND d.to_id='root' AND d.wake`).Scan(&wakes); err != nil || wakes != 2 {
		t.Fatalf("root GitHub wakes=%d, %v", wakes, err)
	}
}
