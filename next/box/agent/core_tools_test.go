package agent

import (
	"context"
	"errors"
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
	srv := sandboxmcp.New(sessionTools(compute.New(nil).Bind(contract.ToolScope{Dir: t.TempDir()}), nil, false), func() contract.TurnID { return "t1" })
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

func TestChannelRecoversOnTheSameStream(t *testing.T) {
	var restored atomic.Bool
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	var gets atomic.Int32
	ready := make(chan struct{})
	client := &Client{workspace: "compute", computeReady: func() error {
		if !restored.Load() {
			return errors.New("missing gh")
		}
		return nil
	}}
	client.http = conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/box/channel":
			gets.Add(1)
			reason, err := url.QueryUnescape(r.Header.Get(contract.ComputeFailureHeader))
			if err != nil || !strings.Contains(reason, "missing gh") || r.Header.Get(contract.ComputeWorkspaceHeader) != "compute" || r.Header.Get(contract.ComputeReadyHeader) != "" {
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
	err := client.Channel(ctx, "binary", func(contract.BoxMessage) error {
		controls++
		if controls == 2 {
			return done
		}
		restored.Store(true)
		return nil
	}, func(bool) {})
	if !errors.Is(err, done) || gets.Load() != 1 || controls != 2 {
		t.Fatalf("channel: %v, GETs %d, controls %d", err, gets.Load(), controls)
	}
}
