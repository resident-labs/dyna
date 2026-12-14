package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/model"
)

func TestWorkflow2PlacementProtectsIdleRunsAndEditorRestarts(t *testing.T) {
	r := newWF2Rig(t)
	r.s.providerGate.legacyFixture = false
	activation := activateTestModel(t, r.s, crewFastModel)
	request := contract.Workflow2RunRequest{Script: wf2Inbox, ClientID: "first"}
	for _, workspace := range []string{"", "legacy"} {
		if workspace != "" {
			r.agentWorkspace(r.child, workspace, contract.HarnessPig)
		}
		if _, p := r.s.Workflow2Run(r.ctx, r.owner, request); p == nil || p.Code != contract.ErrConflict {
			t.Fatalf("started governed work on %q: %v", workspace, p)
		}
	}
	r.agentWorkspace(r.child, "compute", "")
	started, problem := r.s.Workflow2Run(r.ctx, r.owner, request)
	if problem != nil {
		t.Fatal(problem)
	}
	r.drain()
	// The second role isn't used yet, but an idle workflow can receive an
	// item at any time. Neither a continue nor the human editor can add it.
	mixed := strings.Replace(wf2Inbox, "'fast'", "'fast', 'deep'", 1)
	for _, req := range []contract.Workflow2RunRequest{{Script: mixed}, {Script: mixed, Continue: started.Run}} {
		if _, p := r.s.Workflow2Run(r.ctx, r.owner, req); p == nil || !strings.Contains(p.Message, "deep") {
			t.Fatalf("mixed roles: %v", p)
		}
	}
	edit := contract.Workflow2ApplyRequest{Run: started.Run, Script: mixed, Version: 1}
	if _, p := r.s.Workflow2Apply(r.ctx, ownerCaller, edit); p == nil || !strings.Contains(p.Message, "deep") {
		t.Fatalf("editor added a legacy role: %v", p)
	}
	if _, err := r.st.HoldActivation(r.ctx, activation, "fixture", r.now()); err != nil {
		t.Fatal(err)
	}
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: wf2Inbox}); p == nil || p.Code != contract.ErrUnavailable || !strings.Contains(p.Message, "wait") {
		t.Fatalf("held provider: %v", p)
	}
	for _, req := range []contract.Workflow2RunRequest{request, {Script: wf2Inbox, Continue: started.Run}} {
		if got, p := r.s.Workflow2Run(r.ctx, r.owner, req); p != nil || got != started {
			t.Fatalf("retry: %+v %v", got, p)
		}
	}
	if got := r.status(started.Run).Run; got.State != contract.Workflow2Idle || got.Version != 1 || len(r.channel.Agents()) != 0 {
		t.Fatalf("changed or redispatched: %+v", got)
	}
	if ended, err := r.st.EndWorkflow2Run(r.ctx, started.Run, 1, contract.Workflow2Stopped, "", "", r.now()); err != nil || !ended {
		t.Fatalf("end: %v %v", ended, err)
	}
	edit.Script, edit.Restart = wf2Inbox, true
	if _, p := r.s.Workflow2Apply(r.ctx, ownerCaller, edit); p == nil || p.Code != contract.ErrUnavailable {
		t.Fatalf("editor reopened held work: %v", p)
	}
	if got := r.status(started.Run).Run; got.State != contract.Workflow2Stopped || got.Version != 1 || len(r.channel.Agents()) != 0 {
		t.Fatalf("refused edit changed the run: %+v", got)
	}
}

func TestWorkflow2PlacementResolvesTheOwnerBeforeAnyRoleStarts(t *testing.T) {
	r := newWF2Rig(t)
	activateTestModel(t, r.s, crewDeepModel)
	r.agentWorkspace(r.child, "legacy", contract.HarnessPig)
	// Even if the owner and first profile both fit the legacy box, a
	// governed second role cannot safely start there.
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: wf2OneShot}); p == nil || !strings.Contains(p.Message, "deep") {
		t.Fatalf("governed role in legacy box: %v", p)
	}
	r.agentWorkspace(r.child, "compute", "")
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: wf2Inbox}); p == nil || p.Code != contract.ErrConflict {
		t.Fatalf("legacy run in compute-only box: %v", p)
	}
}

func TestWorkflow2PlacementDoesNotLockProfilesDuringCatalogRead(t *testing.T) {
	r := newWF2Rig(t)
	profiles, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	r.s.profiles = profiles
	activateTestModel(t, r.s)
	r.agentWorkspace(r.child, "compute", "")
	read := r.s.providerGate.credentials
	r.s.providerGate.credentials = func(ctx context.Context) ([]model.Credential, error) {
		if !profiles.mu.TryLock() {
			t.Fatal("registry locked during network read")
		}
		profiles.mu.Unlock()
		// The owner observed before warming the catalog is no longer current.
		r.exec("UPDATE sessions SET profile='other' WHERE id=?", r.child)
		return read(ctx)
	}
	script := `export const meta={name:'owner',profiles:['other']}`
	if _, p := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: script}); p == nil || p.Code != contract.ErrConflict || len(r.channel.Agents()) != 0 {
		t.Fatalf("used a stale owner profile: %v", p)
	}
	r.run(script)
}

func TestWorkflow2PlacementOnlyStartsTheWinningContinue(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2Inbox)
	r.drain()
	owner, err := r.st.Session(r.ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	run, err := r.st.Workflow2Run(r.ctx, started.Run)
	if err != nil {
		t.Fatal(err)
	}
	run.Script += "// next"
	meta, p := workflow2Meta(run.Script)
	if p != nil {
		t.Fatal(p)
	}
	// Both requests read v1 before either writer runs. Only one writes v2.
	for range 2 {
		got, p := r.s.saveWorkflow2(r.ctx, owner, run, meta, nil)
		if p != nil || got.Run != started.Run || got.Version != 2 {
			t.Fatalf("continue: %+v %v", got, p)
		}
	}
	if start := r.boxGets().(contract.Workflow2Start); start.Run.Version != 2 || len(r.channel.Agents()) != 0 {
		t.Fatalf("start v%d, %d extra messages", start.Run.Version, len(r.channel.Agents()))
	}
}
