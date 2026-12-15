package provider

import (
	"os"
	"testing"
)

func testScratch(t *testing.T) scratch {
	t.Helper()
	// Unix socket paths have a fixed budget. Don't include the test name.
	dir, err := os.MkdirTemp("", "scratch-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { RemoveScratch(dir) })
	s := Full.scratch()
	s.dir, s.reserveBytes, s.reserveFiles = dir, 0, 0
	return s
}
