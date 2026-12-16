package connect

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/engine/store"
)

func TestLinkThroughFakeRelay(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var pub ed25519.PublicKey
	var keyCalls, tokenCalls int
	machine, app := "m_test", "https://machine.example;script-src"
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jwks.json" {
			keyCalls++
			if keyCalls <= 10 {
				http.Error(w, "offline", http.StatusBadGateway)
				return
			}
			w.Write([]byte(`{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"test","x":"invented"}]}`))
			return
		}
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "DynaMachine ")
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			t.Error("missing signature")
			return
		}
		payload, err := b64.DecodeString(parts[1])
		if err != nil {
			t.Error(err)
			return
		}
		var c machineClaims
		if err := json.Unmarshal(payload, &c); err != nil {
			t.Error(err)
			return
		}
		if c.Htu != r.URL.Path || c.Bh != hashToken(string(body)) || strings.HasPrefix(r.URL.Path, "/v1/link/") && c.Iat != now.Unix() {
			t.Error("bad claims")
		}
		if r.URL.Path == "/v1/link/start" {
			var b startBody
			json.Unmarshal(body, &b)
			pub, _ = b64.DecodeString(b.Pubkey)
			if b.AppPort != 1001 || b.CardPort != 1002 {
				t.Error("wrong ports")
			}
		}
		sig, _ := b64.DecodeString(parts[2])
		if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
			t.Error("bad signature")
		}
		switch r.URL.Path {
		case "/v1/link/start":
			json.NewEncoder(w).Encode(LinkStart{ID: "link_test", Expires: now.Add(time.Minute).UnixMilli()})
		case "/v1/link/poll":
			json.NewEncoder(w).Encode(LinkPoll{Status: "linked", Machine: MachineInfo{ID: machine, Owner: Owner{ID: "usr_test"}, Epoch: 3, App: app}})
		case "/v1/machine/origin", "/v1/machine/routes":
			w.Write([]byte(`{"ok":true}`))
		case "/v1/machine/tunnel-token":
			tokenCalls++
			if tokenCalls == 1 {
				http.Error(w, "offline", http.StatusBadGateway)
				return
			}
			w.Write([]byte(`{"token":"invented"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer relay.Close()
	dir := t.TempDir()
	files, err := OpenFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	ticks := make(chan time.Time, 1)
	ticks <- now
	state, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	opts := LinkOptions{Name: "test", AppPort: 1001, CardPort: 1002, Ticks: ticks, Now: func() time.Time { return now }}
	link, err := LinkMachine(context.Background(), &Relay{Base: relay.URL, Now: func() time.Time { return now }}, files, state, opts)
	if err == nil {
		t.Fatal("accepted invalid managed origin")
	}
	app = "https://machine.example"
	ticks <- now
	for range 10 {
		link, err = LinkMachine(t.Context(), &Relay{Now: func() time.Time { return now }}, files, state, opts)
		if err == nil || link.Machine != "m_test" || tokenCalls != 0 {
			t.Fatalf("while keys unavailable: %v, token requests %d, error %v", link, tokenCalls, err)
		}
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	state, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	files, err = OpenFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Older engines could stop with a token on disk before keys arrived.
	if err := files.write("tunnel-token", []byte("unconfirmed")); err != nil {
		t.Fatal(err)
	}
	ops := NewOperations(t.Context(), files, state, 1001, 1002)
	defer ops.Close()
	if err := ops.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-ops.done
	if keyCalls != 11 || tokenCalls != 0 {
		t.Fatalf("after recovery: key requests %d, token requests %d", keyCalls, tokenCalls)
	}
	prepare := func() error {
		_, err := prepareTunnel(t.Context(), files, 1001, 1002, func(context.Context) []string { return nil })
		return err
	}
	if err := prepare(); err == nil {
		t.Fatal("expected token failure")
	}
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	if err := files.write("pending.json", []byte("leftover")); err != nil {
		t.Fatal(err)
	}
	restarted := NewOperations(t.Context(), files, state, 1001, 1002)
	defer restarted.Close()
	if err := restarted.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(files.dir, "pending.json")); !os.IsNotExist(err) {
		t.Fatal("completed restart left the poll file behind")
	}
	if restarted.done != nil || len(restarted.Wake()) != 0 {
		t.Fatal("completed link restarted the link worker or woke the tunnel")
	}
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	if tokenCalls != 2 || keyCalls != 11 {
		t.Fatalf("restart: token requests %d, key requests %d", tokenCalls, keyCalls)
	}
	if err := os.Remove(filepath.Join(files.dir, "tunnel-token")); err != nil {
		t.Fatal(err)
	}
	if err := prepare(); err != nil || tokenCalls != 3 {
		t.Fatalf("missing token: requests %d, error %v", tokenCalls, err)
	}
	for _, name := range []string{"machine.key", "link.json", "tunnel-token", "jwks.json"} {
		info, err := os.Stat(filepath.Join(dir, "connect", name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("%s: %v %v", name, info, err)
		}
	}

	// Remote revocation clears the durable link but leaves its files behind.
	if err := state.UnlinkConnectGeneration(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	machine = "replacement"
	ticks <- now
	replacement, err := LinkMachine(t.Context(), &Relay{Base: relay.URL, Now: opts.Now}, files, state, opts)
	if err != nil || replacement.Machine != machine {
		t.Fatalf("relink: %v, %v", replacement, err)
	}
	if err := files.saveTunnelToken(link, "late"); err == nil {
		t.Fatal("accepted a late token from the previous link")
	}
	if err := prepare(); err != nil || tokenCalls != 4 {
		t.Fatalf("replacement reused the previous token: calls %d, error %v", tokenCalls, err)
	}
	if err := os.Remove(filepath.Join(files.dir, "machine.key")); err != nil {
		t.Fatal(err)
	}
	if err := prepare(); err == nil {
		t.Fatal("started without the original machine key")
	}
	if _, err := os.Stat(filepath.Join(files.dir, "machine.key")); !os.IsNotExist(err) {
		t.Fatal("replaced a missing machine key")
	}
}
