package provider

import (
	"os"
	"path/filepath"
	"testing"
)

func testCgroup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, value := range map[string]string{
		"pids.max": "1024\n", "pids.current": "577\n",
		"memory.max": "2147483648\n", "memory.stat": "anon 1073741824\nfile 1073741824\nshmem 0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPressureKeepsLiveLinksAndDefersWorkerStarts(t *testing.T) {
	s := testScratch(t)
	parked := &worker{home: filepath.Join(s.dir, "parked"), done: make(chan struct{}), parked: true}
	close(parked.done)
	if err := os.MkdirAll(filepath.Join(parked.home, "cwd"), 0700); err != nil {
		t.Fatal(err)
	}
	live := &worker{home: filepath.Join(s.dir, "live"), done: make(chan struct{})}
	m := manager{adapter: "pig", ctx: t.Context(), cgroup: testCgroup(t), scratch: s, binary: "/bin/true", workers: map[string]*worker{"parked": parked, "live": live}}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(m.cgroup, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		if m.attach("fresh", false, false) != want || m.attach("parked", true, false) != want {
			t.Fatalf("expected pressure refusal %q", want)
		}
		if m.attach("live", true, true) != filepath.Join(live.home, "link") || m.workers["parked"] != parked || len(m.workers) != 2 {
			t.Fatal("pressure affected an existing worker or claimed a fresh key")
		}
	}
	for _, used := range []string{"768\n", "1024\n", "invalid"} {
		write("pids.current", used)
		check(TaskPressure)
	}
	write("pids.current", "577\n")
	write("pids.max", "512\n")
	check(TaskPressure)
	write("pids.max", "1024\n")
	for _, stats := range []string{"anon 1610612736\nshmem 0\n", "anon 1073741824\nshmem 536870912\n", "anon 0\n", "anon bad\nshmem 0\n"} {
		write("memory.stat", stats)
		check(MemoryPressure)
	}
	// A full file cache does not prevent the next start.
	write("memory.stat", "anon 0\nfile 2147483648\nshmem 0\n")
	if m.attach("parked", true, false) != filepath.Join(parked.home, "link") || !filepath.IsAbs(m.attach("fresh", false, false)) {
		t.Fatal("did not admit both starts after pressure eased")
	}
	<-m.workers["parked"].done
	<-m.workers["fresh"].done
}
