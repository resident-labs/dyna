package ci

import (
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// A host with ci off gets no runner, and its runners come back when ci is on again.
func TestThePoolSkipsACIOffHost(t *testing.T) {
	f := newFixture(2)
	f.store.hosts[0].CI = false
	if capacity := f.scale(1); capacity != 0 || len(f.sets.names) != 0 || len(f.drivers["pve"].runners) != 0 {
		t.Fatalf("ci off: capacity %d, registered %v, runners %+v", capacity, f.sets.names, f.drivers["pve"].runners)
	}
	f.store.hosts[0].CI = true
	if capacity := f.scale(1); capacity != 2 || len(f.drivers["pve"].runners) != 1 {
		t.Fatalf("ci back on: capacity %d, runners %+v", capacity, f.drivers["pve"].runners)
	}
}

func TestExecOnlyHostNeverNeedsCISurveyOrCleanup(t *testing.T) {
	f := newFixture(1)
	execOnly := f.addHost(box.Host{Name: "exec-only", State: box.HostReady, ExecOnly: true, NoAgents: true})
	normal := f.drivers["pve"]
	f.scale(1)
	if execOnly.listCalls != 0 || len(normal.runners) != 1 {
		t.Errorf("scale surveyed exec-only %d times; normal host runners = %v", execOnly.listCalls, normal.runners)
	}

	f.store.repos = nil
	f.tick(t)
	if execOnly.listCalls != 0 || !normal.reclaimed || len(normal.runners) != 0 {
		t.Errorf("cleanup surveyed exec-only %d times; normal host reclaimed = %v, runners = %v", execOnly.listCalls, normal.reclaimed, normal.runners)
	}
	f.tick(t) // reclaim the build folder the removed runner held
	calls := normal.listCalls
	f.tick(t)
	if execOnly.listCalls != 0 || normal.listCalls != calls {
		t.Errorf("clean pool surveyed again: exec-only = %d, normal = %d -> %d", execOnly.listCalls, calls, normal.listCalls)
	}
}

// Turning ci off keeps a working runner: it finishes its job, the pool counts it, and nothing new starts beside it.
func TestCIOffLetsRunningJobsFinish(t *testing.T) {
	f := newFixture(3)
	defer f.stop()
	f.scale(1)
	d := f.drivers["pve"]
	f.store.hosts[0].CI = false
	if capacity := f.scale(3); capacity != 1 || len(d.runners) != 1 || len(f.sets.names) != 1 {
		t.Fatalf("capacity %d, runners %+v, registered %v", capacity, d.runners, f.sets.names)
	}
	f.tick(t)
	if len(d.runners) != 1 || len(d.removed) != 0 || len(f.api.deleted) != 0 || d.egress != EgressCurrent {
		t.Fatalf("a tick removed the working runner or its proxy: runners %+v, removed %v, deleted %v", d.runners, d.removed, f.api.deleted)
	}
	d.runners = nil // its job ended
	f.tick(t)
	if d.egress != EgressAbsent {
		t.Fatal("a host with ci off kept its proxy after its last runner")
	}
	calls := d.listCalls
	f.tick(t)
	f.scale(1)
	if d.listCalls != calls {
		t.Fatalf("clean ci-off host was surveyed again: %d -> %d", calls, d.listCalls)
	}
}

// A CI host keeps sessions off with agents off, and its room list is for sessions too: the pool still starts its runners.
// With both switches off it starts none.
func TestAgentsOffStillServesCIAndBothOffServesNothing(t *testing.T) {
	f := newFixture(1)
	f.store.hosts[0].NoAgents = true
	f.store.hosts[0].Rooms = []contract.RoomID{"elsewhere"}
	if capacity := f.scale(1); capacity != 1 || len(f.drivers["pve"].runners) != 1 {
		t.Fatalf("agents off, ci on: capacity %d, runners %+v", capacity, f.drivers["pve"].runners)
	}
	g := newFixture(1)
	g.store.hosts[0].NoAgents, g.store.hosts[0].CI = true, false
	if capacity := g.scale(1); capacity != 0 || len(g.drivers["pve"].runners) != 0 {
		t.Fatalf("both off: capacity %d, runners %+v", capacity, g.drivers["pve"].runners)
	}
}

// A session box waiting for CPU or memory comes before a runner: no runner starts on a host that box would take once its
// runners were gone, so a freed slot goes to the box. A box that fits nowhere, that its rule keeps off the host, that other
// boxes keep out, or that waits for something else, holds nobody back.
func TestARunnerSkipsAHostWhereASessionBoxWaitsForRoom(t *testing.T) {
	small, _ := box.Size(contract.BoxSizeSmall)
	huge := contract.BoxSize{Name: contract.BoxSizeXLarge, CPUs: 1000, MemBytes: small.MemBytes}
	waiting := func(reason box.PendingReason, host contract.HostName, size contract.BoxSize, only ...string) store.LifecycleBox {
		image := ""
		if host != "" {
			image = "img"
		}
		return store.LifecycleBox{Box: box.Box{ID: "b", Room: "r2", Host: host, Image: image, Size: size, State: contract.BoxPending, Reason: string(reason)}, Want: store.WantRun, Only: only}
	}
	// fl-rea, 2026-12-10: a paused room's box sat pending on ovh-rise5, which the reconciler never places, and kept every runner
	// off the host. Only a box the reconciler would place now holds runners back.
	paused := waiting(box.PendingMemory, "pve", small)
	paused.Paused = true
	stopping := waiting(box.PendingCPU, "", small)
	stopping.Want = store.WantStop
	later := waiting(box.PendingCPU, "", small)
	later.DueAt = time.Now().Add(time.Hour)
	retried := waiting(box.PendingCPU, "", small)
	retried.RetryHost = "pve"
	full := store.LifecycleBox{Box: box.Box{ID: "full", Host: "pve", Image: "img", Size: contract.BoxSize{Name: contract.BoxSizeAgent, CPUs: 240, MemBytes: small.MemBytes}, State: contract.BoxReady}}
	// arch is busier, so a runner prefers pve unless pve is skipped.
	busyArch := store.LifecycleBox{Box: box.Box{ID: "busy", Host: "arch", Image: "img", Size: contract.BoxSize{Name: contract.BoxSizeAgent, CPUs: 248, MemBytes: small.MemBytes}, State: contract.BoxReady}}
	for _, tc := range []struct {
		name  string
		boxes []store.LifecycleBox
		onPVE int // runners on pve; the rest go to arch
	}{
		{"cpu, not yet placed", []store.LifecycleBox{waiting(box.PendingCPU, "", small)}, 0},
		{"memory, on its host", []store.LifecycleBox{waiting(box.PendingMemory, "pve", small)}, 0},
		{"disk", []store.LifecycleBox{waiting(box.PendingDisk, "", small)}, 1},
		{"too big for any host", []store.LifecycleBox{waiting(box.PendingCPU, "", huge)}, 1},
		{"its room is paused", []store.LifecycleBox{paused}, 1},
		{"it wants to stop", []store.LifecycleBox{stopping}, 1},
		{"it is due later", []store.LifecycleBox{later}, 1},
		{"its one retry excludes the host", []store.LifecycleBox{retried}, 1},
		{"its rule names another host", []store.LifecycleBox{waiting(box.PendingCPU, "", small, "elsewhere")}, 1},
		{"other boxes keep it out", []store.LifecycleBox{full, busyArch, waiting(box.PendingCPU, "", contract.BoxSize{Name: contract.BoxSizeLarge, CPUs: 20, MemBytes: small.MemBytes})}, 1},
	} {
		f := newFixture(0)
		arch := f.addHost(readyHost("arch", 32*box.GiB))
		f.store.hosts[1].CPUs = 32                              // a runner leaves pve the larger share of its cores idle, so pve wins unless it is skipped
		f.store.hosts[1].Rooms = []contract.RoomID{"elsewhere"} // the waiting box cannot go to arch
		f.store.boxes = tc.boxes
		f.scale(1)
		if got := len(f.drivers["pve"].runners); got != tc.onPVE || len(arch.runners) != 1-tc.onPVE {
			t.Errorf("%s: pve %d, arch %d", tc.name, got, len(arch.runners))
		}
	}
}

// Idle runner slots keep their build folders until a session box waits for disk; a runner that waits does not count.
func TestABoxWaitingForDiskReclaimsIdleBuildFolders(t *testing.T) {
	small, _ := box.Size(contract.BoxSizeSmall)
	for image, want := range map[string]bool{"": true, box.RunnerImage: false} {
		f := newFixture(0)
		f.scale(1)
		if f.drivers["pve"].reclaimed {
			t.Fatal("reclaimed with nothing waiting")
		}
		f.store.boxes = []store.LifecycleBox{{Box: box.Box{ID: "b", Room: "r2", Image: image, Size: small, State: contract.BoxPending, Reason: string(box.PendingDisk)}}}
		f.scale(1)
		if f.drivers["pve"].reclaimed != want {
			t.Errorf("image %q: reclaimed %v", image, !want)
		}
	}
	// The last pass after every repository turned CI off reclaims too: no later pass surveys.
	f := newFixture(0)
	f.scale(1)
	f.store.repos = nil
	f.tick(t)
	if !f.drivers["pve"].reclaimed || len(f.drivers["pve"].runners) != 0 {
		t.Fatal("CI off: nothing reclaimed, or the runner stayed")
	}
	// That pass found the runner it removed, whose folder was still held, so the next one surveys again.
	f.drivers["pve"].reclaimed = false
	f.tick(t)
	if !f.drivers["pve"].reclaimed {
		t.Fatal("CI off: no pass after the runner left")
	}
	f.drivers["pve"].reclaimed = false
	f.tick(t)
	if f.drivers["pve"].reclaimed {
		t.Fatal("CI off: still surveying a clean host")
	}
}

func TestTurningOffLastRepoReclaimsCachesWhenAnOfflineHostReturns(t *testing.T) {
	f := newFixture(0)
	offline := readyHost("offline", 32*box.GiB)
	offline.State = box.HostUnreachable
	returning := f.addHost(offline)
	f.store.repos = nil
	f.tick(t)
	if returning.reclaimed || !f.drivers["pve"].reclaimed {
		t.Fatal("only the ready host should have been cleaned")
	}
	f.drivers["pve"].reclaimed = false
	f.tick(t)
	if f.drivers["pve"].reclaimed {
		t.Fatal("a host that stays offline should not trigger another survey")
	}
	f.store.hosts[1].State = box.HostReady
	f.tick(t)
	if !returning.reclaimed {
		t.Fatal("the returning host's idle caches were not reclaimed")
	}
}

// A pending service comes before a runner as a pending box does, on the hosts it could take: its declared host and its room's rule
// narrow them, so a service that cannot go to a host holds no runner back there.
func TestARunnerSkipsAHostWhereAServiceWaitsForRoom(t *testing.T) {
	waiting := func(host contract.HostName, only ...string) store.ServiceRow {
		parts, err := contract.ServiceSpec{Name: "svc", Image: "ghcr.io/o/r@sha256:" + strings.Repeat("a", 64), CPUs: 1, Host: host}.Parse()
		if err != nil {
			t.Fatal(err)
		}
		return store.ServiceRow{Service: contract.Service{ID: "svc_1", Room: "r2", Spec: parts.Spec, State: contract.ServicePending, Reason: contract.ServiceNoCPU}, Parts: parts, Only: only}
	}
	for _, tc := range []struct {
		name    string
		service store.ServiceRow
		onPVE   int
	}{
		{"any host", waiting(""), 0},
		{"declared host is pve", waiting("pve"), 0},
		{"declared host is arch, which its room cannot use", waiting("arch"), 1},
		{"its rule names another host", waiting("", "elsewhere"), 1},
	} {
		f := newFixture(0)
		arch := f.addHost(readyHost("arch", 32*box.GiB))
		f.store.hosts[1].CPUs = 32 // pve wins unless it is skipped
		f.store.hosts[1].Rooms = []contract.RoomID{"elsewhere"}
		f.store.services = []store.ServiceRow{tc.service}
		notEngine := false
		for i := range f.store.hosts {
			f.store.hosts[i].EngineHost = &notEngine
		}
		f.scale(1)
		if got := len(f.drivers["pve"].runners); got != tc.onPVE || len(arch.runners) != 1-tc.onPVE {
			t.Errorf("%s: pve %d, arch %d", tc.name, got, len(arch.runners))
		}
	}
}
