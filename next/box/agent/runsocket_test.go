package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
)

// The run's socket sends a post to the run's owner, passes reads to the engine, and refuses everything else.
func TestARunsSocketAllowsOnlyPostAndReads(t *testing.T) {
	var read, change contract.Method
	for _, row := range tools.Methods() {
		switch {
		case row.Access == tools.UserAccess && row.Scope == contract.ScopeRead && read == "":
			read = row.Method
		case row.Access == tools.UserAccess && row.Scope != contract.ScopeRead && row.Method != contract.MethodPost && change == "":
			change = row.Method
		}
	}
	var forwarded []contract.Method
	var posts []contract.Workflow2PostRequest
	handler := runSocketHandler("wf_1", func(_ context.Context, method contract.Method, _ []byte) ([]byte, *contract.Error) {
		forwarded = append(forwarded, method)
		return []byte(`{}`), nil
	}, nil, func(_ context.Context, req contract.Workflow2PostRequest) error {
		posts = append(posts, req)
		return nil
	})
	send := func(method contract.Method, body string) int {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/"+string(method), strings.NewReader(body)))
		return w.Code
	}
	if code := send(contract.MethodPost, `{"text":"done with the first half"}`); code != http.StatusOK || len(posts) != 1 || posts[0].Run != "wf_1" || posts[0].Text != "done with the first half" {
		t.Fatalf("post: %d %+v", code, posts)
	}
	if code := send(contract.MethodPost, `{"text":"hi","mentions":["root"]}`); code != http.StatusForbidden || len(posts) != 1 {
		t.Fatalf("a post with a mention: %d", code)
	}
	if code := send(read, `{}`); code != http.StatusOK || len(forwarded) != 1 {
		t.Fatalf("read %s: %d", read, code)
	}
	if code := send(change, `{}`); code != http.StatusForbidden || len(forwarded) != 1 {
		t.Fatalf("change %s: %d", change, code)
	}
}
