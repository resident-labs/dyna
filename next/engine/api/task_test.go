package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

type taskService struct {
	*fakeService
	start  contract.TaskStartRequest
	list   contract.TaskListRequest
	cancel contract.TaskCancelRequest
	resume contract.TaskResumeRequest
}

func (s *taskService) TaskStart(_ context.Context, p contract.Principal, req contract.TaskStartRequest) (contract.TaskStartResponse, *contract.Error) {
	s.caller, s.start = p, req
	return contract.TaskStartResponse{}, nil
}

func (s *taskService) TaskList(_ context.Context, p contract.Principal, req contract.TaskListRequest) (contract.TaskListResponse, *contract.Error) {
	s.caller, s.list = p, req
	return contract.TaskListResponse{}, nil
}

func (s *taskService) TaskCancel(_ context.Context, p contract.Principal, req contract.TaskCancelRequest) (contract.TaskCancelResponse, *contract.Error) {
	s.caller, s.cancel = p, req
	return contract.TaskCancelResponse{}, nil
}

func (s *taskService) TaskResume(_ context.Context, p contract.Principal, req contract.TaskResumeRequest) (contract.TaskResumeResponse, *contract.Error) {
	s.caller, s.resume = p, req
	next := time.Unix(1000, 0).UTC()
	return contract.TaskResumeResponse{Task: contract.Task{Lead: req.Lead, Cycle: req.Cycle, Ongoing: true, Every: "15m", State: contract.TaskWaiting, Next: &next}}, nil
}

func TestTaskToolStartsOnlyAFreshLeadInItsRoom(t *testing.T) {
	s := &taskService{fakeService: &fakeService{}}
	forward := New(s, nil).sessionForward(toolConversation)
	for _, body := range []string{`{"parent":"other"}`, `{"on":["post.created"]}`, `{"deadline":"2030-01-01T00:00:00Z"}`} {
		if _, err := forward(t.Context(), contract.MethodTaskStart, []byte(body)); err == nil || err.Code != contract.ErrInvalid {
			t.Errorf("%s: want invalid, got %v", body, err)
		}
	}
	for _, m := range []contract.Method{contract.MethodTaskStart, contract.MethodTaskList, contract.MethodTaskCancel, contract.MethodTaskResume} {
		if _, err := forward(t.Context(), m, []byte(`{"room":"other"}`)); err == nil || err.Code != contract.ErrForbidden {
			t.Errorf("%s: want foreign room refused, got %v", m, err)
		}
	}
	body := `{"clientId":"retry","name":"lead","profile":"p","repo":"o/r","goal":"ship","doneWhen":"merged","brief":"details","size":"medium","sameHost":true,"gpu":2,"compose":"ci","duration":"1h"}`
	if _, err := forward(t.Context(), contract.MethodTaskStart, []byte(body)); err != nil {
		t.Fatal(err)
	}
	want := contract.SessionStartRequest{ClientID: "retry", Room: "room-a", Name: "lead", Profile: "p", Repo: "o/r", Goal: "ship", DoneWhen: "merged", Brief: "details", Size: "medium", SameHost: true, GPU: 2, Compose: "ci"}
	if s.caller != boxCaller().Principal || s.start.SessionStart() != want || s.start.Duration != "1h" {
		t.Fatalf("got %+v as %+v", s.start, s.caller)
	}
	if _, err := forward(t.Context(), contract.MethodTaskCancel, []byte(`{"lead":"ses_1"}`)); err != nil || s.cancel != (contract.TaskCancelRequest{Room: "room-a", Lead: "ses_1"}) {
		t.Fatalf("cancel: %+v, %v", s.cancel, err)
	}
}

func TestStandingTaskToolCarriesCadenceAndExactCycle(t *testing.T) {
	s := &taskService{fakeService: &fakeService{}}
	forward := New(s, nil).sessionForward(toolConversation)
	body := `{"clientId":"retry","name":"lead","profile":"p","goal":"check","doneWhen":"reported","ongoing":true,"every":"15m","duration":"2m"}`
	if _, e := forward(t.Context(), contract.MethodTaskStart, []byte(body)); e != nil || !s.start.Ongoing || s.start.Every != "15m" || s.start.Duration != "2m" {
		t.Fatalf("start: %+v, %v", s.start, e)
	}
	data, e := forward(t.Context(), contract.MethodTaskResume, []byte(`{"lead":"ses_1","cycle":42}`))
	want := contract.TaskResumeRequest{Room: "room-a", Lead: "ses_1", Cycle: 42}
	if e != nil || s.caller != boxCaller().Principal || s.resume != want {
		t.Fatalf("resume: %+v as %+v, %v", s.resume, s.caller, e)
	}
	var out contract.TaskResumeResponse
	if err := json.Unmarshal(data, &out); err != nil || out.Task.State != contract.TaskWaiting || out.Task.Next == nil || out.Task.Next.Unix() != 1000 || out.Task.Cycle != want.Cycle {
		t.Fatalf("response: %s, %v", data, err)
	}
}

func TestReadOnlyDeviceCanListButNotChangeTasks(t *testing.T) {
	s := &taskService{fakeService: &fakeService{}}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	h := New(s, nil).handler(Caller{Principal: owner, Web: true, Scopes: []contract.Scope{contract.ScopeRead}})
	if got := request(h, "/v1/task.list", `{"room":"r","all":true}`); got.Code != http.StatusOK || s.caller != owner || s.list != (contract.TaskListRequest{Room: "r", All: true}) {
		t.Fatalf("list: %d, got %+v as %+v", got.Code, s.list, s.caller)
	}
	for _, path := range []string{"/v1/task.start", "/v1/task.cancel", "/v1/task.resume"} {
		if got := request(h, path, `{}`); got.Code != http.StatusForbidden {
			t.Errorf("%s: got %d", path, got.Code)
		}
	}
}

func TestEndedTaskBoxCannotStartAnotherTool(t *testing.T) {
	s := &taskService{fakeService: &fakeService{}}
	a := New(s, nil)
	a.SetConversations(&conversationEngine{endedTask: true})
	a.SetGitRoute(func(Caller) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	})
	h := a.handler(boxCaller())
	if got := request(h, "/git/org/repo.git/git-receive-pack", ""); got.Code != http.StatusConflict {
		t.Fatalf("late push: %d", got.Code)
	}
	if got := request(h, "/git/org/repo.git/git-upload-pack", ""); got.Code != http.StatusNoContent {
		t.Fatalf("history: %d", got.Code)
	}
	if got := request(h, "/v1/task.start", `{"name":"new"}`); got.Code != http.StatusConflict || s.start.Name != "" {
		t.Fatalf("admitted new work after task end: %d %+v", got.Code, s.start)
	}
	if got := request(h, "/v1/task.list", `{}`); got.Code != http.StatusOK {
		t.Fatalf("refused history: %d", got.Code)
	}
}
