package main

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

// Exercise the actual staged CLI and Cobra exit path without Podman, a
// provider, an engine process or a live owner socket.
func TestRuntimeUpgradePreviewAndBootstrapProof(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	t.Setenv("PATH", dir)
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.RecordEngineStart(ctx, "source", time.Now()); err != nil {
		t.Fatal(err)
	}
	storetest.Activate(t, st, contract.ProviderOpenAI, "fixture-account")
	exec := func(query string) {
		t.Helper()
		if err := st.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, query); return err }); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes,paused_at) VALUES('room','room',0,0,0,1);
 INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('session','room','session','p','open','',0);
 INSERT INTO agents(id,session,turn,name,state,started_at) VALUES('agent','session','','worker','running',1)`)
	var output bytes.Buffer
	run := func(mode string, args ...string) error {
		output.Reset()
		cmd := newRootCmdForScope(scopeOwner)
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs(append([]string{"runtime-upgrade", "--data", dir, "--host-data", dir, "--socket", filepath.Join(dir, "owner.sock"), "--mode", mode}, args...))
		return cmd.ExecuteContext(ctx)
	}
	if err := run("check"); err == nil || errors.Is(err, commandExit(75)) {
		t.Fatalf("unflagged major: %v", err)
	}
	if err := run("preview"); !errors.Is(err, commandExit(75)) || !strings.Contains(output.String(), "running agents") {
		t.Fatalf("preview: %v %s", err, output.String())
	}
	exec(`UPDATE agents SET state='completed'`)
	for mode, reason := range map[string]string{"preflight": "unpaused room", "fence": "--bootstrap-operator"} {
		if err := run(mode); err == nil || errors.Is(err, commandExit(75)) || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s without a resumable pause set: %v", mode, err)
		}
	}
	p, err := store.PreviewRuntimeUpgrade(ctx, dir, store.RuntimeMajor)
	if err != nil {
		t.Fatal(err)
	}
	proof := p.Ticket.BootstrapFingerprint()
	if err := run("fence", "--expected", proof); err != nil {
		t.Fatal(err)
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(output.String()))
	if err != nil {
		t.Fatal(err)
	}
	var ticket store.RuntimeTicket
	if err := json.Unmarshal(data, &ticket); err != nil || ticket.ID == "" || ticket.Artifact == "" || ticket.BootstrapFingerprint() != proof || bytes.Contains(data, []byte("fixture-account")) {
		t.Fatalf("invalid ticket: %v", err)
	}
	exec(`UPDATE rooms SET paused_at=2`)
	if err := run("fence", "--expected", proof); err == nil || errors.Is(err, commandExit(75)) {
		t.Fatalf("changed pause: %v", err)
	}
}
