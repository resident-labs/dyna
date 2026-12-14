package engine

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

var lintPackage = contract.Addon{Kind: contract.AddonPackage, Name: "lint", Source: "npm:lint@1.0.0"}

// A PiG session whose box has Pi packages is held from a governed provider, since no provider's conversation runs their
// extensions: a package that is disabled, or root-only for a session that is not root, does not hold it. A model no
// governed provider serves keeps its box whatever packages it has.
func TestPiPackagesHoldAPiGSessionFromAGovernedProvider(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	sqlExec(t, r.st, `INSERT INTO sessions(id,room,name,profile,state,goal,created_at,parent) VALUES('s5','r','five','opus','open','',5,'s1')`)
	sqlExec(t, r.st, `INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at,harness) VALUES('b5','s5','','agent','ready','','',0,0,'pig')`)
	child, err := r.st.Session(r.ctx, "s5")
	if err != nil {
		t.Fatal(err)
	}
	r.sessions["s5"] = child
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	files := r.actions.service.addons
	if err := files.Put("r", lintPackage); err != nil {
		t.Fatal(err)
	}
	for _, id := range []contract.SessionID{"s1", "s5"} {
		if a := r.admit(id); a.Hold != contract.ProviderHoldPiPackages || a.Activation.Account != "" {
			t.Fatalf("%s with a room package: %+v", id, a)
		}
	}
	if a := r.admit("s2"); a.Hold != "" || a.Activation.Account != "a" {
		t.Fatalf("a session in a room without packages: %+v", a)
	}
	if a := r.admit("s3"); a.Hold != contract.ProviderHoldInactive || a.Activation.Account != "" {
		t.Fatalf("a legacy model: %+v", a)
	}
	if err := files.SetRootOnly("r", contract.AddonPackage, "lint", true); err != nil {
		t.Fatal(err)
	}
	if a := r.admit("s5"); a.Hold != "" || a.Activation.Account != "a" {
		t.Fatalf("a child with a root-only package: %+v", a)
	}
	if a := r.admit("s1"); a.Hold != contract.ProviderHoldPiPackages {
		t.Fatalf("root with a root-only package: %+v", a)
	}
	if err := files.SetEnabled("r", contract.AddonPackage, "lint", false); err != nil {
		t.Fatal(err)
	}
	if a := r.admit("s1"); a.Hold != "" || a.Activation.Account != "a" {
		t.Fatalf("root with a disabled package: %+v", a)
	}
}

// A provider's first activation is refused before anything is held while a PiG session it would serve has Pi packages, and
// the preview names the session. Once the provider is governed, a switch of its account goes on: admission holds the
// session instead.
func TestFirstActivationIsRefusedWhileAPiGSessionHasPiPackages(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	files := r.actions.service.addons
	if err := files.Put("r", lintPackage); err != nil {
		t.Fatal(err)
	}
	preview, problem := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: "a"})
	if problem != nil {
		t.Fatal(problem)
	}
	holds := map[contract.SessionID]contract.ProviderHold{}
	for _, s := range preview.Sessions {
		holds[s.Session] = s.Hold
	}
	if holds["s1"] != contract.ProviderHoldPiPackages || holds["s2"] != "" {
		t.Fatalf("preview: %+v", preview.Sessions)
	}
	// Only a root session's box gets a root-only package; s1 and s2 are roots.
	if err := files.Put("other", contract.Addon{Kind: contract.AddonPackage, Name: "root-tools", Source: "npm:root-tools@1.0.0", RootOnly: true}); err != nil {
		t.Fatal(err)
	}
	preview, problem = r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: "a"})
	if problem != nil || !slices.ContainsFunc(preview.Sessions, func(s contract.ActivationSession) bool {
		return s.Session == "s2" && s.Hold == contract.ProviderHoldPiPackages
	}) {
		t.Fatalf("a root session with a root-only package: %+v %v", preview.Sessions, problem)
	}
	if err := files.Remove("other", contract.AddonPackage, "root-tools"); err != nil {
		t.Fatal(err)
	}
	_, problem = r.activate("a")
	if problem == nil || problem.Code != contract.ErrConflict || !strings.Contains(problem.Message, "one in r") || !strings.Contains(problem.Message, "nothing was changed") {
		t.Fatalf("first activation: %v", problem)
	}
	snapshot, err := r.st.ProviderActivations(r.ctx)
	if err != nil || len(snapshot.Providers) != 0 || len(r.runtimes.calls) != 0 {
		t.Fatalf("the refusal changed something: %+v %v, runtimes %v", snapshot, err, r.runtimes.calls)
	}
	if err := files.Remove("r", contract.AddonPackage, "lint"); err != nil {
		t.Fatal(err)
	}
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	if err := files.Put("r", lintPackage); err != nil {
		t.Fatal(err)
	}
	if _, problem := r.activate("b"); problem != nil {
		t.Fatal(problem)
	}
	if !slices.Equal(r.runtimes.calls, []string{"start a", "stop a", "start b"}) {
		t.Fatalf("runtime order: %v", r.runtimes.calls)
	}
}

// A change to the add-ons wakes the sessions with work waiting, so one held for its packages starts once they are gone, and
// the sessions list says what holds it meanwhile.
func TestAddOnChangesWakeSessionsHeldForPiPackages(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	if err := r.actions.service.addons.Put("r", lintPackage); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, r.st, `UPDATE sessions SET model_retry_at=1 WHERE id='s1'`)
	r.admit("s1") // warms the catalog
	sessions := []contract.SessionSummary{{ID: "s1", Profile: "opus", BoxState: contract.BoxReady}}
	if err := r.actions.service.providerWaits(r.ctx, "r", sessions); err != nil || sessions[0].Waiting == nil || sessions[0].Waiting.Name != "Pi packages" {
		t.Fatalf("waiting: %+v %v", sessions[0].Waiting, err)
	}
	var mu sync.Mutex
	var woken []contract.SessionID
	r.st.SetWake(func(ids []contract.SessionID, _ []contract.Event) {
		mu.Lock()
		defer mu.Unlock()
		woken = append(woken, ids...)
	})
	if _, problem := r.actions.service.AddonSetEnabled(r.ctx, owner, contract.AddonSetEnabledRequest{Room: "r", Kind: contract.AddonPackage, Name: "lint"}); problem != nil {
		t.Fatal(problem)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(woken, "s1") {
		t.Fatalf("woken: %v", woken)
	}
	if a := r.admit("s1"); a.Hold != "" || a.Activation.Account != "a" {
		t.Fatalf("after the package is off: %+v", a)
	}
}

// agy loads no Pi packages, so they neither refuse nor hold an Antigravity activation's sessions.
func TestPiPackagesDoNotHoldAgy(t *testing.T) {
	r, id, _ := newAgyGateRig(t)
	if err := r.actions.service.addons.Put("r", lintPackage); err != nil {
		t.Fatal(err)
	}
	preview, problem := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: id})
	if problem != nil || !slices.ContainsFunc(preview.Sessions, func(s contract.ActivationSession) bool { return s.Session == "s4" && s.Hold == "" }) {
		t.Fatalf("preview: %+v %v", preview.Sessions, problem)
	}
	if _, problem := r.activate(id); problem == nil || strings.Contains(problem.Message, "Pi packages") {
		t.Fatalf("the agy activation was refused for packages: %v", problem)
	}
}

// A PiG session needs the room's extensions; a PiG workflow agent never does, even for an agy owner.
func TestPiPackagesHoldOnlyTheSessionNotItsWorkflowAgents(t *testing.T) {
	r := newWF2Rig(t)
	profiles, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	r.s.profiles = profiles
	activation := activateTestModel(t, r.s)
	if err := r.st.AddAgyAccount(r.ctx, "fixture", "fixture", r.now()); err != nil {
		t.Fatal(err)
	}
	storetest.EngineObserver(t, r.st, "host")
	storetest.Activate(t, r.st, contract.ProviderAgy, "fixture")
	if err := r.s.addons.Put(r.room, lintPackage); err != nil {
		t.Fatal(err)
	}
	r.agentWorkspace(r.child, "ws", "")
	sqlExec(t, r.st, `UPDATE sessions SET profile='gem' WHERE id=?`, r.child)
	session, err := r.st.Session(r.ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	run := r.run(`export const meta={name:'isolate',profiles:['other']}
return await agent('read')`).Run
	preview, problem := r.s.providerGate.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: activation.Account})
	if problem != nil {
		t.Fatal(problem)
	}
	if !slices.ContainsFunc(preview.Sessions, func(s contract.ActivationSession) bool {
		return s.Session == r.child && s.Hold == "" && slices.Contains(s.Workflows, "other")
	}) || !slices.ContainsFunc(preview.Sessions, func(s contract.ActivationSession) bool {
		return s.Session == r.lead && s.Hold == contract.ProviderHoldPiPackages
	}) {
		t.Fatalf("preview: %+v", preview.Sessions)
	}
	node := r.nodeStart(run, "test", contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
		req.Profile = "other"
		req.Name = "agent"
		req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/tree", ReadOnly: true}
	})
	turn := contract.AgentTurn{ID: node.Agent, Run: run, Node: "test", Profile: contract.WorkflowProfile{Name: "other"}, Post: true, Name: "agent", Persist: true, Tools: contract.AgentReadOnlyTools, Dir: "/tmp/tree"}
	bound, problem := r.s.admitAgent(r.ctx, session, contract.AgentDispatchRequest{Workspace: "ws", Turn: turn}, "gen")
	if problem != nil || bound.Activation != activation || bound.Harness != contract.HarnessPig {
		t.Fatalf("PiG workflow agent: %+v %v", bound, problem)
	}
}

func TestRootOnlyPiPackagesBlockProfileEditsAndReplacements(t *testing.T) {
	r := newGateRig(t, strings.Replace(gateProfiles, `"glm": {`, `"glm": {"accountProvider":"zai",`, 1))
	s := r.actions.service
	for _, account := range []contract.AccountID{"a", "z"} {
		if _, p := r.activate(account); p != nil {
			t.Fatal(p)
		}
	}
	// s3 is a root on glm. Changing the model or replacing glm must enforce the same hold as assigning opus directly.
	pkg := lintPackage
	pkg.RootOnly = true
	if err := s.addons.Put("r", pkg); err != nil {
		t.Fatal(err)
	}
	check := func(action string, p *contract.Error) {
		t.Helper()
		if p == nil || p.Code != contract.ErrConflict || !strings.Contains(p.Message, string(contract.ProviderHoldPiPackages)) {
			t.Errorf("%s: expected a Pi package hold, got %v", action, p)
		}
	}
	_, p := s.SessionSetProfile(r.ctx, owner, contract.SessionSetProfileRequest{Session: "s3", Profile: "opus"})
	check("assign", p)
	edit := contract.Profile{Name: "glm", Model: "claude-opus", Provider: contract.ModelProviderAnthropic, AllowedModels: []string{"claude-opus"}, Thinking: contract.ThinkingHigh}
	_, p = s.ProfileSet(r.ctx, owner, contract.ProfileSetRequest{Profile: edit})
	check("edit", p)
	_, p = s.ProfileRemove(r.ctx, owner, contract.ProfileRemoveRequest{Name: "glm", Replacement: "opus"})
	check("replace", p)
}
