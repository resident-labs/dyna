package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/approve"
	enginegit "github.com/resident-labs/dyna/engine/git"
	"github.com/resident-labs/dyna/engine/prs/fakegithub"
)

type secondaryPRRefs struct {
	fakeRepos
	available bool
}

func (r secondaryPRRefs) Ref(_ context.Context, repo contract.RepoName, ref string) (string, error) {
	if !r.available || repo != "owner/secondary" || ref != "refs/heads/pr-child" {
		return "", errors.New("ref not found")
	}
	return "abc", nil
}

// Intercept creation, then let the real poller read the new PR and wake the opener.
func (r *prRig) expectOpen(t *testing.T, pull fakegithub.Pull, base string) {
	t.Helper()
	transport := prPushTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Path != "/repos/"+string(pull.Repo)+"/pulls" {
			t.Errorf("wrong upstream request: %s %s", req.Method, req.URL.Path)
		}
		var sent contract.PrOpenArgs
		if err := json.NewDecoder(req.Body).Decode(&sent); err != nil || sent.Repo != "" || sent.Head != pull.HeadBranch || sent.Base != base {
			t.Errorf("wrong request body: %+v, %v", sent, err)
		}
		r.github.Add(pull)
		body := fmt.Sprintf(`{"number":%d}`, pull.Number)
		return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	entry := r.s.PrOpen(fakegithub.Token, r.github.Endpoint(), transport)
	if err := r.s.ConfigureOperations(r.ctx, map[contract.OpKind]approve.Entry{"pr.open": entry}, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
}

func TestPrOpenSharesOnlyBranchesTheOpenerCanPush(t *testing.T) {
	const repo = "owner/repo"
	for _, tc := range []struct {
		opener, head string
	}{
		{"root", "helper/feature"}, {"root", "work"},
		{"sibling", "helper/feature"}, {"sibling", "work"},
		{"holder", "work"},
	} {
		t.Run(tc.opener+"/"+tc.head, func(t *testing.T) {
			r := newPRRig(t)
			s, ctx := r.s, r.ctx
			s.SetRepositories(&fakeRepos{})
			sibling, problem := s.SessionStart(ctx, prOwner, contract.SessionStartRequest{Room: r.room, Parent: r.root, Name: "sibling", Profile: "test", Goal: "goal", Repo: repo})
			if problem != nil {
				t.Fatal(problem)
			}
			for branch, session := range map[string]contract.SessionID{"work": r.child, "sibling": sibling.Session} {
				if err := s.store.AddBranch(ctx, repo, session, branch, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			team := map[string]contract.SessionID{"root": r.root, "sibling": sibling.Session, "holder": r.child}
			opener := team[tc.opener]
			checkRights := func(shared bool) {
				t.Helper()
				for name, id := range team {
					want := shared || (id == r.child && tc.head == "work")
					if push, err := enginegit.CanPushBranch(ctx, s.store, repo, id, tc.head); err != nil || push != want {
						t.Errorf("%s push: %v, %v; want %v", name, push, err, want)
					}
					if actions, err := enginegit.CanRunActionsOnBranch(ctx, s.store, repo, id, tc.head); err != nil || actions != want {
						t.Errorf("%s Actions: %v, %v; want %v", name, actions, err, want)
					}
				}
			}
			r.expectOpen(t, fakegithub.Pull{Repo: repo, Number: 37, HeadBranch: tc.head, Rollup: "FAILURE"}, "team/main")
			checkRights(false)
			args := contract.PrOpenArgs{Repo: "Owner/Repo", Title: "Docs", Base: "team/main", Head: tc.head}
			result, problem := s.OpSubmit(ctx, sessionCaller(opener), contract.OpSubmitRequest{Operation: contract.Operation{Room: r.room, Kind: "pr.open", Args: args}})
			if problem != nil || result.Operation.State != contract.OpDone {
				t.Fatalf("open: %+v, %v", result.Operation.Result, problem)
			}
			r.pass(t)
			if got := r.wakes(t, opener); len(got) != 1 || len(got[0].Changes) != 1 || got[0].Changes[0].PR.Number != 37 {
				t.Fatalf("opener wakes: %+v", got)
			}
			checkRights(opener == r.child)
		})
	}
}

func TestPrOpenOnAnotherRoomRepository(t *testing.T) {
	r := newPRRig(t)
	const repo contract.RepoName = "owner/secondary"
	ctx, s, child := r.ctx, r.s, r.child
	if err := s.store.AddRoomRepo(ctx, r.room, repo, false); err != nil {
		t.Fatal(err)
	}
	if err := s.store.AddBranch(ctx, "owner/repo", child, "pr-child", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.store.RecordPushedBranches(ctx, "owner/repo", repo, child, []string{"pr-child", "pr-child-topic"}, time.Unix(2, 0)); err != nil {
		t.Fatal(err)
	}
	pull := fakegithub.Pull{Repo: repo, Number: 37, Title: "Secondary", HeadBranch: "pr-child", Rollup: "FAILURE", ReviewDecision: "CHANGES_REQUESTED"}
	r.expectOpen(t, pull, "main")
	open := func(target contract.RepoName, head string) (contract.OpSubmitResponse, *contract.Error) {
		return s.OpSubmit(ctx, sessionCaller(child), contract.OpSubmitRequest{Operation: contract.Operation{Room: r.room, Kind: "pr.open", Args: contract.PrOpenArgs{Repo: target, Title: "Secondary", Base: "main", Head: head}}})
	}
	s.SetRepositories(&secondaryPRRefs{})
	if _, problem := open(repo, ""); problem == nil || problem.Code != contract.ErrInvalid || !strings.Contains(problem.Message, "branch pr-child not found on owner/secondary") {
		t.Fatalf("missing default head: %v", problem)
	}
	s.SetRepositories(&secondaryPRRefs{available: true})
	if _, problem := open("owner/outside", ""); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("outside room: %v", problem)
	}
	if _, problem := open(repo, "helper/missing"); problem == nil || problem.Code != contract.ErrInvalid || !strings.Contains(problem.Message, "branch helper/missing not found on owner/secondary") {
		t.Fatalf("missing explicit head: %v", problem)
	}
	result, problem := open(repo, "")
	if problem != nil || result.Operation.State != contract.OpDone || result.Operation.Result.PR == nil || result.Operation.Result.PR.URL != fmt.Sprintf("https://github.com/%s/pull/%d", repo, pull.Number) {
		t.Fatalf("open: %+v, %v", result.Operation.Result, problem)
	}
	tracked, err := s.store.PR(ctx, repo, pull.Number)
	if err != nil || tracked.Session != child || tracked.HeadRepo != repo {
		t.Fatalf("recorded owner: %+v, %v", tracked, err)
	}
	if status, err := s.PrStatus(ctx, sessionCaller(child), contract.PrStatusRequest{Repo: repo, Number: pull.Number}); err != nil || status.PR.Repo != repo || status.PR.Session != child {
		t.Fatalf("status: %+v, %v", status.PR, err)
	}
	r.pass(t)
	if got := r.wakes(t, child); len(got) != 1 || len(got[0].Changes) != 1 || got[0].Changes[0].PR.Repo != repo || got[0].Changes[0].PR.Number != pull.Number {
		t.Fatalf("wakes: %+v", got)
	}
}
