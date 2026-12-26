package agent

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
)

func TestTodoSendsTheListAndShowsARefusal(t *testing.T) {
	var got contract.TodoSetRequest
	var refusal error
	server := sandboxmcp.New([]compute.Tool{todoTool(func(_ context.Context, req contract.TodoSetRequest) (contract.TodoSetResponse, error) {
		got = req
		return contract.TodoSetResponse{}, refusal
	})}, func() contract.TurnID { return "turn_1" })
	call := func(args string) (string, bool) {
		t.Helper()
		answer := httptest.NewRecorder()
		server.ServeHTTP(answer, httptest.NewRequest("POST", "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"todo","arguments":`+args+`}}`)))
		var reply struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(answer.Body.Bytes(), &reply); err != nil || len(reply.Result.Content) != 1 {
			t.Fatalf("%v: %s", err, answer.Body)
		}
		return reply.Result.Content[0].Text, reply.Result.IsError
	}
	// Antigravity adds toolSummary to a call's arguments.
	if text, failed := call(`{"steps":[{"text":"Run all tests","state":"waiting","for":"the CI runner"},{"text":"Open the PR","state":"open"}],"toolSummary":"s"}`); failed || text != "Saved your list." {
		t.Fatalf("%q, %v", text, failed)
	}
	want := []contract.TodoStep{{Text: "Run all tests", State: contract.TodoWaiting, For: "the CI runner"}, {Text: "Open the PR", State: contract.TodoOpen}}
	if !reflect.DeepEqual(got.Steps, want) {
		t.Fatalf("got %+v", got.Steps)
	}
	if _, failed := call(`{"steps":[]}`); failed || len(got.Steps) != 0 {
		t.Fatalf("clearing: %+v", got.Steps)
	}
	refusal = apiError{status: "todo.set: 400", message: "step 1 has no text"}
	if text, failed := call(`{"steps":[{"text":"","state":"open"}]}`); !failed || text != "step 1 has no text" {
		t.Fatalf("%q, %v", text, failed)
	}
	if text, failed := call(`{"steps":[{"text":"a","state":"finished"}]}`); !failed || !strings.Contains(text, "steps.0.state") {
		t.Fatalf("%q, %v", text, failed)
	}
}
