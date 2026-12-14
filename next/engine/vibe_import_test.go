package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"golang.org/x/sys/unix"
)

const (
	syntheticVibeEnv  = "MISTRAL_API_KEY='synthetic-fixture'\n"
	syntheticVibeAuth = "{\"version\":1, \"mechanism\":\"api_key\", \"source\":\"explicit\"}\n"
)

func stagedVibe(t *testing.T) (*Service, string) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := New(st, nil, nil, setupNow)
	s.SetLayout(box.Layout{HostData: t.TempDir()})
	dir := filepath.Join(s.layout.HostVibeImports(), "first")
	writeFile(t, filepath.Join(dir, ".env"), syntheticVibeEnv)
	writeFile(t, filepath.Join(dir, "auth_mechanism.json"), syntheticVibeAuth)
	return s, dir
}

func TestVibeImportPrivateCopy(t *testing.T) {
	s, dir := stagedVibe(t)
	writeFile(t, filepath.Join(dir, "config.toml"), "irrelevant")
	req := contract.VibeImportRequest{Label: " First ", File: "first"}
	out, p := s.providerGate.VibeImport(t.Context(), owner, req)
	if p != nil {
		t.Fatal(p)
	}
	list, err := s.store.VibeAccounts(t.Context())
	if err != nil || len(list) != 1 || list[0].Label != "First" || list[0].ID != out.Account || !list[0].Created.Equal(setupNow()) {
		t.Fatalf("accounts: %+v %v", list, err)
	}
	response, err := json.Marshal(out)
	if err != nil || string(response) != `{"account":"`+string(out.Account)+`"}` {
		t.Fatal("expected just the account ID")
	}
	dest := s.layout.HostVibeToken(string(out.Account))
	if info, err := os.Lstat(dest); err != nil || info.Mode() != os.ModeDir|0o700 {
		t.Fatalf("not a private directory: %v %v", info, err)
	}
	if entries, err := os.ReadDir(dest); err != nil || len(entries) != 2 {
		t.Fatalf("not exactly two sign-in files: %v %v", entries, err)
	}
	for name, want := range map[string]string{".env": syntheticVibeEnv, "auth_mechanism.json": syntheticVibeAuth} {
		path := filepath.Join(dest, name)
		writeFile(t, filepath.Join(dir, name), "changed")
		if info, err := os.Lstat(path); err != nil || info.Mode() != 0o600 || file(path) != want {
			t.Errorf("%s was not copied privately and unchanged", name)
		}
	}
}

func TestVibeImportRefusesUnsafeInput(t *testing.T) {
	s, dir := stagedVibe(t)
	req := contract.VibeImportRequest{Label: "First", File: "first"}
	if _, p := s.providerGate.VibeImport(t.Context(), contract.Principal{Kind: contract.PrincipalSession}, req); p == nil || p.Code != contract.ErrForbidden {
		t.Fatal("session could import")
	}
	reject := func(q contract.VibeImportRequest) {
		t.Helper()
		out, p := s.providerGate.VibeImport(t.Context(), owner, q)
		if p == nil || p.Code != contract.ErrInvalid || strings.Contains(p.Message, "synthetic-fixture") || out.Account != "" {
			t.Fatal("unsafe input was accepted or echoed")
		}
	}
	reject(contract.VibeImportRequest{Label: " ", File: req.File})
	for _, name := range []string{"", ".", "..", "../first", "first/.", "first/", "/first", `a\b`, "x\x00y", "missing"} {
		reject(contract.VibeImportRequest{Label: req.Label, File: name})
	}
	for _, bad := range []string{
		`{`, `null`, `{"mechanism":"api_key"}`, `{"version":2,"mechanism":"api_key"}`,
		`{"version":1,"mechanism":"oidc"}`, `{"version":1,"mechanism":"oidc","Mechanism":"api_key"}`,
	} {
		writeFile(t, filepath.Join(dir, "auth_mechanism.json"), bad)
		reject(req)
	}
	writeFile(t, filepath.Join(dir, "auth_mechanism.json"), syntheticVibeAuth)
	for _, bad := range []string{
		"", "MISTRAL_API_KEY=", "MISTRAL_API_KEY=$(id)", "MISTRAL_API_KEY=${OTHER}", "MISTRAL_API_KEY='one\ntwo'",
		syntheticVibeEnv + syntheticVibeEnv, syntheticVibeEnv + "OTHER=1", "OTHER=1\n" + syntheticVibeEnv, syntheticVibeEnv + "\x00", "MISTRAL_API_KEY=" + strings.Repeat("x", 1<<20),
	} {
		writeFile(t, filepath.Join(dir, ".env"), bad)
		reject(req)
	}
	if accounts, err := s.store.VibeAccounts(t.Context()); err != nil || len(accounts) != 0 {
		t.Fatalf("refused imports left accounts: %+v %v", accounts, err)
	}
}

func TestVibeImportRejectsLinksAndUnsafeFiles(t *testing.T) {
	for _, kind := range []string{"vibe", "imports", "first", ".env", "auth_mechanism.json", "accounts", "hard link", "fifo", "readable env", "public folder", "missing metadata", "empty metadata"} {
		t.Run(kind, func(t *testing.T) {
			s, dir := stagedVibe(t)
			env := filepath.Join(dir, ".env")
			auth := filepath.Join(dir, "auth_mechanism.json")
			accounts := s.layout.HostVibeAccounts()
			outside := filepath.Join(s.layout.HostData, "outside")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "hard link":
				must(os.Link(env, outside))
			case "fifo":
				must(os.Remove(env))
				must(unix.Mkfifo(env, 0o600))
			case "readable env":
				must(os.Chmod(env, 0o644))
			case "public folder":
				must(os.Chmod(dir, 0o755))
			case "missing metadata":
				must(os.Remove(auth))
			case "empty metadata":
				writeFile(t, auth, "")
			case "accounts":
				must(os.Mkdir(outside, 0o700))
				must(os.Symlink(outside, accounts))
			default:
				path := map[string]string{"vibe": filepath.Dir(s.layout.HostVibeImports()), "imports": s.layout.HostVibeImports(), "first": dir, ".env": env, "auth_mechanism.json": auth}[kind]
				must(os.Rename(path, outside))
				must(os.Symlink(outside, path))
			}
			if _, p := s.providerGate.VibeImport(t.Context(), owner, contract.VibeImportRequest{Label: "First", File: "first"}); p == nil {
				t.Fatal("unsafe source or destination accepted")
			}
			if entries, _ := os.ReadDir(accounts); len(entries) != 0 {
				t.Fatal("refused import left a sign-in")
			}
		})
	}
}

func TestVibeImportCleansUpFailedInsert(t *testing.T) {
	s, _ := stagedVibe(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, p := s.providerGate.VibeImport(ctx, owner, contract.VibeImportRequest{Label: "First", File: "first"}); p == nil {
		t.Fatal("canceled insert succeeded")
	}
	if entries, err := os.ReadDir(s.layout.HostVibeAccounts()); err != nil || len(entries) != 0 {
		t.Fatalf("after failed insert: %v %v", entries, err)
	}
}
