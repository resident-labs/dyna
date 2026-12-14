package engine

import (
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

// newAgyGateRig is the gate rig with an agy session s4 in room r, its legacy box b4 still running, one added Antigravity
// account with a stored sign-in, and a registered host "node".
func newAgyGateRig(t *testing.T) (*gateRig, contract.AccountID) {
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
	r.actions.SetProviderRuntimes(r.runtimes, contract.HarnessPig, contract.HarnessAgy)
	return r, id
}

func TestAgyActivationIsolatedFromInventory(t *testing.T) {
	r, id := newAgyGateRig(t)
	preview, problem := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: id})
	if problem != nil {
		t.Fatal(problem)
	}
	if !slices.ContainsFunc(preview.Sessions, func(s contract.ActivationSession) bool { return s.Session == "s4" && s.LegacyBox }) {
		t.Fatalf("the preview does not name the agy session's legacy box: %+v", preview.Sessions)
	}
	if hold := r.admit("s4").Hold; hold != contract.ProviderHoldAgyRetired {
		t.Fatal(hold)
	}
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	sqlExec(t, r.st, "UPDATE hosts SET state='offline',engine_host=NULL WHERE name='node'")
	out, problem := r.activate(id)
	if problem != nil || out.Activation == nil || out.Activation.State != contract.ProviderActive || out.Activation.Account != id {
		t.Fatal(out.Activation, problem)
	}
	if rows(t, r.st, "SELECT count(*) FROM agy_cutover") != 0 {
		t.Fatal("activation wrote retired inventory")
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
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "active account already") {
		t.Fatalf("activating the active account again: %v", problem)
	}

}

func TestPiGActivationWithoutAntigravityCutover(t *testing.T) {
	r, id := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	r.actions.SetProviderRuntimes(r.runtimes, contract.HarnessPig)
	if _, problem := r.activate(id); problem == nil || problem.Code != contract.ErrUnavailable {
		t.Fatalf("Antigravity confirmation: %v", problem)
	}
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	if !slices.Equal(r.runtimes.calls, []string{"start a"}) || r.admit("s4").Hold != contract.ProviderHoldAgyRetired {
		t.Fatalf("PiG activation changed Antigravity: %v", r.runtimes.calls)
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

// Prevent races with account import or another switch.
func TestAgyActivationTakesItsAdmissionFirst(t *testing.T) {
	r, id := newAgyGateRig(t)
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
	if len(r.runtimes.calls) != 0 {
		t.Fatalf("a refused activation went on: %v", r.runtimes.calls)
	}

}

func TestIsolatedActivationIgnoresRetiredInventory(t *testing.T) {
	for _, setup := range []string{`INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,'previous','held',1,0)`, `INSERT INTO agy_account(one,held) VALUES(1,1)`} {
		r, id := newAgyGateRig(t)
		sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
		sqlExec(t, r.st, setup)
		if _, p := r.activate(id); p != nil || !r.agyRow().Serving() {
			t.Fatal(setup, p)
		}

	}
}

func TestAgyRemovalDuringActivation(t *testing.T) {
	r, id := newAgyGateRig(t)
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
	r, id := newAgyGateRig(t)
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	if err := r.st.SetEngineHost(r.ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, p := r.activate(id); p != nil {
		t.Fatal(p)
	}
	storetest.Hold(t, r.st, r.agyRow().Activation)
	if err := r.st.ResetEngineHosts(r.ctx); err != nil {
		t.Fatal(err)
	}
	if _, p := r.activate(id); p != nil {
		t.Fatal(p)
	}
	if !slices.Equal(r.runtimes.calls, []string{"start " + string(id), "stop " + string(id), "start " + string(id)}) {
		t.Fatal(r.runtimes.calls)
	}
}

func (r *gateRig) agyRow() store.ProviderActivation {
	r.t.Helper()
	snap, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	return snap.Providers[contract.ProviderAgy]
}
