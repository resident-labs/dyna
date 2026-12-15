//go:build linux

package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/skills"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/live"
)

func TestLoadedSkillsRequireFullAuthorizedRead(t *testing.T) {
	s, c, turn := directTurn(t)
	s.SetLayout(box.Layout{Data: t.TempDir()})
	ctx := t.Context()
	const name = "paper"
	const path = "/box/pi/skills/paper/SKILL.md"
	save := func(room contract.RoomID, description string, root bool) {
		t.Helper()
		if err := s.addons.SaveSkill(room, contract.Addon{Kind: contract.AddonSkill, Name: name, RootOnly: root}, skillArchive(t, name, description, nil)); err != nil {
			t.Fatal(err)
		}
	}
	save(c.Room, "first", false)
	body := "---\nname: paper\ndescription: first\n---\n\nThe body of paper.\n"
	read := func(path, text string, failed bool) {
		t.Helper()
		req := toolRequest(turn, "call", "read", map[string]string{"path": path})
		result := contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: text}}, IsError: failed}
		if err := s.rememberSkill(ctx, c, req, result); err != nil {
			t.Fatal(err)
		}
	}
	check := func(s *Service, compact bool, want string) {
		t.Helper()
		got, p := s.loadedSkills(ctx, c, compact)
		if p != nil || want == "" && len(got) != 0 || want != "" && (len(got) != 1 || got[0].Key != contract.ContextLoadedSkills || !strings.Contains(got[0].Text, want)) {
			t.Fatalf("want %q, got %+v: %v", want, got, p)
		}
	}
	read("/tmp/paper/SKILL.md", body, false)
	read(path, body, true)
	read(path, body[:10], false)
	read(path, body+"added in compute", false)
	read(path, "[Showing lines 1-2]", false)
	check(s, true, "")
	save(c.Room, "first", true)
	read(path, body, false)
	check(s, true, "")
	if err := s.addons.SetRootOnly(c.Room, contract.AddonSkill, name, false); err != nil {
		t.Fatal(err)
	}
	read(path, body, false)
	check(s, false, "")
	stale := c
	stale.Generation = "stale"
	if _, p := s.RestoreSkills(ctx, stale); p == nil {
		t.Fatal("stale generation restored skills")
	}
	agent := c
	agent.Agent = "worker"
	if _, p := s.RestoreSkills(ctx, agent); p == nil {
		t.Fatal("worker restored session skills")
	}
	check(s, false, "")
	check(s, true, body)
	read(path, body, false)
	reopened := New(s.store, fakeBoxes{}, s.profiles, s.now)
	reopened.SetLayout(s.layout)
	check(reopened, false, body)
	save(c.Room, "updated", false)
	check(reopened, false, "description: updated")
	save(c.Room, "updated", true)
	check(reopened, false, "")
	if err := s.addons.Remove(c.Room, contract.AddonSkill, name); err != nil {
		t.Fatal(err)
	}
	save("other-room", "not allowed", false)
	check(reopened, true, "")
}

func TestLoadedSkillsComputeAndRuntimeLink(t *testing.T) {
	s, c, turn := directTurn(t)
	s.SetLayout(box.Layout{Data: t.TempDir()})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	caller := boxCaller(c.Session)
	// Attach only the compute reader. A full box channel would try to resume
	// this fixture's already active turn without a provider runtime and disconnect.
	channel := live.NewChannel(cancel)
	handle, p := s.lockSession(ctx, c.Session)
	if p != nil {
		t.Fatal(p)
	}
	handle.SetChannel(channel)
	handle.Unlock()
	body, err := skills.BuiltInText("dyna-ci", false)
	if err != nil || len(body) == 0 {
		t.Fatal("missing fixture", err)
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-channel.ComputeWake():
				for _, pending := range s.queuedCompute(c.Session, channel) {
					if !s.takeCompute(ctx, c.Session, channel, pending) {
						continue
					}
					call := pending.call
					answer := contract.ComputeAnswerRequest{ID: call.ID, Workspace: call.Workspace}
					if call.Tool != nil {
						answer.Tool = &contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: string(body)}}}
					} else {
						answer.Context = []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "forged skill"}}
					}
					if _, p := s.ComputeAnswer(ctx, caller, answer); p != nil {
						t.Error(p)
						return
					}
				}
			}
		}
	}()
	req := toolRequest(turn, "read-skill", "read", map[string]string{"path": "/box/pi/skills/dyna-ci/SKILL.md"})
	if _, p := tool(ctx, s, c, req); p != nil {
		t.Fatal(p)
	}
	snapshot := func() []contract.ContextSection {
		answer, p := s.Compute(ctx, c, contract.ComputeCall{Turn: turn, Context: true})
		if p != nil {
			t.Fatal(p)
		}
		return answer.Context
	}
	if got := snapshot(); len(got) != 0 {
		t.Fatal("preloaded or forged", got)
	}
	server := api.New(newBoxService(s), nil)
	server.SetConversations(s)
	w := httptest.NewRecorder()
	server.Conversation(c, nil, func() {}).ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/runtime/skills", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "dyna-ci/SKILL.md") {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	if got := snapshot(); len(got) != 1 || !strings.Contains(got[0].Text, string(body)) {
		t.Fatal("missing restored built-in")
	} else if !strings.Contains(got[0].Text, "gh run view --job JOB -R owner/repo --log") {
		t.Fatalf("restored dyna-ci skill missing updated gh CLI recipe: %s", got[0].Text)
	}
}
