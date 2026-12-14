package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/store"
)

// directTurn has already taken the prompt but has not tried to launch a worker.
func taskRuntimeTurn(t *testing.T) (*Service, private.Conversation, contract.TurnID) {
	t.Helper()
	s, c, turn := directTurn(t)
	sqlExec(t, s.store, `INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) VALUES(?,42,?,'work','done','active',1,1)`, c.Room, c.Session)
	sqlExec(t, s.store, `INSERT INTO task_cycles(lead,room,goal,client_id,started_at,deadline,state) VALUES(?,?,42,'test',1,?,'running')`, c.Session, c.Room, time.Now().Add(time.Hour).UnixMilli())
	sqlExec(t, s.store, `INSERT INTO task_sessions(session,lead) VALUES(?,?)`, c.Session, c.Session)
	return s, c, turn
}

func TestTaskDeadlineWhileWaitingForCapacity(t *testing.T) {
	s, c, turn := taskRuntimeTurn(t)
	ctx := t.Context()
	claim, err := s.store.ClaimWorker(ctx, c, turn)
	if err != nil || !claim.Fresh || claim.Pending != turn {
		t.Fatalf("initial claim: %+v %v", claim, err)
	}
	if err := s.store.RefuseWorker(ctx, c, claim); err != nil {
		t.Fatal(err)
	}
	// The timer has not marked a stop or ended the task yet.
	sqlExec(t, s.store, `UPDATE task_cycles SET deadline=2 WHERE lead=?`, c.Session)
	if _, err := s.store.ClaimWorker(ctx, c, turn); !errors.Is(err, store.ErrAdmissionStopped) {
		t.Fatalf("retry: %v", err)
	}
	if _, err := s.store.ClaimRuntimeTool(ctx, c, turn, "late"); !errors.Is(err, store.ErrTaskEnded) {
		t.Fatalf("direct tool: %v", err)
	}
	for _, bound := range []*private.Activation{nil, &c.Activation} {
		_, refusal := s.providerGate.ModelPolicy(c.Session, c.Room, bound)(ctx, c.Model.ID)
		refused(t, refusal, "task_ended")
	}
	if rows(t, s.store, `SELECT count(*) FROM runtime_admissions WHERE turn=?`, turn) != 1 {
		t.Fatal("lost proof that the prompt never started")
	}
}

func TestTaskRuntimeReconnectOnlyStopsAndSettles(t *testing.T) {
	s, c, turn := taskRuntimeTurn(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := s.store.ClaimWorker(ctx, c, turn); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, s.store, `UPDATE task_cycles SET state='cancelled',ended_at=2 WHERE lead=?`, c.Session)
	sqlExec(t, s.store, `UPDATE turns SET stop_requested_at=2 WHERE id=?`, turn)
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage)}
	s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	messages, problem := testChannel(t, s, ctx, boxCaller(c.Session))
	if problem != nil {
		t.Fatal(problem)
	}
	box := newComputeBox(t, s, c.Session, c.Workspace)
	box.serve(ctx, messages)
	select {
	case message := <-host.messages:
		if stop, ok := message.Body.(contract.TurnStop); !ok || stop.Turn != turn || host.resume.Load() != 1 {
			t.Fatalf("expected strict resume and a named stop, got %+v", message)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, p := s.RuntimeTurnOutput(ctx, c, contract.TurnOutputRequest{Turn: turn, Model: c.Model.ID, Outcome: contract.TurnCompleted, Final: "real result"}); p != nil {
		t.Fatal(p)
	}
	if rows(t, s.store, `SELECT count(*) FROM turns WHERE id=? AND outcome='completed' AND ended_at IS NOT NULL`, turn) != 1 {
		t.Fatal("late result did not settle")
	}
}

func TestTaskComputeRejectsQueuedWorkButAcceptsOutstandingAnswer(t *testing.T) {
	s, c, turn := taskRuntimeTurn(t)
	ctx := t.Context()
	first, next := live.NewChannel(func() {}), live.NewChannel(func() {})
	pending := func(id string) *computePending {
		return &computePending{call: contract.ComputeCall{Turn: turn, ID: id, Tool: &contract.ToolRequest{Call: id}}, answer: make(chan contract.ComputeAnswerRequest, 1)}
	}
	out, queued := pending("out"), pending("queued")
	s.computeCalls.mu.Lock()
	q := s.computeCalls.queue(c.Session)
	q.add(out)
	q.add(queued)
	s.computeCalls.mu.Unlock()
	if !s.takeCompute(ctx, c.Session, first, out) {
		t.Fatal("refused a live call")
	}
	sqlExec(t, s.store, `UPDATE task_cycles SET deadline=2 WHERE lead=?`, c.Session)
	for _, p := range s.queuedCompute(c.Session, next) {
		if s.takeCompute(ctx, c.Session, next, p) {
			t.Fatalf("sent %s after deadline", p.call.ID)
		}
	}
	if _, problem := s.ComputeAnswer(ctx, boxCaller(c.Session), contract.ComputeAnswerRequest{ID: "out", Workspace: c.Workspace}); problem != nil {
		t.Fatal(problem)
	}
	if len(queued.answer) != 1 || (<-queued.answer).Error == nil || len(out.answer) != 1 || (<-out.answer).Error != nil {
		t.Fatal("lost the original answer or accepted a queued effect")
	}
}

func TestTaskGoalDoneThroughRuntime(t *testing.T) {
	s, c, turn := taskRuntimeTurn(t)
	ctx := t.Context()
	server := api.New(newBoxService(s), nil)
	server.SetConversations(s)
	h := server.Conversation(c, nil, func() {})
	data, err := json.Marshal(contract.ToolRequest{Turn: turn, Tool: "mcp__dyna__goal", Call: "complete", Args: json.RawMessage(`{"action":"done","summary":"73"}`)})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/tool.call", bytes.NewReader(data))
	r.Header.Set(contract.TurnHeader, string(turn))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out contract.ToolResult
	var got contract.GoalDoneResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.IsError || json.Unmarshal(out.Structured, &got) != nil || got.CompletedTurn != turn {
		t.Fatalf("%d: %s", w.Code, w.Body)
	}
	if stopped, err := s.store.StopRequested(ctx, c.Session); err != nil || stopped != turn {
		t.Fatalf("missing named stop: %q %v", stopped, err)
	}
	_, refusal := s.providerGate.ModelPolicy(c.Session, c.Room, &c.Activation)(ctx, c.Model.ID)
	refused(t, refusal, "task_ended")
}

func TestOnlySelfCompletionEndsATaskTurn(t *testing.T) {
	for _, mode := range []string{"ordinary", "ancestor", "stopping", "expired"} {
		t.Run(mode, func(t *testing.T) {
			s, c, turn := taskRuntimeTurn(t)
			ctx := t.Context()
			caller := boxCaller(c.Session)
			switch mode {
			case "ordinary":
				sqlExec(t, s.store, `DELETE FROM task_cycles WHERE lead=?`, c.Session)
			case "ancestor":
				tree, err := s.store.RoomTree(ctx, c.Room)
				if err != nil {
					t.Fatal(err)
				}
				caller = boxCaller(tree.Root())
			case "stopping":
				if _, _, err := s.store.RequestTurnStop(ctx, c.Session, time.Now()); err != nil {
					t.Fatal(err)
				}
			case "expired":
				sqlExec(t, s.store, `UPDATE task_cycles SET deadline=2 WHERE lead=?`, c.Session)
			}
			got, problem := s.GoalDone(ctx, caller, contract.GoalDoneRequest{Goal: "g42", Summary: "verified"})
			if got.CompletedTurn != "" || (problem != nil) != (mode == "expired") {
				t.Fatalf("completion: %+v %v", got, problem)
			}
			if _, p := s.TurnOutput(ctx, boxCaller(c.Session), contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnStopped}); p != nil {
				t.Fatal(p)
			}
			if rows(t, s.store, "SELECT count(*) FROM turns WHERE id=? AND outcome='stopped'", turn) != 1 {
				t.Fatal("unrelated stop counted as success")
			}
		})
	}
}

func TestTaskLegacyCompletionRequiresExactReceiptAndRefusal(t *testing.T) {
	const refusal = `OpenAI API error (409): {"code":"task_ended","message":"the task ended; no new work can start in this session"}`
	for _, tc := range []struct {
		name     string
		message  string
		cause    contract.FailureCause
		complete bool
		want     contract.TurnOutcome
	}{
		{"pinned worker", refusal, contract.CauseModelFailed, true, contract.TurnCompleted},
		{"no receipt", refusal, contract.CauseModelFailed, false, contract.TurnFailed},
		{"another error", refusal + " (upstream)", contract.CauseModelFailed, true, contract.TurnFailed},
		{"same code", `OpenAI API error (409): {"code":"task_ended","message":"model stopped"}`, contract.CauseModelFailed, true, contract.TurnFailed},
		{"wrong cause", refusal, contract.CauseHarnessFailed, true, contract.TurnFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, turn := taskRuntimeTurn(t)
			ctx, caller := t.Context(), boxCaller(c.Session)
			if tc.complete {
				if _, p := s.GoalDone(ctx, caller, contract.GoalDoneRequest{Summary: "73"}); p != nil {
					t.Fatal(p)
				}
			}
			out := contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnFailed, Cause: tc.cause, Error: tc.message}
			for range 2 {
				if _, p := s.TurnOutput(ctx, caller, out); p != nil {
					t.Fatal(p)
				}
			}
			cause, message := tc.cause, tc.message
			if tc.want == contract.TurnCompleted {
				cause, message = "", ""
			}
			if rows(t, s.store, `SELECT count(*) FROM turns WHERE id=? AND outcome=?`, turn, tc.want) != 1 ||
				rows(t, s.store, `SELECT count(*) FROM events WHERE type='turn.ended' AND json_extract(body,'$.turn')=? AND json_extract(body,'$.outcome')=?
 AND coalesce(json_extract(body,'$.cause'),'')=? AND coalesce(json_extract(body,'$.error'),'')=?`, turn, tc.want, cause, message) != 1 {
				t.Fatalf("expected %s %s %q", tc.want, cause, message)
			}
		})
	}
}
