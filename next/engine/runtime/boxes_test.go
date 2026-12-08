package runtime

import (
	"context"
	"fmt"
	"github.com/resident-labs/dyna/engine/store"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/fakehost"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
)

type pendingStore struct{ boxStore }

func (pendingStore) Box(_ context.Context, id contract.BoxID) (box.Box, error) {
	return box.Box{ID: id, State: contract.BoxPending}, nil
}

func TestRemoveUnplacedBox(t *testing.T) {
	b := &Boxes{Store: pendingStore{}}
	if err := b.Remove(context.Background(), "box_1"); err != nil {
		t.Fatal(err)
	}
}

type missingContainerRunner struct{ stopSeen bool }

func (r *missingContainerRunner) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	for _, arg := range args {
		if arg == "-O" || arg == "-M" {
			return nil, nil
		}
	}
	command := strings.ReplaceAll(args[len(args)-1], `'\''`, `'`)
	if strings.HasSuffix(command, "'read'") {
		return []byte("0\nDYNA-END 00000000000000000002 000\n"), nil
	}
	status := 0
	if strings.Contains(command, "'podman' '--cgroup-manager=systemd' 'stop'") {
		r.stopSeen = true
		if !strings.Contains(command, "'--ignore'") {
			status = 125
		}
	}
	// The whole-command body tolerates Podman's missing-workspace status 1
	// and still executes stack prune. Simulate its resulting success, not the
	// inner Podman exit as if it were the enclosing script's status.
	if strings.Contains(command, "'volume' 'rm'") && !strings.Contains(command, "status=$?") {
		status = 1
	}
	return []byte(fmt.Sprintf("DYNA-END %020d %03d\n", 0, status)), nil
}

func TestRemoveHostBoxWithMissingContainer(t *testing.T) {
	runner := &missingContainerRunner{}
	host, err := podman.New("user@host", t.TempDir(), "host", runner, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	record := box.Box{ID: "box_1", Slice: "dyna-test.slice"}
	forward := box.Forward{Box: record.ID, HostPath: "/host/sock/box_1/engine.sock", EnginePath: "/runtime/boxes/box_1.sock"}
	if err := removeHostBox(context.Background(), host, record, forward, true); err != nil {
		t.Fatal(err)
	}
	if !runner.stopSeen {
		t.Fatal("cleanup did not stop the container")
	}
}

func TestRemoveHostBoxCleansPartialCreation(t *testing.T) {
	for _, stage := range []string{"before slice", "after slice", "after forward", "after container"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			host := fakehost.New()
			record := box.Box{ID: "box_1", Slice: "dyna-test.slice"}
			forward := box.Forward{Box: record.ID, HostPath: "/host/sock/box_1/engine.sock", EnginePath: "/runtime/boxes/box_1.sock"}
			if stage != "before slice" {
				if err := host.EnsureSlice(ctx, box.Slice{Name: record.Slice}); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "after forward" || stage == "after container" {
				if err := host.AddForward(ctx, forward); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "after container" {
				if err := host.CreateContainer(ctx, box.ContainerSpec{Box: record.ID}); err != nil {
					t.Fatal(err)
				}
			}
			if err := removeHostBox(ctx, host, record, forward, true); err != nil {
				t.Fatal(err)
			}
			if len(host.Slices) != 0 || len(host.Forwards) != 0 || len(host.Containers) != 0 || len(host.Volumes) != 0 {
				t.Fatalf("resources remain: %+v", host)
			}
		})
	}
}

func TestControlPlaneParsers(t *testing.T) {
	b := &Boxes{}
	b.cpuCores("cpu 100 0 100 800 0 0 0 0", 8)
	cpu := b.cpuCores("cpu 200 0 200 1000 0 0 0 0", 8)
	total, used := memory("MemTotal: 8388608 kB\nMemAvailable: 2097152 kB\n")
	if cpu != 4 || total != 8388608*1024 || used != 6291456*1024 {
		t.Fatalf("cpu %v memory %d/%d", cpu, used, total)
	}
}

func TestRecordHostLoad(t *testing.T) {
	b := &Boxes{Store: listStore{}}
	start := time.Now().Truncate(time.Minute)
	b.record("host", true, podman.Load{CPUUsed: 1, MemUsed: 10, DiskBytes: 100, DiskUsed: 20}, start)
	b.record("host", true, podman.Load{CPUUsed: 3, MemUsed: 20, DiskBytes: 100, DiskUsed: 30}, start.Add(10*time.Second))
	b.record("host", true, podman.Load{CPUUsed: 4, MemUsed: 40, DiskBytes: 100, DiskUsed: 50}, start.Add(70*time.Second))
	b.record("host", false, podman.Load{}, start.Add(80*time.Second))
	hosts := []contract.HostSummary{{Name: "host"}}
	if err := b.HostLoad(context.Background(), hosts); err != nil {
		t.Fatal(err)
	}
	got := hosts[0]
	want := []contract.HostLoadPoint{{At: start, CPUUsed: 2, MemUsed: 15}, {At: start.Add(time.Minute), CPUUsed: 4, MemUsed: 40}}
	if got.Reachable || got.CPUUsed != 4 || got.MemUsed != 40 || got.DiskBytes != 100 || got.DiskUsed != 50 || !got.LastSeen.Equal(start.Add(70*time.Second)) || !reflect.DeepEqual(got.History, want) {
		t.Fatalf("load = %+v", got)
	}
	b.record("host", true, podman.Load{}, start.Add(61*time.Minute))
	if got := b.loads["host"].summary.History; len(got) != 1 {
		t.Fatalf("old points retained: %+v", got)
	}
}

type blockedHostsStore struct {
	boxStore
	entered, release chan struct{}
}

func (s blockedHostsStore) Hosts(context.Context) ([]box.Host, error) {
	close(s.entered)
	<-s.release
	return nil, nil
}
func TestHostLookupDoesNotLockHeartbeat(t *testing.T) {
	s := blockedHostsStore{entered: make(chan struct{}), release: make(chan struct{})}
	b := &Boxes{Store: s}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = b.host(context.Background(), "slow") }()
	<-s.entered
	locked := b.mu.TryLock()
	if locked {
		b.mu.Unlock()
	}
	close(s.release)
	<-done
	if !locked {
		t.Fatal("host lookup holds heartbeat lock during store I/O")
	}
}

type servicesStore struct {
	boxStore
	rows []store.ServiceRow
}

func (s servicesStore) Services(context.Context, contract.RoomID) ([]store.ServiceRow, error) {
	return s.rows, nil
}

// Pruning keeps the newest two tags of each image family, and a service's image shares a family with box images, so what a
// service runs and what it can roll back to are named in the keep list.
func TestPruneKeepsTheImagesServicesRunAndRollBackTo(t *testing.T) {
	mine := func(ref, previous string, host contract.HostName) store.ServiceRow {
		return store.ServiceRow{Service: contract.Service{Host: host, ImageRef: ref, Previous: previous}}
	}
	b := &Boxes{Store: servicesStore{rows: []store.ServiceRow{mine("dyna-img-app:3", "dyna-img-app:2", "h"), mine("dyna-img-other:9", "", "elsewhere")}}}
	got, err := b.serviceImages(context.Background(), "h")
	if err != nil || !slices.Contains(got, "dyna-img-app:3") || !slices.Contains(got, "dyna-img-app:2") || slices.Contains(got, "dyna-img-other:9") {
		t.Fatalf("keep %v, %v", got, err)
	}
}

func TestAgyMountsAreReadOnly(t *testing.T) {
	b := &Boxes{Layout: box.Layout{HostData: "/host/data"}}
	mounts := b.agyMounts()
	if len(mounts) != 2 {
		t.Fatalf("agyMounts len = %d, want 2: %+v", len(mounts), mounts)
	}
	for _, m := range mounts {
		if !m.ReadOnly {
			t.Errorf("agy mount %+v is writable; want ReadOnly", m)
		}
	}
	if mounts[1].HostPath != b.Layout.HostAgyAccount() || mounts[1].BoxPath != contract.AgyGeminiDir {
		t.Errorf("account mount = %+v, want %s -> %s", mounts[1], b.Layout.HostAgyAccount(), contract.AgyGeminiDir)
	}
}
