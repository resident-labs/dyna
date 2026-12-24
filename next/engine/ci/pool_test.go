package ci

import (
	"bytes"
	"context"
	"errors"
	"log"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

const repo contract.RepoName = "owner/repo"

const large = contract.BoxSizeLarge

type fakeStore struct {
	admission sync.Mutex
	repos     []store.CIRepo
	hosts     []box.Host
	boxes     []store.LifecycleBox
	pools     []store.Pool
	services  []store.ServiceRow
}

func (s *fakeStore) CheckRunnerPlacement(context.Context, contract.HostName) (bool, error) {
	return true, nil
}

func (s *fakeStore) LockAdmission() func() {
	s.admission.Lock()
	return s.admission.Unlock
}

func (s *fakeStore) Services(context.Context, contract.RoomID) ([]store.ServiceRow, error) {
	return s.services, nil
}

func (s *fakeStore) CIRepos(context.Context) ([]store.CIRepo, error) { return s.repos, nil }
func (s *fakeStore) Hosts(context.Context) ([]box.Host, error)       { return s.hosts, nil }
func (s *fakeStore) LifecycleBoxes(context.Context) ([]store.LifecycleBox, error) {
	return s.boxes, nil
}
func (s *fakeStore) Pools(context.Context) ([]store.Pool, error) { return s.pools, nil }

type fakeDriver struct {
	runners       []box.Runner
	egress        EgressState
	egressEnsured int
	egressRemoved int
	builds        int
	specs         []box.RunnerSpec
	removed       []string
	startErr      error
	listErr       error
	listCtx       context.Context
	listCalls     int
	hangList      bool
	onList        func(context.Context)
	reclaimed     bool
	gate          chan struct{} // when set, a build waits for it to close
	buildMu       sync.Mutex    // a build-ahead runs beside placement
	onEgress      func()        // runs when the proxy is started, which a sweep does
	layerBuilds   []string      // the id of each room layer built here
	failLayer     error         // when set, building a room layer fails with it
	hangLayer     bool          // when set, building a room layer waits for its context
	failShared    error         // when set, building the shared image fails with it
	pruned        [][]contract.RoomID
}

func (d *fakeDriver) BuildRunnerImage(ctx context.Context, layer *box.RunnerLayer) (string, error) {
	if d.gate != nil {
		select {
		case <-d.gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	d.buildMu.Lock()
	defer d.buildMu.Unlock()
	d.builds++
	if layer == nil && d.failShared != nil {
		return "", d.failShared
	}
	if layer != nil && d.hangLayer {
		d.layerBuilds = append(d.layerBuilds, layer.ID)
		d.buildMu.Unlock()
		<-ctx.Done()
		d.buildMu.Lock()
		return "", ctx.Err()
	}
	if layer != nil {
		d.layerBuilds = append(d.layerBuilds, layer.ID)
		if d.failLayer != nil {
			return "", d.failLayer
		}
		return "layer-" + layer.ID, nil
	}
	return "image", nil
}
func (d *fakeDriver) PruneRunnerLayers(_ context.Context, keep []contract.RoomID) error {
	d.pruned = append(d.pruned, keep)
	return nil
}
func (d *fakeDriver) EnsureEgress(context.Context, string) error {
	if d.onEgress != nil {
		d.onEgress()
	}
	d.egressEnsured++
	d.egress = EgressCurrent
	return nil
}
func (d *fakeDriver) RemoveEgress(context.Context) error {
	d.egressRemoved++
	d.egress = EgressAbsent
	return nil
}
func (d *fakeDriver) StartRunner(_ context.Context, s box.RunnerSpec) error {
	d.specs = append(d.specs, s)
	if d.startErr != nil {
		return d.startErr
	}
	d.runners = append(d.runners, box.Runner{Name: s.Name, Repo: s.Repo, ID: s.ID, Slot: s.Slot, Size: s.Size, Running: true})
	return nil
}
func (d *fakeDriver) ListRunners(ctx context.Context, reclaim bool, _ []contract.RepoName) ([]box.Runner, EgressState, error) {
	d.listCtx, d.reclaimed = ctx, reclaim
	d.listCalls++
	if d.onList != nil {
		d.onList(ctx)
	}
	if d.hangList {
		<-ctx.Done()
		return nil, EgressAbsent, ctx.Err()
	}
	return slices.Clone(d.runners), d.egress, d.listErr
}
func (d *fakeDriver) RemoveRunner(_ context.Context, name string) error {
	d.removed = append(d.removed, name)
	d.runners = slices.DeleteFunc(d.runners, func(r box.Runner) bool { return r.Name == name })
	return nil
}

type fakeAPI struct {
	deleted []int64
	listed  int
	leases  []time.Time
	list    []Registration
}

func (a *fakeAPI) DeleteRunner(_ context.Context, _ contract.RepoName, id int64) error {
	a.deleted = append(a.deleted, id)
	return nil
}
func (a *fakeAPI) ListRunners(context.Context, contract.RepoName) ([]Registration, error) {
	a.listed++
	return a.list, nil
}
func (a *fakeAPI) RenewLease(_ context.Context, _ contract.RepoName, until time.Time) error {
	a.leases = append(a.leases, until)
	return nil
}

type fakeSets struct {
	mu        sync.Mutex
	next      int64
	names     []string // runners registered
	sets      []string // the scale set of each
	jitErr    error
	listening map[string]int // starts of each repository's set, as "repo set"
	listenErr error
	deleted   []string
}

func (s *fakeSets) Listen(ctx context.Context, repo contract.RepoName, set string, _ Scale) error {
	s.mu.Lock()
	if s.listening == nil {
		s.listening = make(map[string]int)
	}
	s.listening[string(repo)+" "+set]++
	err := s.listenErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}
func (s *fakeSets) JIT(_ context.Context, _ contract.RepoName, set, name string) (int64, string, error) {
	if s.jitErr != nil {
		return 0, "", s.jitErr
	}
	s.next++
	s.names = append(s.names, name)
	s.sets = append(s.sets, set)
	return s.next, "jit-secret", nil
}
func (s *fakeSets) Delete(_ context.Context, repo contract.RepoName, set string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleted = append(s.deleted, string(repo)+" "+set)
	return nil
}

type fixture struct {
	pool    *Pool
	store   *fakeStore
	drivers map[contract.HostName]*fakeDriver
	api     *fakeAPI
	sets    *fakeSets
	now     time.Time
	kicks   int
	group   sync.WaitGroup
}

func readyHost(name contract.HostName, memory int64) box.Host {
	return box.Host{Name: name, State: box.HostReady, CI: true, CIScale: 1, CPUs: 64, MemBytes: memory, DiskBytes: 100 * box.GiB, DiskFloor: 20 * box.GiB, CheckedAt: time.Unix(1, 0)}
}

// newFixture turns the repository on with max as its bound, beside one host with ci on.
func newFixture(max int) *fixture {
	f := &fixture{api: &fakeAPI{}, sets: &fakeSets{}, now: time.Unix(1_000_000, 0), drivers: map[contract.HostName]*fakeDriver{"pve": {}}}
	f.store = &fakeStore{repos: []store.CIRepo{{Repo: repo, Max: max, Room: "room"}}, hosts: []box.Host{readyHost("pve", 64*box.GiB)}}
	f.pool = &Pool{Store: f.store, GitHub: f.api, Sets: f.sets, Now: func() time.Time { return f.now }, Kick: func() { f.kicks++ },
		Hosts: func(_ context.Context, name contract.HostName) (Driver, error) { return f.drivers[name], nil }}
	return f
}

func (f *fixture) addHost(host box.Host) *fakeDriver {
	f.drivers[host.Name] = &fakeDriver{}
	f.store.hosts = append(f.store.hosts, host)
	return f.drivers[host.Name]
}

func (f *fixture) scaleSize(size contract.BoxSizeName, assigned int) int {
	return f.pool.scale(context.Background(), scaleSet{repo, size}, assigned)
}

func (f *fixture) scale(assigned int) int { return f.scaleSize(large, assigned) }

func (f *fixture) tick(t *testing.T) {
	t.Helper()
	f.tickNoWait(t)
	// A build-ahead is done before the test goes on, so placement sees the image as it would a poll later.
	for {
		f.pool.mu.Lock()
		busy := len(f.pool.building) > 0
		f.pool.mu.Unlock()
		if !busy {
			return
		}
		runtime.Gosched()
	}
}

func (f *fixture) tickNoWait(t *testing.T) {
	t.Helper()
	if err := f.pool.Tick(context.Background(), &f.group); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) stop() {
	for _, l := range f.pool.listeners {
		l.cancel()
	}
	f.group.Wait()
}

func TestRunnersFollowAssignedJobsUpToTheBound(t *testing.T) {
	f := newFixture(2)
	if capacity := f.scale(0); capacity != 2 || len(f.sets.names) != 0 {
		t.Fatalf("idle pool: capacity %d, registered %v", capacity, f.sets.names)
	}
	f.scale(1)
	if len(f.drivers["pve"].runners) != 1 || f.drivers["pve"].egress != EgressCurrent || f.drivers["pve"].builds != 1 {
		t.Fatalf("one job: %+v", f.drivers["pve"])
	}
	spec := f.drivers["pve"].specs[0]
	if spec.Config != "jit-secret" || spec.Repo != repo || spec.Size.Name != large || !strings.HasPrefix(spec.Name, "dyna-ci-pve-") {
		t.Fatalf("spec %+v", spec)
	}
	f.scale(1)
	if len(f.sets.names) != 1 {
		t.Fatalf("the same job started %d runners", len(f.sets.names))
	}
	f.scale(5)
	if len(f.drivers["pve"].runners) != 2 || f.drivers["pve"].builds != 1 {
		t.Fatalf("bound: %d runners, %d builds", len(f.drivers["pve"].runners), f.drivers["pve"].builds)
	}
}

// With no bound, admission alone decides: a 64-CPU host takes twice its CPUs of runners, sixteen large ones.
func TestWithoutABoundAdmissionDecides(t *testing.T) {
	f := newFixture(0)
	f.store.hosts[0].MemBytes = 256 * box.GiB // Leave memory ample so CPU sets the bound.
	if capacity := f.scale(20); capacity != 16 || len(f.drivers["pve"].runners) != 16 {
		t.Fatalf("capacity %d, runners %d", capacity, len(f.drivers["pve"].runners))
	}
}

func TestFinishedRunnerLeavesAndTheNextJobGetsANewOne(t *testing.T) {
	f := newFixture(1)
	f.scale(1)
	f.drivers["pve"].runners = nil // --rm destroyed it when its job ended
	f.scale(0)
	if len(f.sets.names) != 1 {
		t.Fatalf("started a runner with no job: %v", f.sets.names)
	}
	f.scale(1)
	if len(f.sets.names) != 2 {
		t.Fatalf("registered %d", len(f.sets.names))
	}
}

func TestAdmissionSpillsToTheNextHostWhenOneIsFull(t *testing.T) {
	f := newFixture(0)
	f.store.hosts[0].CPUs = 4 // equal CPU headroom, so the first runner takes the smaller name
	big := readyHost("big", 128*box.GiB)
	big.CPUs = 4 // one large runner
	f.addHost(big)
	f.scale(1)
	if len(f.drivers["big"].runners) != 1 || len(f.drivers["pve"].runners) != 0 {
		t.Fatalf("big %d, pve %d", len(f.drivers["big"].runners), len(f.drivers["pve"].runners))
	}
	f.scale(2)
	if len(f.drivers["pve"].runners) != 1 {
		t.Fatal("the second job did not spill to the other host")
	}
}

func TestATickRestoresTheProxyARunningJobNeeds(t *testing.T) {
	f := newFixture(1)
	defer f.stop()
	f.scale(1)
	d := f.drivers["pve"]
	d.egress = EgressStopped // stopped, or the host restarted, so the restart policy did nothing
	f.tick(t)
	if d.egress != EgressCurrent {
		t.Fatal("the running job was left with no proxy")
	}
}

func TestStaleProxyIsReplacedOnStartAndRemovedWhenIdle(t *testing.T) {
	// A stale proxy is replaced via EnsureEgress when a job starts, whereas a current proxy is reused.
	f := newFixture(2)
	defer f.stop()
	d := f.drivers["pve"]
	d.egress = EgressStale
	f.scale(1)
	if d.egress != EgressCurrent || d.egressEnsured != 1 {
		t.Fatalf("stale proxy on start: state=%v ensured=%d", d.egress, d.egressEnsured)
	}
	f.scale(2)
	if d.egressEnsured != 1 {
		t.Fatalf("current proxy was unnecessarily recreated: ensured=%d", d.egressEnsured)
	}

	// An idle host drops a stale or stopped proxy on tick so old binary mounts do not linger.
	for _, state := range []EgressState{EgressStale, EgressStopped} {
		g := newFixture(1)
		defer g.stop()
		gd := g.drivers["pve"]
		gd.egress = state
		g.tick(t)
		if gd.egress != EgressAbsent || gd.egressRemoved != 1 || gd.egressEnsured != 0 {
			t.Fatalf("idle host with state %v: got state=%v removed=%d ensured=%d", state, gd.egress, gd.egressRemoved, gd.egressEnsured)
		}
	}

	// A CI-off host with a stale proxy removes it once no runner is serving.
	h := newFixture(1)
	defer h.stop()
	h.store.hosts[0].CI = false
	hd := h.drivers["pve"]
	hd.egress = EgressStale
	h.tick(t)
	if hd.egress != EgressAbsent || hd.egressRemoved != 1 {
		t.Fatalf("ci-off host with stale proxy: state=%v removed=%d", hd.egress, hd.egressRemoved)
	}

	// A running job keeps its working stale proxy on both tick and a second job's start, then the next idle tick removes it.
	r := newFixture(2)
	defer r.stop()
	size, _ := box.Size(large)
	rd := r.drivers["pve"]
	rd.runners = []box.Runner{{Name: "dyna-ci-pve-working", Repo: repo, ID: 7, Slot: 0, Size: size, Running: true}}
	rd.egress = EgressStale
	r.tick(t)
	if rd.egress != EgressStale || rd.egressEnsured != 0 || rd.egressRemoved != 0 {
		t.Fatalf("tick disrupted a serving stale proxy: state=%v ensured=%d removed=%d", rd.egress, rd.egressEnsured, rd.egressRemoved)
	}
	r.scale(2)
	if len(rd.runners) != 2 || rd.egress != EgressStale || rd.egressEnsured != 0 {
		t.Fatalf("starting a second runner disrupted the serving stale proxy: runners=%d state=%v ensured=%d", len(rd.runners), rd.egress, rd.egressEnsured)
	}
	rd.runners = nil
	r.tick(t)
	if rd.egress != EgressAbsent || rd.egressRemoved != 1 {
		t.Fatalf("tick did not remove stale proxy after job finished: state=%v removed=%d", rd.egress, rd.egressRemoved)
	}
}

func TestAnIdleHostGetsNoProxyUntilAJobNeedsIt(t *testing.T) {
	f := newFixture(1)
	defer f.stop()
	f.tick(t)
	if d := f.drivers["pve"]; d.egress != EgressAbsent { // the image builds ahead, the proxy waits
		t.Fatal("an idle pool started a proxy")
	}
}

func TestEachRunnerGetsItsOwnSlotAndAFinishedOneFreesIt(t *testing.T) {
	f := newFixture(3)
	f.scale(3)
	d := f.drivers["pve"]
	if got := []int{d.specs[0].Slot, d.specs[1].Slot, d.specs[2].Slot}; !slices.Equal(got, []int{0, 1, 2}) {
		t.Fatalf("slots %v", got)
	}
	d.runners = slices.DeleteFunc(d.runners, func(r box.Runner) bool { return r.Slot == 1 })
	f.scale(3)
	if slot := d.specs[3].Slot; slot != 1 {
		t.Fatalf("the replacement took slot %d, want the free one", slot)
	}
}

func TestAnotherRepositorysRunnerHoldsItsSlot(t *testing.T) {
	f := newFixture(1)
	d := f.drivers["pve"]
	other := contract.RepoName("owner/other")
	medium, _ := box.Size(contract.BoxSizeMedium)
	d.runners = []box.Runner{{Name: "dyna-ci-pve-other", Repo: other, ID: 9, Slot: 0, Size: medium, Running: true}}
	f.store.repos = append(f.store.repos, store.CIRepo{Repo: other, Room: "room"})
	f.scale(1)
	if slot := d.specs[0].Slot; slot != 1 {
		t.Fatalf("took slot %d, which another repository's runner holds", slot)
	}
}

func TestAHostWithEverySlotInUseStartsNoRunner(t *testing.T) {
	f := newFixture(0)
	f.store.hosts[0].CPUs, f.store.hosts[0].MemBytes = 128, 256*box.GiB
	if capacity := f.scale(box.RunnerSlots + 1); capacity != box.RunnerSlots {
		t.Fatalf("capacity %d", capacity)
	}
	if got := len(f.drivers["pve"].runners); got != box.RunnerSlots {
		t.Fatalf("%d runners on %d slots", got, box.RunnerSlots)
	}
}

func TestBelowTheDiskFloorCapacityFallsToWhatIsRunning(t *testing.T) {
	f := newFixture(3)
	size, _ := box.Size(large)
	f.drivers["pve"].runners = []box.Runner{{Name: "dyna-ci-pve-working", Repo: repo, ID: 7, Size: size, Running: true}}
	f.store.hosts[0].DiskBytes = 20*box.GiB - 1 // the floor, less one byte
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	capacity := f.scale(3)
	log.SetOutput(previous)
	if capacity != 1 {
		t.Fatalf("capacity %d, want only the working runner", capacity)
	}
	// larp, 2026-12-10: capacity fell to 0 for disk and nothing said so.
	if !strings.Contains(logs.String(), "capacity 1 of 3: pve: disk: 19 GiB free, below its 20 GiB floor") {
		t.Fatalf("no reason logged: %q", logs.String())
	}
	if len(f.sets.names) != 0 || f.drivers["pve"].builds != 0 || len(f.drivers["pve"].removed) != 0 {
		t.Fatalf("registered %v, removed %v", f.sets.names, f.drivers["pve"].removed)
	}
	// A runner reserves no disk, so at the floor every job gets one, whatever its size's disk request.
	f.store.hosts[0].DiskBytes = 20 * box.GiB
	if capacity := f.scale(3); capacity != 3 || len(f.sets.names) != 2 {
		t.Fatalf("at the floor: capacity %d, registered %v", capacity, f.sets.names)
	}
}

func TestHostMemoryPressureStopsNewRunners(t *testing.T) {
	f := newFixture(2)
	f.pool.Memory = func(contract.HostName) int64 { return 60 * box.GiB }
	if capacity := f.scale(1); capacity != 0 || len(f.sets.names) != 0 {
		t.Fatalf("capacity %d, registered %v", capacity, f.sets.names)
	}
}

func TestSessionBoxesCountAgainstCIPlacement(t *testing.T) {
	f := newFixture(5)
	size, _ := box.Size(large)
	f.store.boxes = []store.LifecycleBox{{Box: box.Box{ID: "b", Host: "pve", State: contract.BoxReady, Image: "image", Size: contract.BoxSize{Name: size.Name, CPUs: 252, MemBytes: size.MemBytes}}}}
	f.scale(5)
	// 4 x 64 CPUs is 256, the box takes 252, and no large runner fits in the rest.
	if len(f.sets.names) != 0 {
		t.Fatalf("registered %v past the host's CPUs", f.sets.names)
	}
}

// A laptop drops off the tailnet mid-job. The pool stops seeing its runners and offers no capacity there. GitHub fails the
// job when the runner stops answering. The registration of an idle runner goes at the next reap, and that runner exits by
// itself when the host comes back (proved on a live runner).
func TestHostDroppingOutReapsItsIdleRunners(t *testing.T) {
	f := newFixture(0)
	f.store.hosts[0].DiskBytes = 0 // pve takes nothing, so both jobs go to the laptop
	laptop := f.addHost(readyHost("laptop", 256*box.GiB))
	f.scale(2)
	if len(laptop.runners) != 2 {
		t.Fatalf("laptop %d", len(laptop.runners))
	}
	idle, busy := laptop.runners[0], laptop.runners[1]
	f.tick(t)

	f.store.hosts[1].State = box.HostUnreachable
	if capacity := f.scale(0); capacity != 0 {
		t.Fatalf("capacity %d after the drop", capacity)
	}
	f.now = f.now.Add(reapEvery)
	f.api.list = []Registration{{ID: idle.ID, Name: idle.Name, Status: "offline"}, {ID: busy.ID, Name: busy.Name, Status: "offline", Busy: true}}
	f.tick(t)
	if !slices.Equal(f.api.deleted, []int64{idle.ID}) {
		t.Fatalf("deleted %v, want only the idle runner", f.api.deleted)
	}
	if len(laptop.removed) != 0 {
		t.Fatal("touched a host it cannot reach")
	}
	// The host is back. Its idle runner has exited; its busy one still runs.
	f.store.hosts[1].State = box.HostReady
	laptop.runners = laptop.runners[1:]
	if capacity := f.scale(1); capacity != 16 || len(laptop.runners) != 1 {
		t.Fatalf("capacity %d, runners %d after the return", capacity, len(laptop.runners))
	}
	f.stop()
}

func TestHostThatStopsAnsweringIsSkippedForTheOthers(t *testing.T) {
	f := newFixture(0)
	f.addHost(readyHost("laptop", 128*box.GiB)).listErr = errors.New("ssh failed")
	if f.scale(1); len(f.drivers["pve"].runners) != 1 {
		t.Fatalf("pve %d", len(f.drivers["pve"].runners))
	}
}

func TestFailedStartDeletesRegistrationAndTriesAnotherHost(t *testing.T) {
	f := newFixture(0)
	big := f.addHost(readyHost("big", 128*box.GiB))
	big.startErr = errors.New("podman failed")
	f.scale(1)
	if !slices.Equal(f.api.deleted, []int64{1}) || len(f.drivers["pve"].runners) != 1 {
		t.Fatalf("deleted %v, pve %d", f.api.deleted, len(f.drivers["pve"].runners))
	}
	f.drivers["pve"].runners = nil
	f.scale(1)
	if len(big.specs) != 1 {
		t.Fatalf("retried the failed host inside the backoff: %d", len(big.specs))
	}
	big.startErr = nil
	f.drivers["pve"].runners = nil
	f.now = f.now.Add(retryAfter)
	delete(f.pool.images, imageKey{"pve", ""}) // pve, which has its image, would take the job before big, which must build again
	f.scale(1)
	if len(big.runners) != 1 || big.builds != 2 {
		t.Fatalf("big %+v", big)
	}
}

func TestFailedJITStartsNothingAndKeepsTheListener(t *testing.T) {
	f := newFixture(1)
	f.sets.jitErr = errors.New("service unavailable")
	if capacity := f.scale(1); capacity != 1 || len(f.drivers["pve"].specs) != 0 {
		t.Fatalf("capacity %d, specs %d", capacity, len(f.drivers["pve"].specs))
	}
}

func TestEachListenerRestartsAfterFailure(t *testing.T) {
	f := newFixture(1)
	f.sets.listenErr = errors.New("session conflict")
	f.tick(t)
	f.group.Wait()
	f.sets.mu.Lock()
	f.sets.listenErr = nil
	f.sets.mu.Unlock()
	if err := f.pool.Tick(context.Background(), &f.group); err == nil || !strings.Contains(err.Error(), "session conflict") {
		t.Fatalf("error %v", err)
	}
	f.tick(t)
	f.tick(t)
	f.sets.mu.Lock()
	for _, size := range Sizes {
		if starts := f.sets.listening[string(repo)+" "+SetName(size)]; starts > 2 {
			t.Errorf("%s started %d listeners", SetName(size), starts)
		}
	}
	f.sets.mu.Unlock()
	f.stop()
}

func TestTurningOffRemovesRunnersAndEveryScaleSetThenGoesQuiet(t *testing.T) {
	f := newFixture(2)
	f.tick(t)
	f.scale(2)
	f.store.repos = nil
	f.tick(t) // cancels the listeners and removes the runners
	if len(f.drivers["pve"].runners) != 0 || !slices.Equal(f.api.deleted, []int64{1, 2}) || f.drivers["pve"].egress != EgressAbsent {
		t.Fatalf("driver %+v, deleted %v", f.drivers["pve"], f.api.deleted)
	}
	f.group.Wait()
	f.tick(t) // sees the listeners finished
	slices.Sort(f.sets.deleted)
	if want := []string{"owner/repo dyna-large", "owner/repo dyna-medium", "owner/repo dyna-small", "owner/repo dyna-xlarge"}; !slices.Equal(f.sets.deleted, want) {
		t.Fatalf("scale sets deleted: %v", f.sets.deleted)
	}
	f.drivers["pve"].listErr = errors.New("a quiet pool must not touch the host")
	f.tick(t)
}

func TestAListenerThatFailedAsItsRepositoryLeftStillDeletesTheSet(t *testing.T) {
	f := newFixture(1)
	f.sets.listenErr = errors.New("session lost")
	f.tick(t)
	f.group.Wait()
	f.store.repos = nil
	f.tick(t)
	if len(f.sets.deleted) != len(Sizes) {
		t.Fatalf("scale sets deleted: %v", f.sets.deleted)
	}
}

// A host that hangs inside Tick would hold the lock, and with it --off.
func TestTickGivesUpOnAHostThatHangs(t *testing.T) {
	f := newFixture(1)
	f.tick(t)
	defer f.stop()
	if _, bounded := f.drivers["pve"].listCtx.Deadline(); !bounded {
		t.Fatal("a tick has no time limit")
	}
}

// One hung host cannot stall the pool: surveys run concurrently under SurveyLimit, so Tick renews the lease and scale places
// runners on healthy hosts within a short bound.
func TestHungHostDoesNotStallLeaseOrScaling(t *testing.T) {
	f := newFixture(2)
	defer f.stop()
	f.pool.SurveyLimit = 50 * time.Millisecond
	rendezvous := make(chan struct{})
	overlapped := make(chan struct{}, 1)
	hung1 := f.addHost(readyHost("hung1", 64*box.GiB))
	hung1.hangList = true
	hung1.onList = func(ctx context.Context) {
		select {
		case rendezvous <- struct{}{}:
			overlapped <- struct{}{}
		case <-ctx.Done():
		}
	}
	hung2 := f.addHost(readyHost("hung2", 64*box.GiB))
	hung2.hangList = true
	hung2.onList = func(ctx context.Context) {
		select {
		case <-rendezvous:
		case <-ctx.Done():
		}
	}

	tickStart := time.Now()
	err := f.pool.Tick(context.Background(), &f.group)
	tickElapsed := time.Since(tickStart)
	if err == nil || !strings.Contains(err.Error(), "hung1") || !strings.Contains(err.Error(), "hung2") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Tick error = %v, want deadline errors for hung1 and hung2", err)
	}
	if tickElapsed > 500*time.Millisecond {
		t.Fatalf("Tick took %v, want bounded by SurveyLimit", tickElapsed)
	}
	select {
	case <-overlapped:
	default:
		t.Fatal("hung1 and hung2 were not surveyed concurrently")
	}
	if len(f.api.leases) != 1 || !f.api.leases[0].Equal(f.now.Add(leaseFor)) {
		t.Fatalf("Tick did not renew lease: %v", f.api.leases)
	}
	hung1.onList, hung2.onList = nil, nil

	// Wait for pve's build-ahead before scaling.
	for {
		f.pool.mu.Lock()
		busy := len(f.pool.building) > 0
		f.pool.mu.Unlock()
		if !busy {
			break
		}
		runtime.Gosched()
	}

	scaleStart := time.Now()
	capacity := f.scale(1)
	scaleElapsed := time.Since(scaleStart)
	if scaleElapsed > 500*time.Millisecond {
		t.Fatalf("scale took %v, want bounded by SurveyLimit", scaleElapsed)
	}
	if capacity < 1 || len(f.drivers["pve"].runners) != 1 {
		t.Fatalf("scale failed on healthy host: capacity=%d, pve runners=%d", capacity, len(f.drivers["pve"].runners))
	}
}

// 2026-12-24: 24 listeners took turns looking at a host that answered in 11 seconds, so a job waited minutes for the turn of its
// own listener. Listeners that wait together share one look, also at a host that hangs, and each sees the runners the ones
// before it started.
func TestListenersThatWaitTogetherShareOneLook(t *testing.T) {
	f := newFixture(0)
	f.store.hosts[0].MemBytes = 256 * box.GiB
	f.pool.SurveyLimit = 50 * time.Millisecond
	hung := f.addHost(readyHost("hung", 64*box.GiB))
	hung.hangList = true
	pve := f.drivers["pve"]

	f.pool.mu.Lock()
	var listeners sync.WaitGroup
	for _, size := range Sizes {
		listeners.Go(func() { f.scaleSize(size, 1) })
	}
	for f.pool.asks.Load() < int64(len(Sizes)) {
		runtime.Gosched()
	}
	f.pool.mu.Unlock()
	listeners.Wait()
	if pve.listCalls != 1 || hung.listCalls != 1 {
		t.Fatalf("%d listeners looked %d times at pve and %d times at the host that hangs", len(Sizes), pve.listCalls, hung.listCalls)
	}
	slots := make(map[int]bool)
	for _, runner := range pve.runners {
		slots[runner.Slot] = true
	}
	if len(pve.runners) != len(Sizes) || len(slots) != len(Sizes) {
		t.Fatalf("runners %+v", pve.runners)
	}

	// A job that ended since is only gone in a new look, which the next poll takes.
	pve.runners = nil
	f.scale(1)
	if pve.listCalls != 2 || len(pve.runners) != 1 {
		t.Fatalf("a later poll: %d looks, runners %+v", pve.listCalls, pve.runners)
	}
}

// A listener that waited behind a tick, or behind a start with an unclear end, must not use the look from before it.
func TestAWaitingListenerLooksAgainAfterATickOrAFailedStart(t *testing.T) {
	f := newFixture(0)
	defer f.stop()
	pve := f.drivers["pve"]
	waiting := f.pool.asks.Add(1)
	f.tick(t)
	if _, err := f.pool.survey(t.Context(), true, waiting); err != nil || pve.listCalls != 2 {
		t.Fatalf("after a tick: %d looks, %v", pve.listCalls, err)
	}
	waiting = f.pool.asks.Add(1)
	pve.startErr = errors.New("connection lost")
	f.scale(1)
	if _, err := f.pool.survey(t.Context(), true, waiting); err != nil || pve.listCalls != 4 {
		t.Fatalf("after a failed start: %d looks, %v", pve.listCalls, err)
	}
}

func TestTurningOffWhileAHostIsDownKeepsLooking(t *testing.T) {
	f := newFixture(1)
	f.scale(1)
	f.store.repos = nil
	f.drivers["pve"].listErr = errors.New("ssh failed")
	if err := f.pool.Tick(context.Background(), &f.group); err == nil {
		t.Fatal("want the host failure")
	}
	f.drivers["pve"].listErr = nil
	f.tick(t)
	if len(f.drivers["pve"].runners) != 0 {
		t.Fatalf("runners %d", len(f.drivers["pve"].runners))
	}
}

func TestRestartAdoptsWorkingRunnersAndReapsTheRest(t *testing.T) {
	f := newFixture(2)
	size, _ := box.Size(large)
	f.drivers["pve"].runners = []box.Runner{{Name: "dyna-ci-pve-working", Repo: repo, ID: 7, Size: size, Running: true}, {Name: "dyna-ci-pve-dead", Repo: repo, ID: 8, Size: size}}
	f.drivers["pve"].egress = EgressCurrent
	f.api.list = []Registration{
		{ID: 7, Name: "dyna-ci-pve-working", Status: "offline"},
		{ID: 8, Name: "dyna-ci-pve-dead", Status: "offline"},
		{ID: 9, Name: "dyna-ci-pve-busy", Status: "offline", Busy: true},
		{ID: 10, Name: "dyna-ci-pve-online", Status: "online"},
		{ID: 11, Name: "someone-elses-runner", Status: "offline"},
	}
	f.tick(t)
	if !slices.Equal(f.drivers["pve"].removed, []string{"dyna-ci-pve-dead"}) {
		t.Fatalf("removed %v", f.drivers["pve"].removed)
	}
	if !slices.Equal(f.api.deleted, []int64{8}) {
		t.Fatalf("deleted registrations %v, want only the dead runner's", f.api.deleted)
	}
	f.scale(2)
	if len(f.sets.names) != 1 {
		t.Fatalf("registered %d, want one beside the adopted runner", len(f.sets.names))
	}
	f.stop()
}

func TestReapRunsHourly(t *testing.T) {
	f := newFixture(1)
	f.tick(t)
	f.now = f.now.Add(59 * time.Minute)
	f.tick(t)
	if f.api.listed != 1 {
		t.Fatalf("listed %d times within the hour", f.api.listed)
	}
	f.now = f.now.Add(2 * time.Minute)
	f.tick(t)
	if f.api.listed != 2 {
		t.Fatalf("listed %d times after the hour", f.api.listed)
	}
	f.stop()
}

func TestLeaseRenewsEveryFiveMinutesWhileAHostIsPooled(t *testing.T) {
	f := newFixture(1)
	f.tick(t)
	if len(f.api.leases) != 1 || !f.api.leases[0].Equal(f.now.Add(leaseFor)) {
		t.Fatalf("leases %v", f.api.leases)
	}
	f.now = f.now.Add(leaseEvery - time.Second)
	f.tick(t)
	if len(f.api.leases) != 1 {
		t.Fatalf("renewed early: %v", f.api.leases)
	}
	f.now = f.now.Add(time.Second)
	f.tick(t)
	if len(f.api.leases) != 2 {
		t.Fatalf("leases %v", f.api.leases)
	}
	f.stop()
}

func TestLeaseRenewsOnTheFirstPassAfterARestart(t *testing.T) {
	f := newFixture(1)
	f.tick(t)
	f.stop()
	// A new engine knows nothing of the last write and has seen no poll.
	f.pool = &Pool{Store: f.store, GitHub: f.api, Sets: f.sets, Now: f.pool.Now, Hosts: f.pool.Hosts}
	f.now = f.now.Add(time.Minute)
	f.tick(t)
	if len(f.api.leases) != 2 || !f.api.leases[1].Equal(f.now.Add(leaseFor)) {
		t.Fatalf("leases %v", f.api.leases)
	}
	f.stop()
}

func TestLeaseRenewsWithEverySlotBusy(t *testing.T) {
	f := newFixture(1)
	// The bound is spent by a runner of another size, so this set's capacity is 0 though the pool is alive.
	small, _ := box.Size(contract.BoxSizeSmall)
	f.drivers["pve"].runners = []box.Runner{{Name: "dyna-ci-pve-1", Repo: repo, ID: 100, Slot: 0, Size: small, Running: true}}
	f.drivers["pve"].egress = EgressCurrent
	if capacity := f.scale(1); capacity != 0 {
		t.Fatalf("pool not saturated: capacity %d", capacity)
	}
	f.tick(t)
	f.now = f.now.Add(10 * time.Minute)
	f.scale(1)
	f.tick(t)
	if len(f.api.leases) != 2 {
		t.Fatalf("a full pool let its lease lapse: %v", f.api.leases)
	}
	f.stop()
}

func TestLeaseHoldsForAHostWithoutRoomButNotWithoutAHost(t *testing.T) {
	f := newFixture(1)
	// Below its disk floor the host takes no runner, and is still the pool.
	f.store.hosts[0].DiskBytes = 0
	f.tick(t)
	if len(f.api.leases) != 1 {
		t.Fatalf("leases %v", f.api.leases)
	}
	f.now = f.now.Add(leaseEvery)
	f.store.hosts[0].CI = false
	f.tick(t)
	if len(f.api.leases) != 1 {
		t.Fatalf("a host with ci off kept the lease: %v", f.api.leases)
	}
	f.store.hosts[0].CI = true
	f.drivers["pve"].listErr = errors.New("unreachable")
	f.pool.Tick(context.Background(), &f.group)
	if len(f.api.leases) != 1 {
		t.Fatalf("a host that did not answer kept the lease: %v", f.api.leases)
	}
	f.drivers["pve"].listErr = nil
	f.store.repos[0].Only = []string{"other"}
	f.tick(t)
	if len(f.api.leases) != 1 {
		t.Fatalf("a host the rule excludes kept the lease: %v", f.api.leases)
	}
	f.store.repos[0].Only = nil
	f.tick(t)
	if len(f.api.leases) != 2 {
		t.Fatalf("leases %v", f.api.leases)
	}
	f.stop()
}

func TestLeaseNeedsAListenerThatHasNotFailed(t *testing.T) {
	f := newFixture(1)
	f.tick(t)
	if len(f.api.leases) != 1 {
		t.Fatalf("leases %v", f.api.leases)
	}
	// Every listener ends and its replacement fails before any poll, as with a revoked token: the host still answers.
	f.stop()
	f.sets.listenErr = errors.New("unauthorized")
	f.now = f.now.Add(leaseEvery)
	f.pool.Tick(context.Background(), &f.group)
	f.group.Wait()
	f.now = f.now.Add(leaseEvery)
	f.pool.Tick(context.Background(), &f.group)
	f.group.Wait()
	if len(f.api.leases) != 1 {
		t.Fatalf("a pool nothing polls kept its lease: %v", f.api.leases)
	}
	// Once the listener polls again the lease returns.
	f.sets.listenErr = nil
	f.pool.Tick(context.Background(), &f.group)
	f.scale(0)
	f.now = f.now.Add(leaseEvery)
	f.tick(t)
	if len(f.api.leases) != 2 {
		t.Fatalf("leases %v", f.api.leases)
	}
	f.stop()
}

func TestLeaseIsWrittenBeforeTheSweep(t *testing.T) {
	smallSize, _ := box.Size(contract.BoxSizeSmall)
	f := newFixture(1)
	// A runner without its proxy makes the sweep start it, which on a slow host takes long.
	f.drivers["pve"].runners = []box.Runner{{Name: "dyna-ci-pve-1", Repo: repo, ID: 100, Slot: 0, Size: smallSize, Running: true}}
	var leasesAtSweep = -1
	f.drivers["pve"].onEgress = func() { leasesAtSweep = len(f.api.leases) }
	f.tick(t)
	if leasesAtSweep != 1 {
		t.Fatalf("the lease was written after the sweep: %d leases when it began", leasesAtSweep)
	}
	f.stop()
}

func TestNoHostsMeansNoLease(t *testing.T) {
	f := newFixture(1)
	f.store.hosts = nil
	f.tick(t)
	if len(f.api.leases) != 0 {
		t.Fatalf("leases %v", f.api.leases)
	}
	f.stop()
}

func TestLeaseFollowsTheRulesNamingOfAPool(t *testing.T) {
	f := newFixture(1)
	f.store.hosts[0].Pool = "burst"
	f.store.repos[0].Only = []string{"other"}
	f.tick(t)
	if len(f.api.leases) != 0 {
		t.Fatalf("a rule naming another pool kept the lease: %v", f.api.leases)
	}
	f.store.repos[0].Only = []string{"burst"}
	f.tick(t)
	if len(f.api.leases) != 1 {
		t.Fatalf("leases %v", f.api.leases)
	}
	f.stop()
}

func TestRunnerClaimOnHealthyEngineHost(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AddHost(ctx, box.Host{Name: "one", SSH: "user@one", CPUs: 64, MemBytes: 128 * box.GiB, DiskBytes: 100 * box.GiB, State: box.HostReady, CI: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEngineHost(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	p := &Pool{Store: st, Health: func(contract.HostName) contract.HostHealth { return contract.HostHealthy }}
	size, _ := box.Size(large)
	runner := runnerBox("runner", "one", size)
	if err := p.claim(ctx, runner, ""); err != nil {
		t.Fatalf("engine host claim: %v", err)
	}
}
