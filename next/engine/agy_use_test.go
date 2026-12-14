package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

const (
	tokOld = "TOKEN-OLD-SENTINEL-11aa"
	tokNew = "TOKEN-NEW-SENTINEL-22bb"
)

// useRig has two added accounts: old (active, its token in main) and new (stored only), no host required.
type useRig struct {
	*agyRig

	old, new contract.AccountID
}

func newUseRig(t *testing.T) *useRig {
	t.Helper()
	r := &useRig{agyRig: newAgyRig(t)}
	add := func(label, token string) contract.AccountID {
		id, _ := store.NewAgyAccountID()
		if err := r.st.AddAgyAccount(r.ctx, id, label, time.Now()); err != nil {
			t.Fatal(err)
		}
		writeFile(t, r.layout.HostAgyToken(string(id)), token)
		return id
	}
	r.old, r.new = add("Old", tokOld), add("New", tokNew)
	writeFile(t, mainToken(r.layout), tokOld)
	sqlExec(t, r.st, "INSERT INTO agy_account(one,active) VALUES(1,?)", r.old)
	return r
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func file(path string) string { b, _ := os.ReadFile(path); return string(b) }

var owner = ownerCaller

func sqlExec(t *testing.T, st *store.Store, query string, args ...any) {
	t.Helper()
	err := st.Write(context.Background(), func(tx *sql.Tx) error { _, err := tx.Exec(query, args...); return err })
	if err != nil {
		t.Fatal(err)
	}
}

func rows(t *testing.T, st *store.Store, query string, args ...any) (n int) {
	t.Helper()
	if err := st.Read().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLegacyAgyMutationsRetired(t *testing.T) {
	r := newAgyRig(t)
	for _, caller := range []contract.Principal{owner, {Kind: contract.PrincipalSession}} {
		want := contract.ErrForbidden
		if caller == owner {
			want = contract.ErrConflict
		}
		_, seed := r.actions.service.HostAgySeed(r.ctx, caller, contract.HostAgySeedRequest{Host: "node"})
		_, use := r.actions.AgyUse(r.ctx, caller, contract.AgyUseRequest{Account: "new"})
		_, active := r.actions.AgyImport(r.ctx, caller, contract.AgyImportRequest{Label: "new", File: "missing", Active: true})
		for _, p := range []*contract.Error{seed, use, active} {
			if p == nil || p.Code != want {
				t.Fatal(caller, p)
			}
		}
	}
	if rows(t, r.st, "SELECT count(*) FROM agy_account") != 0 {
		t.Fatal("created a legacy account switch")
	}
	if accounts, err := r.st.AgyAccounts(r.ctx); err != nil || len(accounts) != 0 {
		t.Fatal(accounts, err)
	}
}

func TestLegacyAgySwitchDoesNotControlImportOrRemoval(t *testing.T) {
	r := newUseRig(t)
	sqlExec(t, r.st, "UPDATE agy_account SET held=1,target=?,stuck_host='node'", r.new)
	listed, problem := r.actions.AccountsList(r.ctx, owner, contract.AccountsListRequest{})
	if problem != nil || listed.AgySwitch != nil {
		t.Fatal(listed, problem)
	}
	for _, a := range listed.Accounts {
		if a.Active {
			t.Fatal("legacy sign-in shown active", a.ID)
		}
	}
	writeFile(t, filepath.Join(r.layout.HostAgyAccounts(), "separate"), tokNew)
	out, problem := r.actions.AgyImport(r.ctx, owner, contract.AgyImportRequest{Label: "Fresh", File: "separate"})
	if problem != nil || file(r.layout.HostAgyToken(string(out.Account))) != tokNew {
		t.Errorf("import: %v", problem)
	}
	for _, id := range []contract.AccountID{r.old, r.new} {
		if _, p := r.actions.AccountsRemove(r.ctx, owner, contract.AccountsRemoveRequest{AccountID: id}); p != nil {
			t.Errorf("remove stale account: %v", p)
		}
		if _, err := os.Stat(r.layout.HostAgyToken(string(id))); !os.IsNotExist(err) {
			t.Errorf("token not removed: %v", err)
		}
	}
	if file(mainToken(r.layout)) != tokOld {
		t.Fatal("changed main sign-in")
	}
}

func TestAgyRemovalProtectsPublishedAttemptAndLiveAccounts(t *testing.T) {
	r := newUseRig(t)
	// Give the historical row no reference to either sign-in.
	sqlExec(t, r.st, "UPDATE agy_account SET active='',held=1,target='other'")
	old := storetest.Activate(t, r.st, contract.ProviderAgy, r.old)
	refuse := func(id contract.AccountID, token string) {
		t.Helper()
		if _, p := r.actions.AccountsRemove(r.ctx, owner, contract.AccountsRemoveRequest{AccountID: id}); p == nil || p.Code != contract.ErrConflict || file(r.layout.HostAgyToken(string(id))) != token {
			t.Fatalf("account in use: %v", p)
		}
	}
	refuse(r.old, tokOld)
	_, attempt, err := r.st.BeginProviderSwitch(r.ctx, store.LegacyRoutes{}, contract.ProviderAgy, r.new, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	refuse(r.new, tokNew)
	if err := r.st.CloseProviderRoute(r.ctx, attempt, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.ProviderRuntimeStopped(r.ctx, old, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.ProviderRuntimeStarting(r.ctx, attempt, time.Now()); err != nil {
		t.Fatal(err)
	}
	refuse(r.old, tokOld)
	refuse(r.new, tokNew)
}

func TestImportFileAndUnsafeNames(t *testing.T) {
	r := newAgyRig(t)
	ctx, layout := r.ctx, r.layout
	writeFile(t, mainToken(layout), tokNew)
	first := filepath.Join(layout.HostAgyAccounts(), "first.oauth-token.bak")
	writeFile(t, first, tokOld)
	writeFile(t, filepath.Join(layout.HostAgyAccounts(), "secret"), "OUTSIDE")
	// No file: nothing is copied out of main.
	if _, problem := r.actions.AgyImport(ctx, owner, contract.AgyImportRequest{Label: "Main"}); problem == nil || problem.Code != contract.ErrInvalid {
		t.Fatalf("an import with no file: %v", problem)
	}
	if accounts, _ := r.st.AgyAccounts(ctx); len(accounts) != 0 {
		t.Fatalf("an import with no file left %+v", accounts)
	}
	out, problem := r.actions.AgyImport(ctx, owner, contract.AgyImportRequest{Label: " First ", File: "first.oauth-token.bak"})
	if problem != nil || file(layout.HostAgyToken(string(out.Account))) != tokOld {
		t.Fatalf("file import: %v", problem)
	}
	if info, _ := os.Stat(layout.HostAgyToken(string(out.Account))); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	if snapshot, err := r.st.ProviderActivations(ctx); err != nil || len(snapshot.Providers) != 0 {
		t.Fatalf("import activations: %+v %v", snapshot, err)
	}
	accounts, _ := r.st.AgyAccounts(ctx)
	if len(accounts) != 1 || accounts[0].Label != "First" {
		t.Fatalf("accounts %+v", accounts)
	}
	// Names that are not plain names in the accounts folder, a link, a folder and a missing file.
	os.Symlink(filepath.Join(layout.HostAgyAccounts(), "secret"), filepath.Join(layout.HostAgyAccounts(), "link"))
	os.MkdirAll(filepath.Join(layout.HostAgyAccounts(), "dir"), 0o700)
	for _, name := range []string{"../first.oauth-token.bak", "main/antigravity-acp/antigravity-oauth-token", "/etc/passwd", "a\\b", ".", "..", "link", "dir", "missing", "x\x00y"} {
		if _, problem := r.actions.AgyImport(ctx, owner, contract.AgyImportRequest{Label: "X", File: name}); problem == nil {
			t.Fatalf("%q was imported", name)
		}
	}
	if accounts, _ := r.st.AgyAccounts(ctx); len(accounts) != 1 {
		t.Fatalf("a refused import left an account: %+v", accounts)
	}
	if left, _ := filepath.Glob(filepath.Join(layout.HostAgyTokens(), ".copy-*")); len(left) != 0 {
		t.Fatalf("half copies left: %v", left)
	}
	if _, problem := r.actions.AgyImport(ctx, contract.Principal{Kind: contract.PrincipalSession}, contract.AgyImportRequest{Label: "X", File: "first.oauth-token.bak"}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("a session imported: %v", problem)
	}
}

// A name may be a sign-in folder such as accounts/second: its antigravity-acp/antigravity-oauth-token is taken, whole. A link at the name, at
// the inner folder or at the file, a folder with no token, and a token that is a folder are refused with nothing left behind.
func TestImportFolderAndItsLinks(t *testing.T) {
	r := newAgyRig(t)
	ctx, layout := r.ctx, r.layout
	accounts := layout.HostAgyAccounts()
	rel := filepath.Join("antigravity-acp", "antigravity-oauth-token")
	writeFile(t, filepath.Join(accounts, "second", rel), tokNew)
	writeFile(t, filepath.Join(accounts, "second", "antigravity-acp", "conversations", "c"), "NOT-A-TOKEN")
	out, problem := r.actions.AgyImport(ctx, owner, contract.AgyImportRequest{Label: "Second", File: "second"})
	if problem != nil || file(layout.HostAgyToken(string(out.Account))) != tokNew {
		t.Fatalf("folder import: %v", problem)
	}
	if info, _ := os.Stat(layout.HostAgyToken(string(out.Account))); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	if accounts, _ := r.st.AgyAccounts(ctx); len(accounts) != 1 {
		t.Fatalf("accounts %+v", accounts)
	}
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, rel), "OUTSIDE")
	// The name is a link to a sign-in folder.
	os.Symlink(outside, filepath.Join(accounts, "linkdir"))
	// The inner folder is a link.
	os.MkdirAll(filepath.Join(accounts, "inner"), 0o700)
	os.Symlink(filepath.Join(outside, "antigravity-acp"), filepath.Join(accounts, "inner", "antigravity-acp"))
	// The file is a link.
	writeFile(t, filepath.Join(accounts, "filelink", "x"), "x")
	os.MkdirAll(filepath.Join(accounts, "filelink", "antigravity-acp"), 0o700)
	os.Symlink(filepath.Join(outside, rel), filepath.Join(accounts, "filelink", rel))
	// A folder with no token, and a token that is a folder.
	os.MkdirAll(filepath.Join(accounts, "empty", "antigravity-acp"), 0o700)
	os.MkdirAll(filepath.Join(accounts, "dirtoken", rel), 0o700)
	// main is the folder boxes write: refused by name, whatever it holds, with the plain message.
	writeFile(t, mainToken(layout), tokNew)
	if _, problem := r.actions.AgyImport(ctx, owner, contract.AgyImportRequest{Label: "Main", File: "main"}); problem == nil || problem.Code != contract.ErrInvalid || !strings.Contains(problem.Message, "main is the folder boxes write") {
		t.Fatalf("main was accepted: %v", problem)
	}
	for _, name := range []string{"linkdir", "inner", "filelink", "empty", "dirtoken", "nodir"} {
		if _, problem := r.actions.AgyImport(ctx, owner, contract.AgyImportRequest{Label: "X", File: name}); problem == nil {
			t.Fatalf("%q was imported", name)
		}
	}
	if accounts, _ := r.st.AgyAccounts(ctx); len(accounts) != 1 {
		t.Fatalf("a refused import left an account: %+v", accounts)
	}
	if left, _ := filepath.Glob(filepath.Join(layout.HostAgyTokens(), ".copy-*")); len(left) != 0 {
		t.Fatalf("half copies left: %v", left)
	}
}

// The sentinel in a token is in no event, no status and no output; it exists in token files only.
func TestNoTokenTextReachesAnEventOrAResponse(t *testing.T) {
	r := newUseRig(t)
	writeFile(t, filepath.Join(r.layout.HostAgyAccounts(), "x.bak"), tokNew)
	imported, _ := r.actions.AgyImport(r.ctx, owner, contract.AgyImportRequest{Label: "x", File: "x.bak"})
	listed, _ := r.actions.AccountsList(r.ctx, owner, contract.AccountsListRequest{})
	events, _ := r.st.OwnerEvents(r.ctx, 0, 1000)
	raw, _ := json.Marshal([]any{imported, listed, events})
	for _, s := range []string{tokOld, tokNew, "SENTINEL"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Fatalf("%q reached a response or event", s)
		}
	}
}

// mainToken is the sign-in inside main, which the fake host stands in for.
func mainToken(l box.Layout) string {
	return filepath.Join(l.HostAgyAccount(), "antigravity-acp", "antigravity-oauth-token")
}
