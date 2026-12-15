package podman

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
)

func TestEnsureMCPFSSaysWhyItFailed(t *testing.T) {
	for _, tc := range []struct {
		code      int
		permanent bool
		reason    string
	}{
		{1, false, "fusermount3 issue"},
		{2, true, "fusermount3 issue"},
		{124, false, "mcpfs daemon startup timed out after 15s"},
	} {
		h, err := New("user@host", t.TempDir(), "host", &runner{body: "fusermount3 issue\n", status: tc.code}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		err = h.EnsureMCPFS(context.Background(), box.Layout{HostData: "/host"})
		var down box.ShareDown
		if !errors.As(err, &down) || down.Reason != tc.reason || down.Permanent != tc.permanent {
			t.Fatalf("code=%d err=%#v", tc.code, err)
		}
	}
}

func TestEnsureAndRegisterUnregisterMCPFSCommands(t *testing.T) {
	var seen [][]string
	h, err := New("user@host", t.TempDir(), "host", &recordingRunner{onRun: func(args ...string) {
		seen = append(seen, append([]string(nil), args...))
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := box.Layout{HostData: "/host"}
	if err := h.EnsureMCPFS(context.Background(), layout); err != nil {
		t.Fatalf("EnsureMCPFS: %v", err)
	}
	if err := h.RegisterMCPFS(context.Background(), layout, "box_1"); err != nil {
		t.Fatalf("RegisterMCPFS: %v", err)
	}
	if err := h.UnregisterMCPFS(context.Background(), layout, "box_1"); err != nil {
		t.Fatalf("UnregisterMCPFS: %v", err)
	}
	var mcpfsCmds []string
	for _, args := range seen {
		line := strings.Join(args, " ")
		if strings.Contains(line, "dyna-mcpfs") {
			mcpfsCmds = append(mcpfsCmds, line)
		}
	}
	if len(mcpfsCmds) != 3 {
		t.Fatalf("expected 3 mcpfs host commands, got %d: %v", len(mcpfsCmds), mcpfsCmds)
	}
	if !strings.Contains(mcpfsCmds[0], "'timeout' '-k' '1' '15' 'bash' '-c'") {
		t.Fatalf("missing deadline around startup script: %s", mcpfsCmds[0])
	}
	if !strings.Contains(mcpfsCmds[0], "dyna-mcpfs.service") || !strings.Contains(mcpfsCmds[0], "mcpfs health") || !strings.Contains(mcpfsCmds[0], "mcpfs-start.lock") || !strings.Contains(mcpfsCmds[0], "/host/mcp/control.sock") || !strings.Contains(mcpfsCmds[0], "/host/mcp/sockets") {
		t.Fatalf("unexpected EnsureMCPFS command: %s", mcpfsCmds[0])
	}
	if strings.Contains(mcpfsCmds[0], "user_allow_other") || strings.Contains(mcpfsCmds[0], "--allow-other") {
		t.Fatalf("EnsureMCPFS should not require allow_other: %s", mcpfsCmds[0])
	}
	if !strings.Contains(mcpfsCmds[1], "mcpfs register") || !strings.Contains(mcpfsCmds[1], "box_1") || !strings.Contains(mcpfsCmds[1], "/host/mcp/sockets/box_1/tree") {
		t.Fatalf("unexpected RegisterMCPFS command: %s", mcpfsCmds[1])
	}
	if strings.Contains(mcpfsCmds[1], "fusermount3") {
		t.Fatalf("RegisterMCPFS must not unmount from host script: %s", mcpfsCmds[1])
	}
	if !strings.Contains(mcpfsCmds[2], "mcpfs unregister") || !strings.Contains(mcpfsCmds[2], "box_1") {
		t.Fatalf("unexpected UnregisterMCPFS command: %s", mcpfsCmds[2])
	}
	if strings.Contains(mcpfsUnregisterScript, "rm ") || strings.Contains(mcpfsUnregisterScript, "fusermount3") {
		t.Fatalf("mcpfsUnregisterScript must leave cleanup solely to the daemon: %s", mcpfsUnregisterScript)
	}
}

type recordingRunner struct {
	runner
	onRun func(...string)
}

func (r *recordingRunner) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	r.onRun(args...)
	return r.runner.Run(ctx, input, args...)
}
