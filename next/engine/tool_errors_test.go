package engine

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/prs/fakegithub"
)

func TestARoomRefusalNamesTheCallersRoom(t *testing.T) {
	s, room, root, ctx := setup(t)
	_, problem := s.SessionList(ctx, sessionCaller(root), contract.SessionListRequest{Room: "horizon"})
	if want := `room "horizon" is not your room; yours is ` + string(room) + `; omit room to use yours`; problem == nil || problem.Code != contract.ErrForbidden || problem.Message != want {
		t.Fatalf("%+v", problem)
	}
}

func TestPrOpenNamesTheMissingBranch(t *testing.T) {
	s, session, ctx := prFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("a missing branch reached GitHub") })
	record, err := s.store.Session(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.ClaimBranch(ctx, record.Repo, session, "pr-worker", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.SetRepositories(&fakeRepos{missing: true})
	_, problem := s.OpSubmit(ctx, sessionCaller(session), contract.OpSubmitRequest{Operation: contract.Operation{Room: record.Room, Kind: "pr.open", Args: contract.PrOpenArgs{Title: "Trial", Base: "main"}}})
	want := "invalid operation: branch pr-worker not found on owner/repo; head defaulted to it; set head to name another branch; wait for the push to succeed before opening the PR"
	if problem == nil || problem.Code != contract.ErrInvalid || problem.Message != want {
		t.Fatalf("%+v", problem)
	}
	_, problem = s.OpSubmit(ctx, sessionCaller(session), contract.OpSubmitRequest{Operation: contract.Operation{Room: record.Room, Kind: "pr.open", Args: contract.PrOpenArgs{Title: "Trial", Base: "main", Head: "pr-worker-docs"}}})
	if want := "invalid operation: branch pr-worker-docs not found on owner/repo; wait for the push to succeed before opening the PR"; problem == nil || problem.Code != contract.ErrInvalid || problem.Message != want {
		t.Fatalf("explicit head: %+v", problem)
	}
	s.SetRepositories(&fakeRepos{err: errors.New("private upstream detail")})
	_, problem = s.OpSubmit(ctx, sessionCaller(session), contract.OpSubmitRequest{Operation: contract.Operation{Room: record.Room, Kind: "pr.open", Args: contract.PrOpenArgs{Title: "Trial", Base: "main"}}})
	if want := "invalid operation: cannot read remote branches on owner/repo to verify head pr-worker"; problem == nil || problem.Code != contract.ErrInvalid || problem.Message != want {
		t.Fatalf("remote failure: %+v", problem)
	}
	_, problem = s.OpSubmit(ctx, sessionCaller(session), contract.OpSubmitRequest{Operation: contract.Operation{Room: record.Room, Kind: "pr.open", Args: contract.PrOpenArgs{Title: "Trial"}}})
	if want := "invalid operation: base is required, such as main"; problem == nil || problem.Code != contract.ErrInvalid || problem.Message != want {
		t.Fatalf("missing base: %+v", problem)
	}
}

func TestIssueTrackNamesARepositoryOutsideTheRoom(t *testing.T) {
	r := newPRRig(t)
	r.github.AddIssue(fakegithub.Issue{Repo: "other/repo", Number: 3, Title: "elsewhere", Author: "someone", State: "OPEN"})
	_, problem := r.s.IssueTrack(r.ctx, sessionCaller(r.child), contract.IssueTrackRequest{Repo: "other/repo", Number: 3})
	if want := "repository other/repo is not in this room; the owner can track it"; problem == nil || problem.Code != contract.ErrForbidden || problem.Message != want {
		t.Fatalf("%+v", problem)
	}
}
