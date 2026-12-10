package api

import (
	"net/http"
	"testing"
)

// Workflows v1's methods, by their old names or their workflow1.* ones, and subscription fire, update and state reach nothing.
func TestWorkflowsV1MethodsAreNotServed(t *testing.T) {
	h := New(&fakeService{}, nil).handler(boxCaller())
	for _, path := range []string{"/v1/workflow1.pause", "/v1/workflow.pause", "/v1/workflow1.settings", "/v1/workflow1.step_end", "/v1/subscription.fire", "/v1/subscription.update", "/v1/subscription.state"} {
		if w := request(h, path, `{}`); w.Code != http.StatusNotFound {
			t.Fatalf("%s: status %d, want 404", path, w.Code)
		}
	}
}
