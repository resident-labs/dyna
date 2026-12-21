package provider

import (
	"os"
	"path/filepath"
	"testing"
)

func testCgroup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, value := range map[string]string{"pids.max": "1024\n", "pids.current": "577\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestTaskPressureKeepsLiveLinksAndDefersWorkerStarts(t *testing.T) {
	s := testScratch(t)
	parked := &worker{home: filepath.Join(s.dir, "parked"), done: make(chan struct{}), parked: true}
	close(parked.done)
	if err := os.MkdirAll(filepath.Join(parked.home, "cwd"), 0700); err != nil {
		t.Fatal(err)
	}
	live := &worker{home: filepath.Join(s.dir, "live"), done: make(chan struct{})}
	m := manager{ctx: t.Context(), cgroup: testCgroup(t), scratch: s, binary: "/bin/true", workers: map[string]*worker{"parked": parked, "live": live}}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(m.cgroup, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, used := range []string{"768\n", "1024\n", "invalid"} {
		write("pids.current", used)
		if m.attach("fresh", false, false) != AtCapacity || m.attach("parked", true, false) != AtCapacity {
			t.Fatalf("started a worker at pids.current=%q", used)
		}
		if m.attach("live", true, true) != filepath.Join(live.home, "link") || m.workers["parked"] != parked || len(m.workers) != 2 {
			t.Fatal("pressure affected an existing worker or claimed a fresh key")
		}
	}
	write("pids.current", "577\n")
	write("pids.max", "512\n")
	if m.attach("fresh", false, false) != AtCapacity {
		t.Fatal("ignored a lower enforced limit")
	}
	write("pids.max", "1024\n")
	if m.attach("parked", true, false) != filepath.Join(parked.home, "link") || !filepath.IsAbs(m.attach("fresh", false, false)) {
		t.Fatal("did not admit both starts after pressure eased")
	}
	<-m.workers["parked"].done
	<-m.workers["fresh"].done
}
