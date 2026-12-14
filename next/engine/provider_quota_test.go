package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

func TestQuotaTransfer(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	a := r.actions
	// The local proxy supplies routing order; no usage reads or external calls.
	dir, err := os.MkdirTemp("", "quota-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	proxy, err := model.NewProxy(dir, t.TempDir(), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var resumed atomic.Bool
	var places atomic.Value
	places.Store(`[ {"auth_index":"z","rank":1},{"auth_index":"b","rank":2} ]`)
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v8/management/routing/status":
			_, _ = w.Write([]byte(`{"providers":{"fixture":` + places.Load().(string) + `}}`))
		case "/dyna/credentials/resume":
			var in struct {
				ID string `json:"id"`
			}
			if json.NewDecoder(req.Body).Decode(&in) != nil || in.ID != "pa" {
				t.Error("wrong credential resumed")
			}
			resumed.Store(true)
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected proxy request %s", req.URL.Path)
			w.WriteHeader(404)
		}
	})}
	go func() { _ = server.Serve(proxy.Listener) }()
	defer server.Close()
	files, err := a.credentials(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range files {
		files[i].Index = files[i].ID[1:]
	}
	a.service.ConfigureAccounts(proxy.Connections("fixture", r.st, time.Now), proxy.Quotas("fixture", r.st, time.Now))
	if err := a.service.ConfigureOperations(r.ctx, map[contract.OpKind]approve.Entry{"accounts.action": a.Entry()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	a.credentials = func(context.Context) ([]model.Credential, error) {
		copy := slices.Clone(files)
		if resumed.Load() {
			copy[0].PauseReason = ""
		}
		return copy, nil
	}
	source, target := &files[0], &files[1]
	const denied = "quota_reached"
	check := func(want ...string) {
		t.Helper()
		if err := a.checkQuota(r.ctx); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(r.runtimes.calls, want) {
			t.Fatalf("runtime calls %v; want %v", r.runtimes.calls, want)
		}
	}
	source.PauseReason = denied
	check() // never first activation
	if _, problem := r.activate("a"); problem == nil {
		t.Fatal("manual confirmation ignored quota hold")
	}
	source.PauseReason = ""
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	first := r.admit("s1").Activation
	for _, reason := range []string{"", "cooldown", "unavailable", "insufficient_balance"} {
		source.PauseReason = reason
		check("start a")
	}
	source.PauseReason = denied
	source.State = model.CredentialFailed // the refusal itself can affect status
	check("start a")                      // b denies room r; z isn't the same provider
	if err := r.st.SetAccountRooms(r.ctx, "b", nil, nil); err != nil {
		t.Fatal(err)
	}
	target.State = model.CredentialExpired
	check("start a")
	target.State = model.CredentialConnected
	target.Models = []string{"unrelated"}
	check("start a")
	target.Models = source.Models
	target.PauseReason = denied
	check("start a")
	target.PauseReason = ""
	for _, place := range []string{`[]`, `[{"auth_index":"b","rank":1,"spent":true}]`, `[{"auth_index":"b","rank":1,"gated":true}]`} {
		places.Store(place)
		check("start a")
	}
	places.Store(`[{"auth_index":"b","rank":1}]`)
	// A clear after the first observation wins over the pending check.
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	clearHold := func() {
		t.Helper()
		if _, problem := a.AccountsResume(r.ctx, owner, contract.AccountsResumeRequest{AccountID: "a"}); problem != nil || !resumed.Load() {
			t.Fatalf("clear hold: %+v", problem)
		}
	}
	clearHold()
	if err := a.transferQuota(r.ctx, first); err != nil {
		t.Fatal(err)
	}
	check("start a")
	resumed.Store(false)
	if err := r.st.SetSessionAccountPin(r.ctx, "s2", "a"); err != nil {
		t.Fatal(err)
	}
	check("start a", "stop a", "start b")
	second := r.admit("s1").Activation
	if second.Provider != first.Provider || second.Account != "b" || second.Generation <= first.Generation || r.admit("s2").Hold != contract.ProviderHoldPinConflict {
		t.Fatalf("wrong activation or pin: %+v -> %+v", first, second)
	}
	if _, _, err := r.st.BeginQuotaSwitch(r.ctx, first, "b", time.Now()); !errors.Is(err, store.ErrAdmissionStale) {
		t.Fatalf("stale denial began switch: %v", err)
	}
	deadline := time.Now().Add(time.Hour).UnixMilli()
	if err := r.st.Write(r.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO model_retry_inputs(session,seq,due,attempts,agy,activation) VALUES('s1',1,?,1,0,?)`, deadline, second.Generation)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	clearHold() // inactive account is eligible again; no switch back
	var due int64
	if err := r.st.Read().QueryRow(`SELECT due FROM model_retry_inputs WHERE session='s1'`).Scan(&due); err != nil || due != deadline {
		t.Fatalf("inactive clear woke another account: %d %v", due, err)
	}
	if err := r.st.ResumeAccountRetries(r.ctx, "z", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.Read().QueryRow(`SELECT due FROM model_retry_inputs WHERE session='s1'`).Scan(&due); err != nil || due != deadline {
		t.Fatalf("legacy clear woke active provider: %d %v", due, err)
	}
	if err := r.st.ResumeAccountRetries(r.ctx, "b", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.Read().QueryRow(`SELECT due FROM model_retry_inputs WHERE session='s1'`).Scan(&due); err != nil || due >= deadline {
		t.Fatalf("active clear didn't wake retry: %d %v", due, err)
	}
	check("start a", "stop a", "start b")
	if held, err := r.st.HoldActivation(r.ctx, second, "unconfirmed retirement", time.Now()); err != nil || !held {
		t.Fatal(held, err)
	}
	target.PauseReason = denied
	if _, _, err := r.st.BeginQuotaSwitch(r.ctx, second, "a", time.Now()); !errors.Is(err, store.ErrAdmissionStale) {
		t.Fatalf("held runtime changed: %v", err)
	}
	check("start a", "stop a", "start b")

	// A managed PiG provider without a provider-specific upstream classifier
	// can still have a trusted local admission refusal. Never cross providers.
	if err := r.st.SaveProxyAuth(r.ctx, store.ProxyAuth{ID: "po2", Provider: "openai-compatible-opencode-go", Record: []byte("{}")}, true); err != nil {
		t.Fatal(err)
	}
	if err := r.st.BindAccount(r.ctx, "o2", "po2", contract.ProviderOpencodeGo, "second OpenCode Go"); err != nil {
		t.Fatal(err)
	}
	files = append(files, model.Credential{ID: "po2", Index: "o2", State: model.CredentialConnected, Models: []string{"glm-5.3"}})
	if _, problem := r.activate("o"); problem != nil {
		t.Fatal(problem)
	}
	places.Store(`[{"auth_index":"z","rank":1},{"auth_index":"o2","rank":2}]`)
	files[3].PauseReason = denied
	check("start a", "stop a", "start b", "start o", "stop o", "start o2")
}
