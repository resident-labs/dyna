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
	"github.com/resident-labs/dyna/engine/store"
)

const agyGateProfiles = `{
  "opus": {"provider": "anthropic", "model": "claude-opus", "allowedModels": ["claude-opus"], "thinking": "high"},
  "glm": {"provider": "openai", "model": "glm-5.3", "allowedModels": ["glm-5.3"], "thinking": "high"},
  "gem": {"provider": "google", "model": "gemini-3.8-flash", "allowedModels": ["gemini-3.8-flash"], "thinking": "low", "harness": "agy"}
}`

// fakeAgyVerifier answers the cutover's verification with fixed evidence; it inspects nothing.
type fakeAgyVerifier struct {
	evidence []store.AgyHostEvidence
	cutovers []string
}

func (f *fakeAgyVerifier) Verify(_ context.Context, cutover string) ([]store.AgyHostEvidence, error) {
	f.cutovers = append(f.cutovers, cutover)
	return f.evidence, nil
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
	if err := r.st.AddHost(r.ctx, box.Host{Name: "node", SSH: "user@node", State: box.HostReady}); err != nil {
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
	return r, id, verifier
}

// Activating an Antigravity account first carries the cutover to its verified end: it begins for good and holds agy work
// at once, waits while a legacy agy box runs, refuses while any registered host is unverified, and only then switches.
func TestAgyActivationBehindTheCutover(t *testing.T) {
	r, id, verifier := newAgyGateRig(t)
	preview, problem := r.activate(id)
	if problem == nil {
		t.Fatal("activated with a legacy agy box running")
	}
	if !strings.Contains(problem.Message, "legacy agy boxes still run") {
		t.Fatalf("refusal: %v", problem)
	}
	if !slices.ContainsFunc(preview.Sessions, func(s contract.ActivationSession) bool { return s.Session == "s4" }) {
		t.Fatalf("the agy session is not in the preview: %+v", preview.Sessions)
	}
	if hold := r.admit("s4").Hold; hold != contract.ProviderHoldSwitching {
		t.Fatalf("agy work during the cutover: hold %q", hold)
	}
	r.actions.SetAgyHosts(&fakeAgyHosts{names: []contract.HostName{"node"}})
	if _, problem := r.actions.AgyUse(r.ctx, owner, contract.AgyUseRequest{Account: "Gem"}); problem == nil || !strings.Contains(problem.Message, "moved out of boxes") {
		t.Fatalf("the legacy switch after the cutover began: %v", problem)
	}
	if len(verifier.cutovers) != 0 || len(r.runtimes.calls) != 0 {
		t.Fatalf("went on past a running legacy box: verified %v, runtimes %v", verifier.cutovers, r.runtimes.calls)
	}
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	// The verifier covers "node" but not a host registered since it listed them.
	verifier.evidence = []store.AgyHostEvidence{{Host: "node", Verified: true}}
	if err := r.st.AddHost(r.ctx, box.Host{Name: "late", SSH: "user@late", State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "late (registered, but the verification did not cover it)") {
		t.Fatalf("activated with an unverified host: %v", problem)
	}
	if len(r.runtimes.calls) != 0 {
		t.Fatalf("a runtime started before the cutover was verified: %v", r.runtimes.calls)
	}
	verifier.evidence = append(verifier.evidence, store.AgyHostEvidence{Host: "late", Verified: true})
	out, problem := r.activate(id)
	if problem != nil {
		t.Fatal(problem)
	}
	if out.Activation == nil || out.Activation.State != contract.ProviderActive || out.Activation.Account != id {
		t.Fatalf("activation: %+v", out.Activation)
	}
	if verifier.cutovers[0] != verifier.cutovers[1] {
		t.Fatalf("the verifications named different cutovers: %v", verifier.cutovers)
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
	verifier.evidence = nil
	if _, problem := r.activate(id); problem == nil || !strings.Contains(problem.Message, "active account already") {
		t.Fatalf("activating the active account again: %v", problem)
	}
	if len(verifier.cutovers) != 2 {
		t.Fatalf("a verified cutover was verified again: %v", verifier.cutovers)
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
