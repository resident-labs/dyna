package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/agylogin"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

func TestAccountActionKeepsSecretOutOfAudit(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	sockDir, err := os.MkdirTemp("/tmp", "dyna-proxy-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	proxy, err := model.NewProxy(sockDir, t.TempDir(), "invented-management-key")
	if err != nil {
		t.Fatal(err)
	}
	secret := "invented-private-api-key"
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dyna/credentials/activate" {
			_, _ = w.Write([]byte("{}"))
			return
		}
		var input struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
			Key      string `json:"key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Key != secret {
			t.Error("fake proxy did not receive the key")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := st.SaveProxyAuth(ctx, store.ProxyAuth{ID: input.ID, Provider: input.Provider, Record: []byte("{}")}, true); err != nil {
			t.Error("fake credential save failed")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"model":"invented"}`))
	})}
	go func() { _ = server.Serve(proxy.Listener) }()
	defer server.Close()
	core := New(st, nil, nil, time.Now)
	actions := NewAccountActions(core, proxy.Connections("invented-management-key", st, time.Now), proxy.Quotas("invented-management-key", st, time.Now))
	if err := core.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"accounts.action": actions.Entry()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	_, problem := actions.AccountsSetKey(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.AccountsSetKeyRequest{Provider: contract.ProviderZAI, Label: "Invented", Key: secret})
	if problem != nil {
		t.Fatal("account action failed")
	}
	events, err := st.OwnerEvents(ctx, 0, 10)
	if err != nil || len(events) != 1 {
		t.Fatal("missing audit event")
	}
	eventJSON, err := json.Marshal(events)
	if err != nil || strings.Contains(string(eventJSON), secret) {
		t.Fatal("audit contained secret")
	}
	var args, card, opResult string
	if err := st.Read().QueryRow("SELECT args,card,result FROM operations WHERE room IS NULL").Scan(&args, &card, &opResult); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(args+card+opResult, secret) {
		t.Fatal("operation contained secret")
	}
}

func TestAccountLimitsOwnerAction(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveProxyAuth(ctx, store.ProxyAuth{ID: "proxy", Provider: "claude", Record: []byte(`{}`)}, true); err != nil {
		t.Fatal(err)
	}
	if err := st.BindAccount(ctx, "account", "proxy", contract.ProviderAnthropic, "label"); err != nil {
		t.Fatal(err)
	}
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','room',0,1,1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	core := New(st, nil, nil, time.Now)
	actions := NewAccountActions(core, nil, nil)
	if err := core.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"accounts.action": actions.Entry()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	req := contract.AccountsSetLimitsRequest{AccountID: "account", Rooms: []contract.RoomID{"r"}}
	if _, problem := actions.AccountsSetLimits(ctx, contract.Principal{Kind: contract.PrincipalSession}, req); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("session: %v", problem)
	}
	if _, problem := actions.AccountsSetLimits(ctx, contract.Principal{Kind: contract.PrincipalOwner}, req); problem != nil {
		t.Fatal(problem)
	}
	ids, err := st.EligibleAccountProxyIDs(ctx, "other")
	if err != nil || len(ids) != 0 {
		t.Fatalf("policy %v %v", ids, err)
	}
	req.Rooms = []contract.RoomID{"missing"}
	if _, problem := actions.AccountsSetLimits(ctx, contract.Principal{Kind: contract.PrincipalOwner}, req); problem == nil {
		t.Fatal("unknown room accepted")
	}
	ids, err = st.EligibleAccountProxyIDs(ctx, "r")
	if err != nil || len(ids) != 1 {
		t.Fatalf("rollback %v %v", ids, err)
	}
}

func TestOAuthImportRejectsSession(t *testing.T) {
	actions := &AccountActions{}
	_, problem := actions.AccountsImportOAuth(context.Background(), contract.Principal{Kind: contract.PrincipalSession}, contract.AccountsImportOAuthRequest{Provider: contract.ProviderKimi, Label: "Example", ExpiresAt: time.Unix(2000000000, 0), Credential: `{"access_token":"invented","refresh_token":"invented"}`})
	if problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatal("session was not denied")
	}
}

func TestAccountsResumeClearsProxyCooldownAndRefusesSignedOut(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveProxyAuth(ctx, store.ProxyAuth{ID: "proxy-ok", Provider: "claude", Record: []byte(`{}`)}, true); err != nil {
		t.Fatal(err)
	}
	if err := st.BindAccount(ctx, "acc-ok", "proxy-ok", contract.ProviderAnthropic, "Active"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProxyAuth(ctx, store.ProxyAuth{ID: "proxy-out", Provider: "claude", Record: []byte(`{}`)}, true); err != nil {
		t.Fatal(err)
	}
	if err := st.BindAccount(ctx, "acc-out", "proxy-out", contract.ProviderAnthropic, "Expired"); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("/tmp", "dyna-proxy-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	proxy, err := model.NewProxy(sockDir, t.TempDir(), "invented-management-key")
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	var resumedID string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dyna/credentials":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"credentials": []map[string]any{
					{"id": "proxy-ok", "auth_index": "idx-ok", "provider": "claude", "state": "connected", "limited_until": until.Format(time.RFC3339), "pause_reason": "cooldown"},
					{"id": "proxy-out", "auth_index": "idx-out", "provider": "claude", "state": "sign_in_expired"},
				},
			})
		case "/dyna/credentials/resume":
			var req struct {
				ID string `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			resumedID = req.ID
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = server.Serve(proxy.Listener) }()
	defer server.Close()

	core := New(st, nil, nil, time.Now)
	actions := NewAccountActions(core, proxy.Connections("invented-management-key", st, time.Now), proxy.Quotas("invented-management-key", st, time.Now))
	if err := core.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"accounts.action": actions.Entry()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}

	listed, problem := actions.AccountsList(ctx, owner, contract.AccountsListRequest{})
	if problem != nil {
		t.Fatal(problem)
	}
	var found bool
	for _, a := range listed.Accounts {
		if a.ID == "acc-ok" {
			found = true
			if a.PauseReason != "cooldown" || a.LimitedUntil == nil || !a.LimitedUntil.Equal(until) {
				t.Fatalf("unexpected pause metadata: %+v", a)
			}
		}
	}
	if !found {
		t.Fatal("acc-ok not listed")
	}

	if _, problem := actions.AccountsResume(ctx, contract.Principal{Kind: contract.PrincipalSession}, contract.AccountsResumeRequest{AccountID: "acc-ok"}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("session not rejected: %v", problem)
	}
	if _, problem := actions.AccountsResume(ctx, owner, contract.AccountsResumeRequest{AccountID: "missing"}); problem == nil || problem.Code != contract.ErrNotFound {
		t.Fatalf("missing not 404: %v", problem)
	}
	if _, problem := actions.AccountsResume(ctx, owner, contract.AccountsResumeRequest{AccountID: "acc-out"}); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("signed-out not rejected with conflict: %v", problem)
	}
	if resumedID != "" {
		t.Fatalf("signed-out account called proxy resume: %q", resumedID)
	}
	if _, problem := actions.AccountsResume(ctx, owner, contract.AccountsResumeRequest{AccountID: "acc-ok"}); problem != nil {
		t.Fatalf("resume failed: %v", problem)
	}
	if resumedID != "proxy-ok" {
		t.Fatalf("resumedID = %q, want proxy-ok", resumedID)
	}
}

func TestAccountsResumeClearsOnlyResumedAccountQuotaCache(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, tc := range []struct {
		account contract.AccountID
		proxyID string
		label   string
	}{
		{"acc-a", "proxy-a", "Account A"},
		{"acc-b", "proxy-b", "Account B"},
	} {
		if err := st.SaveProxyAuth(ctx, store.ProxyAuth{ID: tc.proxyID, Provider: "claude", Record: []byte(`{}`)}, true); err != nil {
			t.Fatal(err)
		}
		if err := st.BindAccount(ctx, tc.account, tc.proxyID, contract.ProviderAnthropic, tc.label); err != nil {
			t.Fatal(err)
		}
	}

	sockDir, err := os.MkdirTemp("/tmp", "dyna-proxy-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	proxy, err := model.NewProxy(sockDir, t.TempDir(), "invented-management-key")
	if err != nil {
		t.Fatal(err)
	}
	var callsA, callsB atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dyna/credentials":
			_, _ = w.Write([]byte(`{"credentials":[{"id":"proxy-a","auth_index":"idx-a","provider":"claude","state":"connected"},{"id":"proxy-b","auth_index":"idx-b","provider":"claude","state":"connected"}]}`))
		case "/v8/management/routing/status":
			_, _ = w.Write([]byte(`{}`))
		case "/v0/management/auth-files/quota":
			switch r.URL.Query().Get("auth_index") {
			case "idx-a":
				callsA.Add(1)
				_, _ = w.Write([]byte(`{"files":[{"auth_index":"idx-a","status_code":200,"windows":[{"kind":"session","utilization":100}]}]}`))
			case "idx-b":
				callsB.Add(1)
				_, _ = w.Write([]byte(`{"files":[{"auth_index":"idx-b","status_code":200,"windows":[{"kind":"session","utilization":15}]}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "/dyna/credentials/resume":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = server.Serve(proxy.Listener) }()
	defer server.Close()

	core := New(st, nil, nil, time.Now)
	quotas := proxy.Quotas("invented-management-key", st, time.Now)
	actions := NewAccountActions(core, proxy.Connections("invented-management-key", st, time.Now), quotas)
	if err := core.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"accounts.action": actions.Entry()}, time.Minute); err != nil {
		t.Fatal(err)
	}

	if _, err := quotas.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := quotas.CachedUsage("acc-a"); !ok {
		t.Fatal("acc-a not cached after Read")
	}
	if _, ok := quotas.CachedUsage("acc-b"); !ok {
		t.Fatal("acc-b not cached after Read")
	}
	if callsA.Load() != 1 || callsB.Load() != 1 {
		t.Fatalf("initial quota calls = (%d, %d), want (1, 1)", callsA.Load(), callsB.Load())
	}

	owner := contract.Principal{Kind: contract.PrincipalOwner}
	if _, problem := actions.AccountsResume(ctx, owner, contract.AccountsResumeRequest{AccountID: "acc-a"}); problem != nil {
		t.Fatalf("resume failed: %v", problem)
	}
	if _, ok := quotas.CachedUsage("acc-a"); ok {
		t.Fatal("resumed account acc-a stayed cached")
	}
	if _, ok := quotas.CachedUsage("acc-b"); !ok {
		t.Fatal("unrelated account acc-b was evicted on resume of acc-a")
	}

	if _, err := quotas.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if callsA.Load() != 2 || callsB.Load() != 1 {
		t.Fatalf("post-resume quota calls = (%d, %d), want (2, 1)", callsA.Load(), callsB.Load())
	}
}

func TestAgyQuotasClearsLimitEarlyWhenGeminiHasHeadroom(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hostData := t.TempDir()
	layout := box.Layout{HostData: hostData}
	if err := os.MkdirAll(filepath.Dir(layout.HostAgyBinary()), 0o700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
cat <<'EOF'
{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.8,"reset_time":"2099-01-01T00:00:00Z"}]}]}}}
EOF
`
	if err := os.WriteFile(layout.HostAgyBinary(), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.HostAgyTokens(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.HostAgyToken("agy_one"), []byte("opaque-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.AddAgyAccount(ctx, "agy_one", "Personal", now); err != nil {
		t.Fatal(err)
	}
	if err := st.ActivateAgyAccount(ctx, "agy_one"); err != nil {
		t.Fatal(err)
	}
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO agy_limits(account,until) VALUES('agy_one',?)", now.Add(48*time.Hour).UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	core := New(st, nil, nil, time.Now)
	core.SetLayout(layout)
	actions := NewAccountActions(core, nil, nil)
	actions.SetAgyLogin(agylogin.New(agylogin.Config{Layout: layout, NewID: store.NewAgyAccountID, Publish: actions.PublishAgy}))

	got := actions.AgyQuotas(ctx)
	if len(got) != 1 || got[0].AccountID != "agy_one" || !got[0].Active || len(got[0].Windows) != 1 {
		t.Fatalf("AgyQuotas = %+v", got)
	}
	limits, err := st.AgyLimits(ctx, now)
	if err != nil || len(limits) != 0 {
		t.Fatalf("expected agy_limits cleared early, got %v %v", limits, err)
	}

	// A cached reading must NOT clear a newly recorded agy_limits row.
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO agy_limits(account,until) VALUES('agy_one',?)", now.Add(48*time.Hour).UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	actions.AgyQuotas(ctx)
	limits, err = st.AgyLimits(ctx, now)
	if err != nil || len(limits) != 1 {
		t.Fatalf("cached reading falsely cleared newly recorded agy_limits: %v %v", limits, err)
	}
}
