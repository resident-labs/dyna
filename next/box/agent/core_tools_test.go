package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
)

func TestSandboxMCPCoreToolsHasNoToolSearchByDefault(t *testing.T) {
	srv := sandboxmcp.New(sessionTools(compute.New(nil).Bind(contract.ToolScope{Dir: t.TempDir()}), nil), func() contract.TurnID { return "t1" })
	var names []string
	for _, tool := range srv.Tools() {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"bash", "edit", "job", "read", "todo", "write"}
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
	// Run the actual agent channel and probe. Restore the missing socket
	// after the GET opens. The agent must use that same stream to deliver
	// controls and report recovery, not close it or wait for a second GET.
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	var gets atomic.Int32
	ready := make(chan struct{})
	client := &Client{workspace: "compute", computeReady: func() error { return probeComputeCoreReady(boxRoot, runDir, positive) }}
	client.http = conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/box/channel":
			gets.Add(1)
			reason, err := url.QueryUnescape(r.Header.Get(contract.ComputeFailureHeader))
			if err != nil || !strings.Contains(reason, "mcpfs.sock") || r.Header.Get(contract.ComputeWorkspaceHeader) != "compute" || r.Header.Get(contract.ComputeReadyHeader) != "" {
				t.Errorf("bad initial failure: %q %v", reason, err)
			}
			w.Header().Set(contract.ComputeRecoveryHeader, "this-get")
			w.Write([]byte(`{"type":"shell.watch.stop","body":{}}`))
			http.NewResponseController(w).Flush()
			select {
			case <-ready:
			case <-ctx.Done():
				return
			}
			w.Write([]byte(`{"type":"shell.watch.stop","body":{}}`))
		case "/v1/box/channel/ready":
			if r.Method != "POST" || r.Header.Get(contract.ComputeRecoveryHeader) != "this-get" {
				t.Error("wrong recovery key")
			}
			w.WriteHeader(204)
			close(ready)
		default:
			t.Errorf("unexpected route %s", r.URL)
		}
	}))
	done := errors.New("recovered")
	controls := 0
	err = client.Channel(ctx, "binary", func(contract.BoxMessage) error {
		controls++
		if controls == 2 {
			return done
		}
		listener, err := net.Listen("unix", sockPath)
		if err != nil {
			return err
		}
		t.Cleanup(func() { listener.Close() })
		return nil
	}, func(bool) {})
	if !errors.Is(err, done) || gets.Load() != 1 || controls != 2 {
		t.Fatalf("channel: %v, GETs %d, controls %d", err, gets.Load(), controls)
	}
}
