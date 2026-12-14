package engine

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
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
	verifier := &fakeAgyVerifier{}
	r.actions.SetAgyVerifier(verifier)
	r.actions.SetProviderRuntimes(r.runtimes, contract.HarnessPig, contract.HarnessAgy)
	return r, id, verifier
}

// Publishing a provider row alone is not evidence that legacy access ended.
func TestAgyServingRowCannotReplaceVerifiedCutover(t *testing.T) {
	r, id, _ := newAgyGateRig(t)
	storetest.Activate(t, r.st, contract.ProviderAgy, id)
	if a := r.admit("s4"); a.Hold != contract.ProviderHoldAgyRetired || a.Activation.Account != "" {
		t.Fatal(a)
	}
	if _, begun, err := r.st.AgyCutover(r.ctx); err != nil || begun {
		t.Fatal(begun, err)
	}
}

func TestAgyActivationIsolatedFromInventory(t *testing.T) {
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
		if hold := r.admit("s4").Hold; hold != contract.ProviderHoldAgyRetired {
			t.Fatalf("%s: expected retirement before cutover: %q", when, hold)
		}
	}
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "legacy agy boxes still run; stop them first; nothing was changed") {
		t.Fatalf("activated with a legacy agy box running: %v", problem)
	}
	notBegun("a legacy box running")
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	sqlExec(t, r.st, "UPDATE hosts SET state='offline',engine_host=NULL WHERE name='node'")
	verifier.unverified = map[contract.HostName]string{"node": "host unavailable"}
	if preview.AgyCutover != nil || len(verifier.cutovers) != 0 {
		t.Fatal("preview inspected hosts")
	}
	out, problem := r.activate(id)
	if problem != nil || out.Activation == nil || out.Activation.State != contract.ProviderActive || out.Activation.Account != id {
		t.Fatal(out.Activation, problem)
	}
	held, _, err := r.st.AgyCutover(r.ctx)
	if err != nil || !held.Isolated || held.Verified || held.ID == "" || len(verifier.cutovers) != 0 {
		t.Fatal(held, err, verifier.cutovers)
	}
	var evidence, verifiedAt int
	if err := r.st.Read().QueryRowContext(r.ctx, `SELECT (SELECT count(*) FROM agy_cutover_hosts),verified_at FROM agy_cutover`).Scan(&evidence, &verifiedAt); err != nil || evidence != 0 || verifiedAt != 0 {
		t.Fatal("invented inventory", evidence, verifiedAt, err)
	}
	if _, p := r.actions.AgyInspect(r.ctx, owner, contract.AgyInspectRequest{}); p != nil || len(verifier.cutovers) != 1 {
		t.Fatal("explicit inspection unavailable", p)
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
	if len(verifier.cutovers) != 1 {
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
	if !slices.Equal(r.runtimes.calls, []string{"start a"}) || r.admit("s4").Hold != contract.ProviderHoldAgyRetired {
		t.Fatalf("PiG activation changed Antigravity: %v", r.runtimes.calls)
	}
}

func TestAgyActivationWithoutVerifier(t *testing.T) {
	r, id, _ := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	r.actions.SetAgyVerifier(nil)
	if _, problem := r.activate(id); problem != nil {
		t.Fatal(problem)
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
// another switch runs, or an import holds the exclusion, it is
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

}

func TestIsolatedActivationPreservesLegacyHolds(t *testing.T) {
	for _, setup := range []string{`INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,'previous','held',1,0)`, `INSERT INTO agy_account(one,held) VALUES(1,1)`} {
		r, id, _ := newAgyGateRig(t)
		sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
		sqlExec(t, r.st, setup)
		if _, p := r.activate(id); p == nil || p.Code != contract.ErrConflict || len(r.runtimes.calls) != 0 {
			t.Fatal(setup, p)
		}
		if c, _, err := r.st.AgyCutover(r.ctx); err != nil || c.Isolated || c.Verified {
			t.Fatal(c, err)
		}
	}
}

func TestAgyRemovalDuringActivation(t *testing.T) {
	r, id, _ := newAgyGateRig(t)
	if err := r.actions.service.ConfigureOperations(r.ctx, map[contract.OpKind]approve.Entry{"accounts.action": r.actions.Entry()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	r.runtimes.probe = func(string) {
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

func TestIsolatedActivationAfterEngineHostRestart(t *testing.T) {
	r, id, verifier := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	if err := r.st.SetEngineHost(r.ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, p := r.activate(id); p != nil {
		t.Fatal(p)
	}
	if err := r.st.HoldAgyOnEngineHost(r.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.ResetEngineHosts(r.ctx); err != nil {
		t.Fatal(err)
	}
	if _, p := r.activate(id); p != nil {
		t.Fatal(p)
	}
	if len(verifier.cutovers) != 0 || !slices.Equal(r.runtimes.calls, []string{"start " + string(id), "stop " + string(id), "start " + string(id)}) {
		t.Fatal(r.runtimes.calls, verifier.cutovers)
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
	if problem != nil || preview.AgyCutover != nil {
		t.Fatal(preview.AgyCutover, problem)
	}
	if _, problem := r.activate(id); problem != nil {
		t.Fatal(problem)
	}
	listed(2, false)
	if err := r.st.RemoveHost(r.ctx, h.Name); err != nil {
		t.Fatal(err)
	}
	if err := r.st.AddHost(r.ctx, h); err != nil {
		t.Fatal(err)
	}
	listed(3, false)
}
