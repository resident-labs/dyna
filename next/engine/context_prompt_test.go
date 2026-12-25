package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/contract"
)

func TestContextPromptRecoversOnlyTheCallingSession(t *testing.T) {
	for _, role := range []string{"root", "worker"} {
		t.Run(role, func(t *testing.T) {
			setupSession := setup
			if role == "root" {
				setupSession = setupRoot
			}
			s, room, id, ctx := setupSession(t)
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			caller := boxCaller(id)
			readySession(t, s, id)
			hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{Workspace: role})
			if p != nil {
				t.Fatal(p)
			}
			wakeSession(t, s, ctx, room, id)
			messages, p := testChannel(t, s, ctx, caller)
			if p != nil {
				t.Fatal(p)
			}
			var start contract.TurnStart
			for m := range messages {
				if turn, ok := m.Body.(contract.TurnStart); ok {
					start = turn
					break
				}
			}
			if start.Turn == "" {
				t.Fatal("no turn started")
			}
			box := newComputeBox(t, s, id, role)
			box.server.AgentDir = t.TempDir()
			if err := skills.Install(filepath.Join(box.server.AgentDir, "skills"), hello.Root); err != nil {
				t.Fatal(err)
			}
			box.serve(ctx, messages)
			before, p := s.ContextSnapshot(ctx, caller, contract.ContextSnapshotRequest{})
			if p != nil {
				t.Fatal(p)
			}
			show := func(key contract.ContextSectionKey) string {
				t.Helper()
				res, p := s.ContextPrompt(ctx, caller, contract.ContextPromptRequest{Section: key, Turn: start.Turn, Workspace: role})
				if p != nil || len(res.Sections) != 1 || res.Sections[0].Key != key {
					t.Fatalf("%s: %+v %v", key, res, p)
				}
				return res.Sections[0].Text
			}
			if got := show(contract.ContextPreamble); got != start.Instructions || strings.Contains(got, "# Your role: "+role) != (role != "root") {
				t.Fatalf("preamble differs from %s turn start", role)
			}
			if got := show(contract.ContextSkills); !strings.Contains(got, "dyna-ci/SKILL.md") || strings.Contains(got, "dyna-rules/SKILL.md") != (role == "root") {
				t.Fatalf("wrong %s skills: %s", role, got)
			}
			// A workspace-only skill added since turn start is not in the engine's add-on list.
			path := filepath.Join(box.server.AgentDir, "skills", "local", "SKILL.md")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("---\nname: local\ndescription: local & new\n---\nlocal body"), 0600); err != nil {
				t.Fatal(err)
			}
			if got := show(contract.ContextSkills); !strings.Contains(got, path) || !strings.Contains(got, "local &amp; new") || strings.Contains(got, "local body") {
				t.Fatalf("did not recover the current workspace index: %s", got)
			}
			after, p := s.ContextSnapshot(ctx, caller, contract.ContextSnapshotRequest{})
			if p != nil || !slices.Equal(before.Sections, after.Sections) {
				t.Fatalf("recovery changed the live snapshot: %v", p)
			}
			for _, key := range []contract.ContextSectionKey{contract.ContextPreamble, contract.ContextSkills} {
				if _, p := s.ContextSnapshot(ctx, caller, contract.ContextSnapshotRequest{Section: key}); p == nil {
					t.Fatalf("the shared read route exposed %s", key)
				}
				for _, req := range []contract.ContextPromptRequest{{Section: key, Turn: "old", Workspace: role}, {Section: key, Turn: start.Turn, Workspace: "old"}} {
					if _, p := s.ContextPrompt(ctx, caller, req); p == nil || p.Code != contract.ErrStale {
						t.Fatalf("stale request %+v: %v", req, p)
					}
				}
			}
		})
	}
}
