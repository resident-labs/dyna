package provider

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func testScratch(t *testing.T) scratch {
	t.Helper()
	// Unix socket paths have a fixed budget. Don't include the test name.
	dir, err := os.MkdirTemp("", "scratch-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { RemoveScratch(dir) })
	s := Standard.scratch()
	s.dir = dir
	return s
}

func TestScratchCountsAllocatedBlocksAndInodesOnce(t *testing.T) {
	s := testScratch(t)
	data := filepath.Join(s.dir, "db")
	if err := os.WriteFile(data, make([]byte, 1<<20), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(data, 10<<30); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(data, data+"-link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(s.dir, "outside")); err != nil {
		t.Fatal(err)
	}
	s.files, s.bytes = 4, 1536<<10 // root, one sparse file and a symlink
	if !s.admits(true) {
		t.Fatal("counted holes, followed a symlink or double-counted the hard link")
	}
	s.files--
	if s.admits(true) {
		t.Fatal("ignored inode budget")
	}
	s.files++
	s.bytes = 1 << 20
	if s.admits(true) {
		t.Fatal("ignored block budget")
	}
}

func TestScratchPressurePreservesLiveAndParkedWorkers(t *testing.T) {
	s := testScratch(t)
	home := filepath.Join(s.dir, "parked")
	if err := os.MkdirAll(filepath.Join(home, "cwd"), 0700); err != nil {
		t.Fatal(err)
	}
	mirror := filepath.Join(home, "mirror")
	if err := os.WriteFile(mirror, []byte("settled"), 0600); err != nil {
		t.Fatal(err)
	}
	parked := &worker{home: home, done: make(chan struct{}), parked: true, expires: time.Now().Add(time.Hour)}
	close(parked.done)
	live := &worker{home: filepath.Join(s.dir, "live"), done: make(chan struct{})}
	m := manager{cgroup: testCgroup(t), ctx: t.Context(), scratch: s, binary: "/missing", slots: make(chan struct{}, 1), workers: map[string]*worker{"parked": parked, "live": live}}
	m.scratch.dir = filepath.Join(s.dir, "missing")
	if m.attach("fresh", false, false) != NoRoom || m.attach("parked", true, false) != AtCapacity {
		t.Fatal("started a worker without a disk reading")
	}
	if m.attach("live", true, false) != filepath.Join(live.home, "link") || m.attach("live", true, true) != filepath.Join(live.home, "link") {
		t.Fatal("pressure blocked an existing live link")
	}
	m.scratch = s
	m.scratch.files = 4 // parked HOME, cwd and mirror plus root
	if m.attach("fresh", false, false) != NoRoom {
		t.Fatal("parked HOME excluded from pressure")
	}
	// Behind the engine's line, a resume may only reach a live worker. A
	// parked one would need a slot, which is a refusal, never a storage one.
	if m.attach("parked", true, true) != AtCapacity || len(m.slots) != 0 || m.workers["parked"] != parked {
		t.Fatal("live-only reattach restarted a parked worker")
	}
	if m.attach("unknown", true, true) != ConversationLost {
		t.Fatal("live-only reattach of an unknown worker")
	}
	if w, tombstone := m.workers["unknown"]; w != nil || !tombstone {
		t.Fatal("live-only reattach allowed an unproven worker")
	}
	delete(m.workers, "unknown")
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	got := m.attach("parked", true, false)
	log.SetOutput(previous)
	if got != "" || !strings.Contains(logs.String(), "key=parked") || !strings.Contains(logs.String(), "/missing") {
		t.Fatalf("expected failed process start, got %q and logged %q", got, logs.String())
	}
	if data, err := os.ReadFile(mirror); err != nil || string(data) != "settled" || m.workers["parked"] != parked || len(m.slots) != 0 || len(m.workers) != 2 {
		t.Fatal("failed start lost a HOME, consumed a slot or tombstoned a fresh worker")
	}
	m.binary = "/bin/true"
	m.scanning = true
	if m.attach("another", false, false) != AtCapacity {
		t.Fatal("ran concurrent fresh scans")
	}
	if got := m.attach("parked", true, false); got != filepath.Join(home, "link") {
		t.Fatalf("resume under local pressure: %q", got)
	}
	<-m.workers["parked"].done
	if !m.scratch.admits(true) {
		t.Fatal("space not reclaimed after exit")
	}
}

func TestDiskReserve(t *testing.T) {
	const gib = 1 << 30 / 4096
	disk := unix.Statfs_t{Bsize: 4096, Blocks: 256 * gib, Bavail: 16 * gib, Files: 1 << 22, Ffree: 65537}
	if hasDiskReserve(disk) {
		t.Fatal("admitted at free space floor")
	}
	disk.Bavail++
	if !hasDiskReserve(disk) {
		t.Fatal("refused above both floors")
	}
	disk.Ffree--
	if hasDiskReserve(disk) {
		t.Fatal("admitted at inode floor")
	}
	disk.Files, disk.Ffree = 0, 0
	if !hasDiskReserve(disk) {
		t.Fatal("refused a filesystem with dynamic inodes")
	}
	disk.Blocks, disk.Bavail = 8*gib, 2*gib
	if !hasDiskReserve(disk) {
		t.Fatal("fixed reserve exceeded small disk size")
	}
}
