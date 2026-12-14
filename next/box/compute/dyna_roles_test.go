package compute

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/contract"
)

// An agent's own post goes to its parent. Neither role can use a session's
// Dyna tools, even if a harness asks for one it was never offered.
func TestOnlyTheSessionCanCallDynaTools(t *testing.T) {
	s, answers, dir := newServer(t)
	var forwarded []contract.Method
	var uploads []string
	dyna, err := dynamcp.New(func(_ context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		forwarded = append(forwarded, method)
		if method == contract.MethodPost {
			var sent contract.PostRequest
			if err := json.Unmarshal(body, &sent); err != nil || sent.ToolCallID != "script" || len(sent.Attachments) != 1 {
				t.Errorf("nested post: %+v, %v", sent, err)
			}
			return []byte(`{"event":"sent"}`), nil
		}
		return []byte(`{}`), nil
	}, nil, post.Preparer{Dir: dir, Upload: func(_ context.Context, path string) (contract.Attachment, error) {
		uploads = append(uploads, path)
		return contract.Attachment{Name: filepath.Base(path)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.Dyna = dyna.ToolCall
	for _, tc := range []struct {
		name   string
		args   map[string]any
		method contract.Method
	}{
		{"post", map[string]any{"text": "here", "paths": []string{"report.txt"}}, contract.MethodPost},
		{"goal", map[string]any{"action": "list"}, contract.MethodGoalList},
		{"session", map[string]any{"action": "list"}, contract.MethodSessionList},
	} {
		tool := "mcp__dyna__" + tc.name
		for id, granted := range map[string][]string{"reader": contract.AgentReadOnlyTools, "writer": contract.AgentTools} {
			req := computeTool(id+tc.name, id, tc.name, tool, tc.args)
			req.Scope = contract.ToolScope{Worker: true, Agent: contract.AgentID(id), Tools: granted}
			s.Handle(t.Context(), req)
			if answer := answers.wait(t, req.ID); answer.Tool == nil || !strings.HasPrefix(answer.Tool.Error, "Unknown tool") {
				t.Fatalf("%s got %s: %+v", id, tool, answer.Tool)
			}
		}
		if len(forwarded) != 0 || len(uploads) != 0 {
			t.Fatalf("agent reached Dyna: %v, uploads %v", forwarded, uploads)
		}
		// Two nested calls under one script are different invocations. A request
		// redelivered with a new engine ID must reuse its invocation's result.
		for _, call := range []string{tc.name + "-1", tc.name + "-2"} {
			for _, id := range []string{call, call + "-retry"} {
				req := computeTool(id, "main", call, tool, tc.args)
				req.Tool.Root = "script"
				s.Handle(t.Context(), req)
				if answer := answers.wait(t, id); answer.Tool == nil || answer.Tool.Error != "" || answer.Tool.IsError || len(answer.Tool.Structured) == 0 {
					t.Fatalf("%s: %+v", id, answer.Tool)
				}
			}
		}
		if !slices.Equal(forwarded, []contract.Method{tc.method, tc.method}) {
			t.Fatalf("%s forwarded %v", tool, forwarded)
		}
		if tc.method == contract.MethodPost {
			path := filepath.Join(dir, "report.txt")
			if !slices.Equal(uploads, []string{path, path}) {
				t.Fatalf("uploads: %v", uploads)
			}
		}
		forwarded, uploads = nil, nil
	}
}
