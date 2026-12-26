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
	// The shared process has to live until both conversations reach it.
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m := manager{adapter: "pig", ctx: t.Context(), cgroup: testCgroup(t), scratch: s, binary: binary, workers: map[string]*worker{"parked": parked, "live": live}}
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
	m.shared.kill()
	<-m.workers["parked"].done
	<-m.workers["fresh"].done
}

// A busy PiG runtime grows only into memory that is free on the host. Its share stays open to it however full the host is.
func TestPiGGrowsOnlyIntoFreeHostMemory(t *testing.T) {
	m := manager{adapter: "pig", cgroup: testCgroup(t), meminfo: filepath.Join(t.TempDir(), "meminfo")}
	for _, c := range []struct{ name, anon, host, want string }{
		{"its share on a full host", "1610612735", "MemTotal: 32000000 kB\nMemAvailable: 0 kB\n", ""},
		{"past its share with room on the host", "1610612736", "MemTotal: 32000000 kB\nMemAvailable: 8000001 kB\n", ""},
		{"past its share with a quarter left", "1610612736", "MemTotal: 32000000 kB\nMemAvailable: 8000000 kB\n", MemoryPressure},
		{"past its share on an unreadable host", "1610612736", "", MemoryPressure},
		{"its own limit on an empty host", "12884901888", "MemTotal: 32000000 kB\nMemAvailable: 31000000 kB\n", MemoryPressure},
	} {
		for path, text := range map[string]string{
			filepath.Join(m.cgroup, "memory.max"):  "17179869184\n",
			filepath.Join(m.cgroup, "memory.stat"): "anon " + c.anon + "\nshmem 0\n",
			m.meminfo:                              c.host,
		} {
			if err := os.WriteFile(path, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if got := m.capacityRefusal(); got != c.want {
			t.Errorf("%s: refusal %q, want %q", c.name, got, c.want)
		}
	}
}
