package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/store"
)

type inventoryRunner struct {
	machine        string
	machineReads   int
	inventoryReads int
	cutover        string
	provider       string
	volume         string
	native         bool
	primary        string
	state          int
	during         func()
}

func (r *inventoryRunner) Run(ctx context.Context, in []byte, args ...string) ([]byte, error) {
	cmd := args[len(args)-1]
	if i := slices.Index(args, "-O"); i >= 0 {
		if args[i+1] == "check" {
			r.primary = args[slices.Index(args, "-S")+1]
			return nil, os.WriteFile(r.primary, nil, 0600)
		}
		return nil, nil
	}
	if strings.Contains(cmd, "/etc/machine-id") && !strings.Contains(cmd, "dyna-agy-retained") {
		r.machineReads++
		id := r.machine
		if id == "" {
			id = "0123456789abcdef0123456789abcdef"
		}
		return []byte(fmt.Sprintf("%sDYNA-END %020d 000\n", id, len(id))), nil
	}
	if r.native && !strings.Contains(cmd, "dyna-agy-retained") {
		return (&nativePinnedRunner{}).Run(ctx, in, args...)
	}
	if !strings.Contains(cmd, "dyna-agy-retained") || !strings.Contains(cmd, r.cutover) || string(in) != "DYNA-IN 00000000000000000000\n" {
		return nil, fmt.Errorf("unexpected command")
	}
	r.inventoryReads++
	if r.during != nil {
		r.during()
	}
	body := "root /volumes\n" + r.volume + "complete " + r.cutover + "\n" + r.provider
	if r.state != 0 {
		body = "PRIVATE SENTINEL"
	}
	return []byte(fmt.Sprintf("%sDYNA-END %020d %03d\n", body, len(body), r.state)), nil
}

// The inspection covers every open registration of the snapshot it is given, before the cutover begins and for the held
// cutover after, without importing history from previous registrations; a finding is reported by its reason, never by what the host printed.
func TestVerifyAgyRetirementCoversEveryOpenRegistration(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := &Boxes{Store: s, hosts: map[contract.HostName]*podman.Host{}}
	for _, name := range []contract.HostName{"a", "b"} {
		if err := s.AddHost(ctx, box.Host{Name: name, SSH: "ssh://" + string(name), State: box.HostReady, EngineHost: new(bool)}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordEvent(ctx, contract.Event{ID: contract.EventID(name), Body: contract.BoxChanged{Box: "box_1", Host: name, To: contract.BoxReady}}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Verify(ctx, "not-held", snapshot, time.Minute); err == nil {
		t.Fatal("verified without a hold")
	}
	probe := &inventoryRunner{}
	var firstMaster string
	for _, r := range snapshot.Open() {
		h, err := podman.New(r.SSH, t.TempDir(), string(r.Host), probe, "/data")
		if err != nil {
			t.Fatal(err)
		}
		// Have the scripted master ready before read-only preflight.
		h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
			return s.AgyAdmission(ctx, r.Host, mutate)
		})
		if _, err := h.MachineID(ctx); err != nil {
			t.Fatal(err)
		}
		if r.Host == "a" {
			firstMaster = probe.primary
		}
		b.hosts[r.Host] = h
	}
	inspect := func(ctx context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
		return b.Verify(ctx, "", snapshot, time.Minute)
	}
	refuse := func() {
		t.Helper()
		if _, err := s.PlanAgyCutover(ctx, inspect); err == nil {
			t.Fatal("began cutover with an unverified registration")
		}
		if _, begun, err := s.AgyCutover(ctx); err != nil || begun {
			t.Fatal("preflight changed dispatch", err)
		}
	}
	a := b.hosts["a"]
	b.hosts["a"] = b.hosts["b"]
	refuse() // stale cached route
	b.hosts["a"] = a
	calls := 0
	probe.during = func() {
		calls++
		if calls == 2 {
			delete(b.hosts, "a")
		}
	}
	refuse() // The first driver left while inspecting the second.
	b.hosts["a"] = a
	calls = 0
	probe.during = func() {
		calls++
		if calls == 2 {
			// Replace A's control path without a driver or generation change.
			if err := os.Remove(firstMaster); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(firstMaster, nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if evidence, err := b.Verify(ctx, "", snapshot, time.Minute); err == nil || evidence != nil || !strings.Contains(err.Error(), "host a connection changed") {
		t.Fatalf("accepted a partial batch after a master swap: %+v, %v", evidence, err)
	}
	probe.during = nil
	probe.state = 35
	refuse() // retained state
	probe.state = 0
	plan, err := s.PlanAgyCutover(ctx, inspect)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := s.BeginAgyCutover(ctx, plan, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Verify(ctx, "", snapshot, time.Minute); err == nil {
		t.Fatal("inspected as before the cutover once it began")
	}
	if _, err := b.Verify(ctx, "different", snapshot, time.Minute); err == nil {
		t.Fatal("verified a different cutover")
	}
	probe.cutover = hold.ID
	probe.during = func() {
		if err := s.RemoveHost(ctx, "a"); err == nil {
			t.Fatal("removed host during inspection")
		}
	}
	got, err := b.Verify(ctx, hold.ID, snapshot, time.Minute)
	if err != nil || len(got) != 2 || got[0].Host != "a" || got[0].Registration != 1 || !got[0].Verified || !got[1].Verified {
		t.Fatal(got, err)
	}
	probe.state = 35
	got, err = b.Verify(ctx, hold.ID, snapshot, time.Minute)
	if err != nil || len(got) != 2 || got[0].Verified || strings.Contains(got[0].Detail, "PRIVATE") || !strings.Contains(got[0].Detail, "complete host inventory") || got[1].Verified {
		t.Fatal(got, err)
	}
}

func TestAgyInventoryReservesOnlyTheOpenRegistration(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := &Boxes{Store: s, hosts: map[contract.HostName]*podman.Host{}}
	add := func(name contract.HostName, runner *inventoryRunner) *podman.Host {
		t.Helper()
		ssh := "ssh://" + string(name)
		if err := s.AddHost(ctx, box.Host{Name: name, SSH: ssh, State: box.HostReady, EngineHost: new(bool)}); err != nil {
			t.Fatal(err)
		}
		h, err := podman.New(ssh, t.TempDir(), string(name), runner, "/data")
		if err != nil {
			t.Fatal(err)
		}
		h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
			return s.AgyAdmission(ctx, name, mutate)
		})
		if _, err := h.MachineID(ctx); err != nil {
			t.Fatal(err)
		}
		b.hosts[name] = h
		return h
	}
	for _, name := range []contract.HostName{"gone", "reused"} {
		add(name, &inventoryRunner{})
		if err := s.RecordEvent(ctx, contract.Event{ID: contract.EventID(name), Body: contract.BoxChanged{Box: "box_old", Host: name, To: contract.BoxReady}}); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveHost(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	old := b.hosts["reused"]
	const container = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const volume = `volume box_1 dyna-box-box_1 4 1:2:1:3:10
id ` + container + `
{"ID":"` + container + `","Name":"box_1","Box":"box_1","Status":"exited","Mounts":[{"Type":"volume","Name":"dyna-box-box_1","Source":"/volumes/dyna-box-box_1/_data","Destination":"/box"}]}
`
	probe := &inventoryRunner{volume: volume}
	fresh := add("reused", probe)
	if err := s.AddBoxLeftover(ctx, "reused", "r", "box_1", "slice"); err != nil {
		t.Fatal(err)
	}
	inspect := func(ctx context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
		return b.Verify(ctx, "", snapshot, time.Minute)
	}
	b.hosts["reused"] = old
	if _, err := s.PlanAgyCutover(ctx, inspect); err == nil {
		t.Fatal("accepted a previous driver at the same SSH destination")
	}
	b.hosts["reused"] = fresh
	plan, err := s.PlanAgyCutover(ctx, inspect)
	if err != nil || len(plan.Evidence) != 1 || len(plan.Retained) != 1 || plan.Retained[0].Registration != 3 || plan.Retained[0].Namespace.Epoch != 4 {
		t.Fatalf("plan: %+v, %v", plan, err)
	}
	hold, err := s.BeginAgyCutover(ctx, plan, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	probe.cutover = hold.ID
	for _, observed := range []string{"", strings.Replace(volume, " 4 ", " 5 ", 1), volume} {
		probe.volume = observed
		evidence, err := b.Verify(ctx, hold.ID, plan.Snapshot, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		problems, err := s.RecordAgyEvidence(ctx, hold.ID, plan.Snapshot.Revision, evidence, time.Now())
		if err != nil || (len(problems) == 0) != (observed == volume) {
			t.Fatalf("%q: %v, %v", observed, problems, err)
		}
	}
	// Global evidence is not a launch proof. A fresh observation by this
	// registration must precede placement, even without a new heartbeat.
	if b.HostHealth("reused") != contract.HostDegraded {
		t.Fatal("global inventory authorized placement")
	}
	if err := fresh.RequireAgyRetired(ctx, hold.ID); err != nil {
		t.Fatal(err)
	}
	if b.HostHealth("reused") == contract.HostDegraded {
		t.Fatal("current master proof did not admit placement")
	}
	if _, err := b.ExecArgv(ctx, "reused", "box_1", "true"); !errors.Is(err, box.ErrRetained) {
		t.Fatalf("retained command: %v", err)
	}
	if err := s.CheckBoxAccess(ctx, "reused", "box_1"); !errors.Is(err, box.ErrRetained) {
		t.Fatal(err)
	}
}

// No accounts, token files, models or provider runtime are configured. Even
// an identified engine must use strict inventory, not an activation preview.
func TestAgyInspectUsesStrictInventory(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := &Boxes{Store: st, hosts: map[contract.HostName]*podman.Host{}}
	b.machineIDFile = t.TempDir() + "/machine-id"
	if err := os.WriteFile(b.machineIDFile, []byte(strings.Repeat("e", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	actions := engine.New(st, nil, nil, time.Now).ConfigureAccounts(nil, nil)
	actions.SetAgyVerifier(b)
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	inspect := func() []contract.AgyInspectHost {
		t.Helper()
		out, problem := actions.AgyInspect(ctx, owner, contract.AgyInspectRequest{})
		if problem != nil {
			t.Fatal(problem)
		}
		data, err := json.Marshal(out)
		if err != nil || strings.Contains(string(data), "PRIVATE") || strings.Contains(string(data), "box_1") || strings.Contains(string(data), "0123456789abcdef") {
			t.Fatalf("inventory output leaked: %s", data)
		}
		return out.Hosts
	}
	if _, problem := actions.AgyInspect(ctx, owner, contract.AgyInspectRequest{}); problem == nil {
		t.Fatal("empty batch accepted")
	}
	probed := &inventoryRunner{volume: "volume box_1 dyna-box-box_1 4 1:2:1:3:10\n"}
	failed := &inventoryRunner{state: 35}
	execOnly := &inventoryRunner{}
	for i, r := range []*inventoryRunner{probed, failed, execOnly, nil} {
		name := contract.HostName(fmt.Sprintf("node%d", i))
		ssh := "PRIVATE@" + string(name)
		if err := st.AddHost(ctx, box.Host{Name: name, SSH: ssh, State: box.HostReady, EngineHost: new(i == 0), ExecOnly: i == 2, NoAgents: i == 2}); err != nil {
			t.Fatal(err)
		}
		if r == nil {
			continue
		}
		h, err := podman.New(ssh, t.TempDir(), string(name), r, "/data")
		if err != nil {
			t.Fatal(err)
		}
		h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
			return st.AgyAdmission(ctx, name, mutate)
		})
		if _, err := h.MachineID(ctx); err != nil {
			t.Fatal(err)
		}
		b.hosts[name] = h
	}
	if _, problem := actions.AgyInspect(ctx, contract.Principal{Kind: contract.PrincipalSession}, contract.AgyInspectRequest{}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatal("session inspection", problem)
	}
	probed.during = func() {
		if _, problem := actions.AgyInspect(ctx, owner, contract.AgyInspectRequest{}); problem == nil || problem.Code != contract.ErrConflict {
			t.Fatal("queued simultaneous diagnostic", problem)
		}
	}
	got := inspect()
	if len(got) != 4 || got[0].Inert == nil || *got[0].Inert != 1 || got[0].Registration != 1 || got[1].Failure != "volume" || got[2].Failure != "" || !got[2].ExecOnly || got[2].Inert != nil || execOnly.inventoryReads != 0 || execOnly.machineReads != 2 || got[3].Failure != "registration" {
		t.Fatalf("wrong observations: %+v", got)
	}
	if _, begun, err := st.AgyCutover(ctx); err != nil || begun {
		t.Fatal("inspection took a hold", err)
	}
	if err := st.AgyCutoverPossible(ctx); !errors.Is(err, store.ErrAgyCutoverImpossible) {
		t.Fatal("inspection enabled the engine", err)
	}
	if err := st.SetEngineHost(ctx, 1, false); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveHost(ctx, "node3"); err != nil {
		t.Fatal(err)
	}
	failed.state = 0
	probed.during = nil
	probed.volume = ""
	plan, err := st.PlanAgyCutover(ctx, func(ctx context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
		return b.Verify(ctx, "", snapshot, time.Minute)
	})
	if err != nil || plan.Evidence[2].Verified || !plan.Evidence[2].ExecOnly() || execOnly.inventoryReads != 0 || execOnly.machineReads != 3 {
		t.Fatal("host commands were not accounted for distinctly", err)
	}
	execOnly.machine = "PRIVATE invalid"
	if got := inspect()[2]; got.Failure != "exec-identity" || got.ExecOnly || got.Inert != nil {
		t.Fatal(got)
	}
	execOnly.machine = strings.Repeat("e", 32)
	for _, h := range inspect() {
		if h.Inert != nil || h.ExecOnly || h.Failure != "batch-unavailable" {
			t.Fatal("accepted the engine identity", h)
		}
	}
	execOnly.machine = ""
	failed.during = func() {
		if err := st.AddHost(ctx, box.Host{Name: "new", State: box.HostReady}); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range inspect() {
		if h.Inert != nil || h.ExecOnly || h.Failure != "batch-changed" {
			t.Fatal("stale observation", h)
		}
	}
	failed.during = func() { delete(b.hosts, "node0") }
	for _, h := range inspect() {
		if h.Inert != nil || h.Failure != "batch-unavailable" {
			t.Fatal("changed driver accepted", h)
		}
	}
}

func TestVerifyKeepsExecOnlyPinThroughFullInventory(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := &Boxes{Store: s, hosts: map[contract.HostName]*podman.Host{}, machineIDFile: t.TempDir() + "/machine-id"}
	if err := os.WriteFile(b.machineIDFile, []byte(strings.Repeat("e", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	add := func(name contract.HostName, execOnly bool) *inventoryRunner {
		t.Helper()
		ssh := "private@" + string(name)
		if err := s.AddHost(ctx, box.Host{Name: name, SSH: ssh, State: box.HostReady, ExecOnly: execOnly, NoAgents: execOnly, EngineHost: new(bool)}); err != nil {
			t.Fatal(err)
		}
		r := &inventoryRunner{}
		h, err := podman.New(ssh, t.TempDir(), string(name), r, "/data")
		if err != nil {
			t.Fatal(err)
		}
		h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
			return s.AgyAdmission(ctx, name, mutate)
		})
		if _, err := h.MachineID(ctx); err != nil {
			t.Fatal(err)
		}
		b.hosts[name] = h
		return r
	}
	shell, full := add("shell", true), add("full", false)
	verify := func() ([]store.AgyHostEvidence, error) {
		snapshot, err := s.HostRegistrations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return b.Verify(ctx, "", snapshot, time.Minute)
	}
	full.during = func() {
		if err := os.Remove(shell.primary); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shell.primary, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if evidence, err := verify(); err == nil || evidence != nil || !strings.Contains(err.Error(), "host shell connection changed") {
		t.Fatal("lost exec-only pin", err)
	}
	full.during = nil
	other := add("other", true)
	if evidence, err := verify(); err == nil || evidence != nil || !strings.Contains(err.Error(), "another exec-only") {
		t.Fatal("accepted duplicate physical identity", err)
	}
	other.machine = strings.Repeat("c", 32)
	if evidence, err := verify(); err != nil || !evidence[0].ExecOnly() || !evidence[1].Verified || !evidence[2].ExecOnly() || shell.inventoryReads != 0 || other.inventoryReads != 0 {
		t.Fatal("fresh role and strict compute inventory", err)
	}
}
