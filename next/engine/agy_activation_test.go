package engine

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/store"
)

const agyGateProfiles = `{
  "opus": {"provider": "anthropic", "model": "claude-opus", "allowedModels": ["claude-opus"], "thinking": "high"},
  "glm": {"provider": "openai", "model": "glm-5.3", "allowedModels": ["glm-5.3"], "thinking": "high"},
  "gem": {"provider": "google", "model": "gemini-3.8-flash", "allowedModels": ["gemini-3.8-flash"], "thinking": "low", "harness": "agy"}
}`

// fakeAgyVerifier answers each inspection with every open registration of the snapshot verified, but for the hosts it is
// told are not; it inspects nothing. during runs inside each inspection, with the cutover it names.
type fakeAgyVerifier struct {
	unverified map[contract.HostName]string
	retained   map[contract.HostName][]box.RetainedNamespace
	cutovers   []string
	during     func(cutover string)
}

func (f *fakeAgyVerifier) Verify(_ context.Context, cutover string, snapshot store.HostRegistrationSnapshot, hostLimit time.Duration) ([]store.AgyHostEvidence, error) {
	f.cutovers = append(f.cutovers, cutover)
	if f.during != nil {
		f.during(cutover)
	}
	var out []store.AgyHostEvidence
	for _, r := range snapshot.Open() {
		detail, unverified := f.unverified[r.Host]
		e := store.AgyHostEvidence{Registration: r.ID, Host: r.Host, Verified: !unverified && !r.ExecOnly, Detail: detail, Retained: f.retained[r.Host]}
		if r.ExecOnly && !unverified {
			e.BindExecOnly(strings.Repeat("f", 32))
		}
		out = append(out, e)
	}
	return out, nil
}

// newAgyGateRig is the gate rig with an agy session s4 in room r, its legacy box b4 still running, one added Antigravity
// account with a stored sign-in, and a registered host "node".
func newAgyGateRig(t *testing.T) (*gateRig, contract.AccountID, *fakeAgyVerifier) {
	t.Helper()
	r := newGateRig(t, agyGateProfiles)
	dir := t.TempDir()
	layout := box.Layout{Data: dir, HostData: filepath.Join(dir, "host")}
	r.actions.service.SetLayout(layout)
	id, err := store.NewAgyAccountID()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.AddAgyAccount(r.ctx, id, "Gem", time.Now()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, layout.HostAgyToken(string(id)), "TOKEN-AGY-SENTINEL")
	if err := r.st.AddHost(r.ctx, box.Host{Name: "node", SSH: "user@node", State: box.HostReady, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, r.st, `INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s4','r','four','gem','open','',4)`)
	sqlExec(t, r.st, `INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at,harness) VALUES('b4','s4','','agent','ready','','',0,0,'agy')`)
	session, err := r.st.Session(r.ctx, "s4")
	if err != nil {
		t.Fatal(err)
	}
	r.sessions["s4"] = session
	r.actions.agyTurnWait, r.actions.agyTurnPoll = 50*time.Millisecond, 10*time.Millisecond
	verifier := &fakeAgyVerifier{}
	r.actions.SetAgyVerifier(verifier)
	r.actions.SetProviderRuntimes(r.runtimes, contract.HarnessPig, contract.HarnessAgy)
	return r, id, verifier
}

// Activating an Antigravity account first carries the cutover to its verified end. Nothing begins while a legacy agy box
// runs or an inspection of the hosts finds a legacy agy program with access to a sign-in; once it begins it holds agy work
// and every new agy exit at once, and the activation switches only after a verification on the hosts as they are then.
func TestAgyActivationBehindTheCutover(t *testing.T) {
	r, id, verifier := newAgyGateRig(t)
	preview, problem := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: id})
	if problem != nil {
		t.Fatal(problem)
	}
	if !slices.ContainsFunc(preview.Sessions, func(s contract.ActivationSession) bool { return s.Session == "s4" && s.LegacyBox }) {
		t.Fatalf("the preview does not name the agy session's legacy box: %+v", preview.Sessions)
	}
	notBegun := func(when string) {
		t.Helper()
		if _, begun, err := r.st.AgyCutover(r.ctx); err != nil || begun {
			t.Fatalf("%s: the cutover began: %v", when, err)
		}
		if hold := r.admit("s4").Hold; hold != "" {
			t.Fatalf("%s: agy work held: %q", when, hold)
		}
		if begun, err := r.actions.service.AgyCutoverBegun(r.ctx); err != nil || begun {
			t.Fatalf("%s: legacy boxes lost their agy exit: %v", when, err)
		}
	}
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "legacy agy boxes still run; stop them first; nothing was changed") {
		t.Fatalf("activated with a legacy agy box running: %v", problem)
	}
	notBegun("a legacy box running")
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	verifier.unverified = map[contract.HostName]string{"node": "legacy agy state remains on a box volume"}
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "legacy agy state remains on a box volume; nothing was changed") {
		t.Fatalf("activated over legacy agy state: %v", problem)
	}
	notBegun("legacy agy state found")
	// The held inventory refuses a late host. The original host is temporarily unreachable.
	verifier.unverified = nil
	verifier.during = func(cutover string) {
		if cutover != "" {
			verifier.during = nil
			if err := r.st.AddHost(r.ctx, box.Host{Name: "late", SSH: "user@late", State: box.HostReady, EngineHost: new(bool)}); err == nil {
				t.Error("a late host joined the held inventory")
			}
			verifier.unverified = map[contract.HostName]string{"node": "host connection unavailable"}
		}
	}
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "host connection unavailable") || !strings.Contains(problem.Message, "Antigravity stays held") {
		t.Fatalf("activated with a host the verification did not see: %v", problem)
	}
	verifier.unverified = nil
	if hold := r.admit("s4").Hold; hold != contract.ProviderHoldSwitching {
		t.Fatalf("agy work during the cutover: hold %q", hold)
	}
	if begun, err := r.actions.service.AgyCutoverBegun(r.ctx); err != nil || !begun {
		t.Fatalf("a legacy box opens a new agy exit after the cutover began: %v", err)
	}
	previewBegun := func() {
		t.Helper()
		before := len(verifier.cutovers)
		out, problem := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: id})
		if problem != nil || out.AgyCutover != nil || len(verifier.cutovers) != before {
			t.Fatalf("preview repeated the inventory: %+v, %v", out.AgyCutover, problem)
		}
	}
	previewBegun()
	r.actions.SetAgyHosts(&fakeAgyHosts{names: []contract.HostName{"node"}})
	if _, problem := r.actions.AgyUse(r.ctx, owner, contract.AgyUseRequest{Account: "Gem"}); problem == nil || !strings.Contains(problem.Message, "moved out of boxes") {
		t.Fatalf("the legacy switch after the cutover began: %v", problem)
	}
	if len(r.runtimes.calls) != 0 {
		t.Fatalf("a runtime started before the cutover was verified: %v", r.runtimes.calls)
	}
	out, problem := r.activate(id)
	if problem != nil {
		t.Fatal(problem)
	}
	if out.Activation == nil || out.Activation.State != contract.ProviderActive || out.Activation.Account != id {
		t.Fatalf("activation: %+v", out.Activation)
	}
	held, _, err := r.st.AgyCutover(r.ctx)
	if err != nil || !held.Verified {
		t.Fatalf("the cutover: %+v, %v", held, err)
	}
	previewBegun()
	// The preview and each activation that began inspect before the cutover; each attempt after it inspects for it.
	if !slices.Equal(verifier.cutovers, []string{"", "", "", held.ID, held.ID}) {
		t.Fatalf("inspections: %v", verifier.cutovers)
	}
	if !slices.Equal(r.runtimes.calls, []string{"start " + string(id)}) {
		t.Fatalf("runtimes: %v", r.runtimes.calls)
	}
	if admission := r.admit("s4"); admission.Hold != "" || admission.Activation.Account != id {
		t.Fatalf("agy work after the activation: %+v", admission)
	}
	if use := r.useState(); use.Active != id {
		t.Fatalf("the agy usage limits do not follow the active account: %+v", use)
	}
	// The owner's choice of another Antigravity account for a session holds its work, as for any governed provider.
	other, err := store.NewAgyAccountID()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.AddAgyAccount(r.ctx, other, "Gem 2", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.SetSessionAccountPin(r.ctx, "s4", other); err != nil {
		t.Fatal(err)
	}
	if hold := r.admit("s4").Hold; hold != contract.ProviderHoldPinConflict {
		t.Fatalf("agy work pinned to another account: hold %q", hold)
	}
	if err := r.st.SetSessionAccountPin(r.ctx, "s4", ""); err != nil {
		t.Fatal(err)
	}
	// A verified cutover is not verified again.
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "active account already") {
		t.Fatalf("activating the active account again: %v", problem)
	}
	if len(verifier.cutovers) != 5 {
		t.Fatalf("a verified cutover was verified again: %v", verifier.cutovers)
	}
}

func TestPiGActivationWithoutAntigravityCutover(t *testing.T) {
	r, id, verifier := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	r.actions.SetProviderRuntimes(r.runtimes, contract.HarnessPig)
	if _, problem := r.actions.AgyInspect(r.ctx, owner, contract.AgyInspectRequest{}); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := r.activate(id); problem == nil || problem.Code != contract.ErrUnavailable {
		t.Fatalf("Antigravity confirmation: %v", problem)
	}
	if _, begun, err := r.st.AgyCutover(r.ctx); err != nil || begun || len(verifier.cutovers) != 1 || len(r.runtimes.calls) != 0 {
		t.Fatalf("cutover begun=%v, inspections=%v, calls=%v: %v", begun, verifier.cutovers, r.runtimes.calls, err)
	}
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	if !slices.Equal(r.runtimes.calls, []string{"start a"}) || r.admit("s4").Hold != "" {
		t.Fatalf("PiG activation changed Antigravity: %v", r.runtimes.calls)
	}
}

// An engine that cannot verify the cutover refuses before it begins it, so nothing about agy changes.
func TestAgyActivationNeedsAVerifier(t *testing.T) {
	r, id, _ := newAgyGateRig(t)
	r.actions.SetAgyVerifier(nil)
	if _, problem := r.activate(id); problem == nil || problem.Code != contract.ErrUnavailable {
		t.Fatalf("activated with no verifier: %v", problem)
	}
	if _, begun, err := r.st.AgyCutover(r.ctx); err != nil || begun {
		t.Fatalf("the cutover began: %v", err)
	}
	if hold := r.admit("s4").Hold; hold != "" {
		t.Fatalf("agy work held with nothing begun: %q", hold)
	}
}

func (r *gateRig) useState() store.AgyUse {
	r.t.Helper()
	use, err := r.st.AgyUse(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	return use
}

// The preview names the sessions whose workflow agents the provider would serve, and marks a session stranded when its
// conversations would split between a governed provider and a legacy one.
func TestActivationPreviewNamesWorkflowsAndStranded(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if err := r.st.Write(r.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.ctx, `INSERT INTO wf_runs(id,room,session,name,description,script,version,args,profiles,inbox,state,started_at) VALUES
 ('w1','r','s1','one','','',1,'{}','["glm"]',0,'running',1),
 ('w3','r','s3','three','','',1,'{}','["opus"]',0,'running',1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	preview, problem := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: "a"})
	if problem != nil {
		t.Fatal(problem)
	}
	got := map[contract.SessionID]contract.ActivationSession{}
	for _, s := range preview.Sessions {
		got[s.Session] = s
	}
	if s := got["s1"]; !s.Stranded || len(s.Workflows) != 0 || s.Hold != "" {
		t.Fatalf("opus session with a glm workflow: %+v", s)
	}
	if s := got["s3"]; !s.Stranded || !slices.Equal(s.Workflows, []contract.ProfileName{"opus"}) {
		t.Fatalf("glm session with an opus workflow: %+v", s)
	}
	if s := got["s2"]; s.Stranded || s.Hold != "" {
		t.Fatalf("opus session alone: %+v", s)
	}
	// Account b serves only room "other".
	preview, problem = r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: "b"})
	if problem != nil {
		t.Fatal(problem)
	}
	if !slices.ContainsFunc(preview.Sessions, func(s contract.ActivationSession) bool {
		return s.Session == "s1" && s.Hold == contract.ProviderHoldRoomDenied
	}) {
		t.Fatalf("a session in a room b does not serve is not held: %+v", preview.Sessions)
	}
}

// The activation takes the switch's admission and the legacy agy operations' exclusion before it changes anything: while
// another switch runs, or a legacy `agy use`, import or seed holds the exclusion (paused in its preflight, say), it is
// refused and the cutover does not begin, so nothing legacy runs across it.
func TestAgyActivationTakesItsAdmissionFirst(t *testing.T) {
	r, id, verifier := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	end, ok := r.actions.service.AgyExclusive()
	if !ok {
		t.Fatal("the exclusion is taken")
	}
	if _, problem := r.activate(id); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("activated across a legacy agy operation: %v", problem)
	}
	end()
	r.actions.switchMu.Lock()
	if _, problem := r.activate(id); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("activated across another switch: %v", problem)
	}
	r.actions.switchMu.Unlock()
	if _, begun, err := r.st.AgyCutover(r.ctx); err != nil || begun {
		t.Fatalf("a refused activation began the cutover: %v", err)
	}
	if len(verifier.cutovers) != 0 || len(r.runtimes.calls) != 0 {
		t.Fatalf("a refused activation went on: %v %v", verifier.cutovers, r.runtimes.calls)
	}
	// A legacy switch paused in its preflight holds the exclusion until it ends: the activation waits for nothing and changes
	// nothing meanwhile, and the legacy switch, once it goes on, still runs before any cutover.
	hosts := &fakeAgyHosts{rig: &agyRig{layout: r.actions.service.layout}, names: []contract.HostName{"node"}, tokens: map[contract.HostName]string{}, down: map[contract.HostName]error{}, failOn: map[contract.HostName]error{}, stall: map[contract.HostName]bool{}}
	r.actions.SetAgyHosts(hosts)
	if err := r.st.ActivateAgyAccount(r.ctx, id); err != nil {
		t.Fatal(err)
	}
	other, err := store.NewAgyAccountID()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.AddAgyAccount(r.ctx, other, "Gem 2", time.Now()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, r.actions.service.layout.HostAgyToken(string(other)), "TOKEN-AGY-2-SENTINEL")
	paused, resume := make(chan struct{}), make(chan struct{})
	r.actions.afterAgyPreflight = func() {
		close(paused)
		<-resume
	}
	used := make(chan *contract.Error)
	go func() {
		_, problem := r.actions.AgyUse(r.ctx, owner, contract.AgyUseRequest{Account: "Gem 2"})
		used <- problem
	}()
	<-paused
	if _, problem := r.activate(id); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("activated while a legacy switch paused in its preflight: %v", problem)
	}
	if _, begun, err := r.st.AgyCutover(r.ctx); err != nil || begun {
		t.Fatalf("the cutover began under a paused legacy switch: %v", err)
	}
	close(resume)
	<-used
}

// A workspace that holds legacy agy state is reserved by the cutover, untouched for good, and the cutover never takes one
// that a session still works in: an open session's current workspace refuses it before anything changes, with what to do.
// Hosts outside reach, such as those an installation had before its ledger began, are recorded unproven, not refused.
func TestAgyActivationReservesLegacyWorkspaces(t *testing.T) {
	r, id, verifier := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped',host='node' WHERE id='b4'")
	sqlExec(t, r.st, "INSERT INTO meta(key,value) VALUES('host_ledger','partial')")
	verifier.retained = map[contract.HostName][]box.RetainedNamespace{"node": {{Box: "b4", Epoch: 3, Digest: "d4"}}}
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "session four's workspace b4 on host node holds legacy agy state") || !strings.Contains(problem.Message, "nothing was changed") {
		t.Fatalf("activated over an open session's legacy workspace: %v", problem)
	}
	if _, begun, err := r.st.AgyCutover(r.ctx); err != nil || begun {
		t.Fatalf("the cutover began: %v", err)
	}
	// The session's box is gone, its workspace left on the host as a cleanup debt.
	sqlExec(t, r.st, "UPDATE boxes SET state='deleted' WHERE id='b4'; INSERT INTO room_leftovers(host,room,box,slice) VALUES('node','r','b4','slice-b4')")
	preview, problem := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: id})
	if problem != nil || preview.AgyCutover == nil || !preview.AgyCutover.PreLedger || !slices.Equal(preview.AgyCutover.Retained, []contract.RetainedWorkspace{{Host: "node", Box: "b4", Room: "r", Session: "s4"}}) {
		t.Fatalf("preview: %+v, %v", preview.AgyCutover, problem)
	}
	if _, begun, err := r.st.AgyCutover(r.ctx); err != nil || begun {
		t.Fatalf("the preview began the cutover: %v", err)
	}
	out, problem := r.activate(id)
	if problem != nil || out.Activation == nil || out.Activation.State != contract.ProviderActive {
		t.Fatalf("activation: %+v, %v", out.Activation, problem)
	}
	if err := r.st.CheckBoxAccess(r.ctx, "node", "b4"); !errors.Is(err, box.ErrRetained) {
		t.Fatalf("the legacy workspace is not retained: %v", err)
	}
	if debts, err := r.st.BoxLeftovers(r.ctx, "b4"); err != nil || len(debts) != 0 {
		t.Fatalf("the legacy workspace is still a cleanup debt: %+v, %v", debts, err)
	}
	if len(r.runtimes.calls) != 1 {
		t.Fatalf("runtimes: %v", r.runtimes.calls)
	}
}

// An Antigravity account's removal waits for no activation: while one holds the account, from its first check to its
// switch's hold, the removal is refused, so the activation never holds Antigravity for an account that is gone.
func TestAgyRemovalDuringActivation(t *testing.T) {
	r, id, verifier := newAgyGateRig(t)
	if err := r.actions.service.ConfigureOperations(r.ctx, map[contract.OpKind]approve.Entry{"accounts.action": r.actions.Entry()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	verifier.during = func(string) {
		if _, problem := r.actions.AccountsRemove(r.ctx, owner, contract.AccountsRemoveRequest{AccountID: id}); problem == nil || problem.Code != contract.ErrConflict {
			t.Errorf("removed the account an activation holds: %v", problem)
		}
	}
	out, problem := r.activate(id)
	if problem != nil || out.Activation == nil || out.Activation.Account != id || out.Activation.State != contract.ProviderActive {
		t.Fatalf("activation: %+v, %v", out.Activation, problem)
	}
	if exists, err := r.st.AgyAccountExists(r.ctx, id); err != nil || !exists {
		t.Fatalf("the account is gone: %v", err)
	}
}

// A restart has discarded the boot witness. The owner's switch must stop
// the old runtime, then leave it stopped until strict identification has a
// chance to finish. It cannot depend on a heartbeat during the switch.
func TestAgyActivationAfterEngineHostRestart(t *testing.T) {
	r, id, _ := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	if _, problem := r.activate(id); problem != nil {
		t.Fatal(problem)
	}
	// The machine was registered as compute after the initial cutover.
	if err := r.st.SetEngineHost(r.ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if err := r.st.AddHost(r.ctx, box.Host{Name: "exec", SSH: "user@exec", State: box.HostReady, ExecOnly: true, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	if err := r.st.HoldAgyOnEngineHost(r.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.ResetEngineHosts(r.ctx); err != nil {
		t.Fatal(err)
	}
	r.runtimes.calls = nil
	refuse := func(reason string) {
		t.Helper()
		out, problem := r.activate(id)
		if problem == nil || !strings.Contains(problem.Message, reason) || out.Activation == nil || out.Activation.State != contract.ProviderHeld {
			t.Fatalf("retry while unproven: %+v, %v", out.Activation, problem)
		}
		snapshot, err := r.st.ProviderActivations(r.ctx)
		if err != nil || snapshot.Providers[contract.ProviderAgy].Live.Account != "" || !slices.Equal(r.runtimes.calls, []string{"stop " + string(id)}) {
			t.Fatalf("new runtime before identification: %v, %v", r.runtimes.calls, err)
		}
	}
	refuse("retry after all registered hosts pass strict inspection")
	if err := r.st.SetEngineHost(r.ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	refuse("waiting for host identification") // exec-only must identify too
	if err := r.st.SetEngineHost(r.ctx, 2, true); err != nil {
		t.Fatal(err)
	}
	refuse("duplicate registrations")
	if err := r.st.SetEngineHost(r.ctx, 1, false); err != nil {
		t.Fatal(err)
	}
	refuse("exec-only registration")
	if err := r.st.SetEngineHost(r.ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if err := r.st.SetEngineHost(r.ctx, 2, false); err != nil {
		t.Fatal(err)
	}
	out, problem := r.activate(id)
	if problem != nil || out.Activation == nil || out.Activation.State != contract.ProviderActive || !slices.Equal(r.runtimes.calls, []string{"stop " + string(id), "start " + string(id)}) {
		t.Fatalf("owner retry after identification: %+v, %v, %v", out.Activation, problem, r.runtimes.calls)
	}
}

func TestAgyActivationReportsCurrentAndRecordedExecOnlyRoles(t *testing.T) {
	r, id, _ := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	h := box.Host{Name: "shell", State: box.HostReady, SSH: "private@route", NoAgents: true, ExecOnly: true, EngineHost: new(bool)}
	if err := r.st.AddHost(r.ctx, h); err != nil {
		t.Fatal(err)
	}
	listed := func(registration int64, recorded bool) {
		t.Helper()
		got, problem := r.actions.AccountsList(r.ctx, owner, contract.AccountsListRequest{})
		if problem != nil || !slices.Equal(got.AgyExecOnly, []contract.AgyExecOnlyHost{{Host: h.Name, Registration: registration, Recorded: recorded}}) {
			t.Fatal(got.AgyExecOnly, problem)
		}
	}
	listed(2, false)
	preview, problem := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: id})
	if problem != nil || preview.AgyCutover == nil || !slices.Equal(preview.AgyCutover.ExecOnly, []contract.AgyExecOnlyHost{{Host: h.Name, Registration: 2}}) || len(preview.AgyCutover.Unproven) != 0 {
		t.Fatal(preview.AgyCutover, problem)
	}
	if _, problem := r.activate(id); problem != nil {
		t.Fatal(problem)
	}
	listed(2, true)
	if err := r.st.RemoveHost(r.ctx, h.Name); err != nil {
		t.Fatal(err)
	}
	if err := r.st.AddHost(r.ctx, h); err != nil {
		t.Fatal(err)
	}
	listed(3, false)
}
