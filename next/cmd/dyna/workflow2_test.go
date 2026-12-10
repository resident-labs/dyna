package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
)

// status shows each node's key short enough that a box's masking, which hides a long value named key, leaves it readable.
func TestWorkflow2StatusShowsKeysAnAgentCanRead(t *testing.T) {
	key := strings.Repeat("0123456789abcdef", 4)
	c := &socketClient{http: &http.Client{Transport: guidanceTransport(func(*http.Request) (*http.Response, error) {
		body, _ := json.Marshal(contract.Workflow2StatusResponse{Nodes: []contract.Workflow2Node{{Key: key, Label: "review"}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}}
	cmd := workflow2Command(func() *socketClient { return c })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status", "wf_a"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if shown := harness.Mask(out.String()); !strings.Contains(shown, `"key":"0123456789"`) {
		t.Fatalf("an agent reads %s", shown)
	}
	// The full key is what the mask hides.
	if full, _ := json.Marshal(contract.Workflow2Node{Key: key}); !strings.Contains(harness.Mask(string(full)), "[masked]") {
		t.Fatal("a full key is no longer masked, so status need not shorten it")
	}
}
