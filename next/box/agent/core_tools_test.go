package agent

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
)

func TestSandboxMCPCoreToolsHasNoToolSearchByDefault(t *testing.T) {
	srv := sandboxmcp.New(compute.New(nil).Bind(contract.ToolScope{Dir: t.TempDir()}), func() contract.TurnID { return "t1" }, nil)
	var names []string
	for _, tool := range srv.Tools() {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"bash", "edit", "job", "read", "write"}
	if !slices.Equal(names, want) {
		t.Fatalf("sandboxmcp core tools = %v, want %v", names, want)
	}
}

func TestVerifyComputeCoreCLIs(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	for _, cmd := range []string{"dyna", "gh"} {
		if err := verifyComputeCoreCLIs(t.Context()); err == nil || !strings.Contains(err.Error(), cmd) {
			t.Fatalf("missing %s: %v", cmd, err)
		}
		content := `#!/bin/sh
case "$*" in
 'mcp --help') echo invoke;;
 '--version') echo gh version;;
 *) exit 1;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, cmd), []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifyComputeCoreCLIs(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestProbeComputeCoreReadyChecksSymlinkSocketSearchAndReadOnly(t *testing.T) {
	boxRoot := t.TempDir()
	runDir := filepath.Join(t.TempDir(), "run")
	mcpfsDir := filepath.Join(runDir, "mcpfs")
	treeDir := filepath.Join(mcpfsDir, "tree")
	if err := os.MkdirAll(treeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(mcpfsDir, "mcpfs.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	searchPath := filepath.Join(treeDir, "search")
	if err := os.WriteFile(searchPath, []byte("#!/bin/bash\nexec /usr/local/bin/dyna mcpfs search --index \"$0\" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mcpLink := filepath.Join(boxRoot, "mcp")
	if err := os.Symlink(treeDir, mcpLink); err != nil {
		t.Fatal(err)
	}

	// A stale probe file or an unwritable ordinary directory is not a mounted catalog.
	if err := os.WriteFile(filepath.Join(treeDir, ".dyna-ro-probe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(treeDir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(treeDir, 0755) })
	if probeComputeCoreReady(boxRoot, runDir, isReadOnlyFUSEMount) == nil {
		t.Fatal("accepted an ordinary directory as the read-only FUSE mount")
	}

	positive := func(parent, tree string) bool { return parent == mcpfsDir && tree == treeDir }
	if err := probeComputeCoreReady(boxRoot, runDir, positive); err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if err := probeComputeCoreReady(boxRoot, runDir, positive); err == nil {
		t.Fatal("accepted missing socket")
	}
	ln, err = net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := probeComputeCoreReady(boxRoot, runDir, positive); err != nil {
		t.Fatalf("socket recovery: %v", err)
	}
}
