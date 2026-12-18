package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/agylogin"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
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
	if _, _, err := r.st.BeginQuotaSwitch(r.ctx, first, "b", time.Time{}, time.Now()); !errors.Is(err, store.ErrAdmissionStale) {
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
	storetest.Hold(t, r.st, second)
	target.PauseReason = denied
	if _, _, err := r.st.BeginQuotaSwitch(r.ctx, second, "a", time.Time{}, time.Now()); !errors.Is(err, store.ErrAdmissionStale) {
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

// Settle through the isolated worker route. No model or compute process
// is needed: the only compute call before settlement asks for leftover jobs.
func failACPQuota(t *testing.T, r *gateRig, harness contract.Harness) private.Activation {
	t.Helper()
	s := r.actions.service
	if err := r.st.NoteBoxHello(r.ctx, "b1", contract.BoxHelloRequest{Workspace: "compute", Conversations: true, ComputeOnly: true}, ""); err != nil {
		t.Fatal(err)
	}
	if harness == contract.HarnessAgy {
		sqlExec(t, r.st, "UPDATE sessions SET profile='gem' WHERE id='s1'")
	}
	wakeSession(t, s, r.ctx, "r", "s1")
	snap, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := snap.Providers[acpProvider(harness)].Activation
	plan := store.ConversationPlan{Admission: store.Admission{Activation: a, Revision: snap.Revision}, Binding: store.ConversationBinding{Activation: a, Harness: harness}}
	start, err := s.engineEvent("r", contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	var d store.SessionDispatch
	if harness == contract.HarnessAgy {
		d, err = s.dispatchConversation(contract.WithComputeCoreReady(r.ctx, true), "s1", "denied", start, false, false, "")
	} else {
		d, err = r.st.DispatchConversation(r.ctx, "s1", "denied", start, false, false, plan)
	}
	if err != nil || d.Turn == "" {
		t.Fatal(d.Turn, err)
	}
	c := private.Conversation{Session: "s1", Room: "r", Workspace: "compute", Generation: d.Conversation.Generation, Activation: a, Model: d.Conversation.Model}
	if err := r.st.GrantRuntimeContext(r.ctx, c, d.Turn); err != nil {
		t.Fatalf("grant: %v", err)
	}
	if err := r.st.RuntimeDeliveryDone(r.ctx, c, d.Turn, d.Inputs[0].Seq); err != nil {
		t.Fatal(err)
	}
	done := make(chan *contract.Error, 1)
	go func() {
		_, p := s.RuntimeTurnOutput(r.ctx, c, contract.TurnOutputRequest{Turn: d.Turn, Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, ModelRetryAfterSeconds: 3600})
		done <- p
	}()
	waitFor(t, func() bool { return s.computePending("s1") == 1 })
	s.computeCalls.mu.Lock()
	var jobs string
	for _, p := range s.computeCalls.sessions["s1"].pending {
		jobs = p.call.ID
	}
	s.computeCalls.mu.Unlock()
	if _, p := s.ComputeAnswer(r.ctx, boxCaller("s1"), contract.ComputeAnswerRequest{ID: jobs}); p != nil {
		t.Fatal(p)
	}
	if p := <-done; p != nil {
		t.Fatal(p)
	}
	if rows(t, r.st, "SELECT count(*) FROM agy_limits WHERE account=?", a.Account) != 1 || rows(t, r.st, "SELECT count(*) FROM model_retry_inputs WHERE activation=? AND due>?", a.Generation, s.now().UnixMilli()) != 1 {
		t.Fatal("failed worker didn't park its work")
	}
	return a
}

func agyQuotaRig(t *testing.T) (*gateRig, contract.AccountID, string, *time.Time) {
	t.Helper()
	r, id := newAgyGateRig(t)
	s := r.actions.service
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	if _, p := r.activate(id); p != nil {
		t.Fatal(p)
	}
	if err := r.st.SetSessionAccountPin(r.ctx, "s4", id); err != nil {
		t.Fatal(err)
	}
	const other = "agy_other"
	if err := r.st.AddAgyAccount(r.ctx, other, "other", time.Now()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, s.layout.HostAgyToken(other), "other")
	binary := s.layout.HostAgyBinary()
	writeFile(t, binary, `#!/bin/sh
account=target
if grep -q SENTINEL "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"; then account=source; fi
echo $account >> "$0.reads"
if test -e "$0.$account.unavailable"; then exit 1; fi
weekly=0.75
reset=2099-01-01T00:00:00Z
if test -e "$0.$account.spent"; then weekly=0; fi
if test -e "$0.$account.reset"; then reset=$(cat "$0.$account.reset"); fi
cat <<EOF
{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"buckets":[
 {"id":"gemini-weekly","window":"weekly","remaining_fraction":$weekly,"reset_time":"$reset"},
 {"id":"gemini-5h","window":"5h","remaining_fraction":0.652,"reset_time":"2099-01-01T00:00:00Z"},
 {"id":"3p-5h","window":"5h","remaining_fraction":0,"reset_time":"2099-01-01T00:00:00Z"}
]}]}}}
EOF
`)
	if err := os.Chmod(binary, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Millisecond)
	s.now = func() time.Time { return now }
	r.actions.SetAgyLogin(agylogin.New(agylogin.Config{Layout: s.layout, Now: s.now}))
	if err := r.st.AddSubscription(r.ctx, contract.Subscription{ID: store.DefaultSubscriptionID("r"), Scope: contract.ScopeRoom, Room: "r", On: []contract.EventType{"notice.posted"}, Wake: "s3"}, now); err != nil {
		t.Fatal(err)
	}
	return r, id, binary, &now
}

func TestAgyQuotaTransferConfirmsWeeklyExhaustionAfterDenial(t *testing.T) {
	r, id, binary, now := agyQuotaRig(t)
	const other = "agy_other"
	if usage, ok, fresh := r.actions.agy.ReadUsage(r.ctx, id); !ok || !fresh || usage.Cause != contract.UsageOK {
		t.Fatal("unexpected initial usage")
	}
	*now = now.Add(time.Second)
	writeFile(t, binary+".source.spent", "")
	if err := r.actions.checkQuota(r.ctx); err != nil || len(r.runtimes.calls) != 1 {
		t.Fatal("meter alone moved account", err)
	}
	first := failACPQuota(t, r, contract.HarnessAgy)
	sqlExec(t, r.st, "INSERT INTO agy_limits(account,until) VALUES(?,?)", other, time.Now().Add(time.Hour).UnixMilli())
	if err := r.actions.checkQuota(r.ctx); err != nil || file(binary+".reads") != "source\n" {
		t.Fatal("read remote usage with no eligible alternative", err)
	}
	if err := r.st.ClearACPLimit(r.ctx, other, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.actions.checkQuota(r.ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.admit("s4"); got.Hold != contract.ProviderHoldPinConflict || r.runtimes.names[first.Provider].Account != other {
		t.Fatal(got, r.runtimes.calls)
	}
	if rows(t, r.st, "SELECT count(*) FROM agy_limits WHERE account=?", id) != 1 || rows(t, r.st, "SELECT count(*) FROM model_retry_inputs WHERE due<=?", now.UnixMilli()) != 1 {
		t.Fatal("missing old hold or retry")
	}
}

func TestVibeQuotaTransferKeepsSpentAccountsAndOtherProvidersParked(t *testing.T) {
	r, id, other := newVibeGateRig(t)
	if _, p := r.activate(id); p != nil {
		t.Fatal(p)
	}
	first := failACPQuota(t, r, contract.HarnessVibe)
	deadline := time.Now().Add(time.Hour).UnixMilli()
	sqlExec(t, r.st, "INSERT INTO agy_limits(account,until) VALUES(?,?)", other, deadline)
	sqlExec(t, r.st, "INSERT INTO model_retry_inputs(session,seq,due,attempts,agy,activation) VALUES('s2',999,?,1,1,0)", deadline)
	if err := r.actions.checkQuota(r.ctx); err != nil || len(r.runtimes.calls) != 1 {
		t.Fatal("both accounts spent", err)
	}
	limits, err := r.st.ACPLimits(r.ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.st.BeginQuotaSwitch(r.ctx, first, other, limits[id].DeniedAt, time.Now()); !errors.Is(err, store.ErrAdmissionStale) {
		t.Fatal("accepted newly limited target", err)
	}
	if _, p := r.actions.AccountsResume(r.ctx, owner, contract.AccountsResumeRequest{AccountID: other}); p != nil {
		t.Fatal(p)
	}
	if err := r.actions.checkQuota(r.ctx); err != nil {
		t.Fatal(err)
	}
	second := r.runtimes.names[first.Provider]
	if second.Account != other || second.Generation <= first.Generation {
		t.Fatal(r.runtimes.calls)
	}
	if rows(t, r.st, "SELECT count(*) FROM model_retry_inputs WHERE due=? AND session='s2'", deadline) != 1 {
		t.Fatal("Vibe woke Antigravity")
	}
	if err := r.st.WakeModelRetries(r.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	snap, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	plan := store.ConversationPlan{Admission: store.Admission{Activation: second, Revision: snap.Revision}, Binding: store.ConversationBinding{Activation: second, Harness: contract.HarnessVibe}}
	start, err := r.actions.service.engineEvent("r", contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	d, err := r.st.DispatchConversation(r.ctx, "s1", "retry", start, false, false, plan)
	if err != nil || d.Turn != "retry" || !strings.Contains(d.Conversation.Recovery, "dyna transcript --limit 5") {
		t.Fatalf("retry: %+v %v", d, err)
	}
	sqlExec(t, r.st, "INSERT INTO agy_limits(account,until) VALUES(?,?)", other, deadline)
	if err := r.actions.checkQuota(r.ctx); err != nil || r.runtimes.names[first.Provider] != second {
		t.Fatal("returned to spent account", err)
	}
	if err := r.st.ClearACPLimit(r.ctx, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.ClearACPLimit(r.ctx, other, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.st.BeginQuotaSwitch(r.ctx, second, id, time.Time{}, time.Now()); !errors.Is(err, store.ErrAdmissionStale) {
		t.Fatal("accepted cleared denial", err)
	}
}

func TestAgyQuotaTransferRechecksAfterDenial(t *testing.T) {
	for _, lag := range []string{"headroom", "source", "target"} {
		t.Run(lag, func(t *testing.T) {
			r, id, binary, now := agyQuotaRig(t)
			s := r.actions.service
			first := failACPQuota(t, r, contract.HarnessAgy)
			if lag == "target" {
				writeFile(t, binary+".source.spent", "")
			}
			if lag != "headroom" {
				writeFile(t, binary+"."+lag+".unavailable", "")
			}
			check := func() {
				t.Helper()
				if err := r.actions.checkQuota(r.ctx); err != nil {
					t.Fatal(err)
				}
			}
			check()
			if r.runtimes.names[first.Provider] != first {
				t.Fatal("switched without confirmation")
			}
			if lag != "headroom" {
				if err := os.Remove(binary + "." + lag + ".unavailable"); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, binary+".source.spent", "")
			*now = now.Add(10 * time.Second)
			check()
			second := r.runtimes.names[first.Provider]
			if second.Account == id || second.Generation <= first.Generation {
				t.Fatalf("still waiting on cached %s after meter recovered: %q", lag, file(binary+".reads"))
			}
			*now = now.Add(17 * time.Second)
			if _, err := r.st.DispatchEvents(r.ctx, 100); err != nil {
				t.Fatal(err)
			}
			if rows(t, r.st, "SELECT count(*) FROM deliveries WHERE to_id='s3' AND wake=1") != 0 {
				t.Fatal("quota notice woke root during automatic recovery")
			}
			if err := r.st.WakeModelRetries(r.ctx, *now); err != nil {
				t.Fatal(err)
			}
			start, err := s.engineEvent("r", contract.TurnStarted{})
			if err != nil {
				t.Fatal(err)
			}
			d, err := s.dispatchConversation(contract.WithComputeCoreReady(r.ctx, true), "s1", "retry", start, false, false, "")
			if err != nil || d.Turn != "retry" || d.Conversation.Activation != second || d.Conversation.Harness != contract.HarnessAgy || !strings.Contains(d.Conversation.Recovery, "dyna transcript --limit 5") || len(d.Inputs) != 1 || !d.Inputs[0].Consumed {
				t.Fatalf("wrong retry: %+v %v", d, err)
			}
		})
	}
}

func TestAgyQuotaPendingNoticeAndBoundedChecks(t *testing.T) {
	for _, state := range []string{"model-only", "unreachable", "spent alternative", "no alternative"} {
		t.Run(state, func(t *testing.T) {
			r, id, binary, now := agyQuotaRig(t)
			start := *now
			switch state {
			case "unreachable":
				writeFile(t, binary+".source.unavailable", "")
			case "spent alternative":
				writeFile(t, binary+".source.spent", "")
				writeFile(t, binary+".target.spent", "")
			case "no alternative":
				sqlExec(t, r.st, "INSERT INTO agy_limits(account,until) VALUES('agy_other',?)", now.Add(time.Hour).UnixMilli())
			}
			first := failACPQuota(t, r, contract.HarnessAgy)
			for sec := 0; sec <= 910; sec += 10 {
				*now = start.Add(time.Duration(sec) * time.Second)
				if err := r.actions.checkQuota(r.ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := r.st.DispatchEvents(r.ctx, 100); err != nil {
					t.Fatal(err)
				}
				want := 0
				if sec >= 120 {
					want = 1
				}
				if got := rows(t, r.st, "SELECT count(*) FROM deliveries WHERE to_id='s3' AND wake=1"); got != want {
					t.Fatalf("after %ds root got %d wakes, want %d", sec, got, want)
				}
				if r.runtimes.names[first.Provider] != first {
					t.Fatal("switched without an eligible pair")
				}
				if err := r.st.WakeModelRetries(r.ctx, *now); err != nil {
					t.Fatal(err)
				}
				if rows(t, r.st, "SELECT count(*) FROM agy_limits WHERE account=?", id) != 1 || rows(t, r.st, `SELECT count(*) FROM model_retry_inputs m JOIN deliveries d ON d.seq=m.seq AND d.to_id=m.session
 WHERE m.session='s1' AND m.due=? AND d.state='pending' AND d.wake=0`, start.Add(time.Hour).UnixMilli()) != 1 {
					t.Fatalf("released the failed input before its reset at +%ds", sec)
				}
			}
			want := "source\n"
			if state == "spent alternative" {
				want += "target\n"
			}
			if state == "no alternative" {
				want = ""
			}
			if got := file(binary + ".reads"); got != strings.Repeat(want, 8) {
				t.Fatalf("unexpected probes: %q", got)
			}
		})
	}
}

func TestAgyQuotaLateExhaustionAtFiveMinutes(t *testing.T) {
	r, _, binary, now := agyQuotaRig(t)
	first := failACPQuota(t, r, contract.HarnessAgy)
	*now = now.Add(2 * time.Minute)
	if err := r.actions.checkQuota(r.ctx); err != nil || r.runtimes.names[first.Provider] != first {
		t.Fatal("switched on primary headroom", err)
	}
	writeFile(t, binary+".source.spent", "")
	*now = now.Add(3 * time.Minute)
	if err := r.actions.checkQuota(r.ctx); err != nil || r.runtimes.names[first.Provider].Account != "agy_other" {
		t.Fatal("missed the late primary exhaustion", err)
	}
}

func TestAgyQuotaDashboardAndExplicitProfileChange(t *testing.T) {
	r, id, binary, now := agyQuotaRig(t)
	s := r.actions.service
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	first := failACPQuota(t, r, contract.HarnessAgy)
	*now = now.Add(time.Second)
	for range 2 {
		if got := r.actions.AgyQuotas(r.ctx); len(got) != 2 {
			t.Fatal(got)
		}
	}
	if got := file(binary + ".reads"); got != "source\ntarget\n" || rows(t, r.st, "SELECT count(*) FROM agy_limits WHERE account=?", id) != 1 {
		t.Fatal("dashboard raced the new hold", got)
	}
	if err := r.actions.checkQuota(r.ctx); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(26 * time.Second)
	if _, err := r.st.DispatchEvents(r.ctx, 100); err != nil {
		t.Fatal(err)
	}
	if rows(t, r.st, "SELECT count(*) FROM deliveries WHERE to_id='s3' AND wake=1") != 0 {
		t.Fatal("woke root before recovery")
	}
	if _, p := s.SessionSetProfile(r.ctx, owner, contract.SessionSetProfileRequest{Session: "s1", Profile: "opus"}); p != nil {
		t.Fatal(p)
	}
	writeFile(t, binary+".source.spent", "")
	if err := r.actions.checkQuota(r.ctx); err != nil {
		t.Fatal(err)
	}
	if r.runtimes.names[first.Provider] == first {
		t.Fatal("delayed transfer")
	}
	*now = now.Add(store.InputBatchWindow)
	if err := r.st.WakeModelRetries(r.ctx, *now); err != nil {
		t.Fatal(err)
	}
	start, err := s.engineEvent("r", contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.dispatchConversation(contract.WithComputeCoreReady(r.ctx, true), "s1", "retry", start, false, false, "")
	if err != nil || d.Turn != "retry" || d.Conversation.Activation.Provider != contract.ProviderAnthropic {
		t.Fatalf("overrode explicit profile: %+v %v", d, err)
	}
}

func TestAgyQuotaNoAlternativeDashboardRecovery(t *testing.T) {
	r, id, binary, now := agyQuotaRig(t)
	if err := r.st.RemoveAgyAccount(r.ctx, "agy_other"); err != nil {
		t.Fatal(err)
	}
	failACPQuota(t, r, contract.HarnessAgy)
	writeFile(t, binary+".source.spent", "")
	r.actions.AgyQuotas(r.ctx)
	if err := os.Remove(binary + ".source.spent"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(5*time.Minute - time.Second)
	r.actions.AgyQuotas(r.ctx)
	if file(binary+".reads") != "source\n" || rows(t, r.st, "SELECT count(*) FROM agy_limits WHERE account=?", id) != 1 {
		t.Fatal("re-read or released within five minutes")
	}
	*now = now.Add(time.Second)
	if err := r.actions.checkQuota(r.ctx); err != nil || file(binary+".reads") != "source\n" {
		t.Fatal("unnecessary automatic probe", err)
	}
	r.actions.AgyQuotas(r.ctx)
	if file(binary+".reads") != "source\nsource\n" || rows(t, r.st, "SELECT count(*) FROM agy_limits WHERE account=?", id) != 0 || rows(t, r.st, "SELECT count(*) FROM model_retry_inputs WHERE due<=?", now.UnixMilli()) != 1 || len(r.runtimes.calls) != 1 {
		t.Fatal("fresh headroom didn't release the waiting session in place")
	}
}

func TestAgyQuotaHeldSwitchNotifiesOriginalRoom(t *testing.T) {
	for _, mode := range []string{"start failed", "already waiting", "restart", "manual"} {
		t.Run(mode, func(t *testing.T) {
			r, _, binary, now := agyQuotaRig(t)
			current := failACPQuota(t, r, contract.HarnessAgy)
			want := 1
			if mode == "already waiting" {
				*now = now.Add(2 * time.Minute)
				if err := r.actions.checkQuota(r.ctx); err != nil {
					t.Fatal(err)
				}
				*now = now.Add(3 * time.Minute)
				want++
			}
			writeFile(t, binary+".source.spent", "")
			switch mode {
			case "restart":
				r.runtimes.crashAt = "before start agy_other"
				done := make(chan struct{})
				go func() { defer close(done); r.actions.checkQuota(r.ctx) }()
				<-done
				if !r.runtimes.crashed {
					t.Fatal("missed simulated crash")
				}
				// Recovery must still identify the attempt if the limit has expired.
				*now = now.Add(2 * time.Hour)
				if err := r.st.WakeModelRetries(r.ctx, *now); err != nil {
					t.Fatal(err)
				}
			case "manual":
				r.runtimes.failStart = true
				if _, p := r.activate("agy_other"); p == nil {
					t.Fatal("expected manual failure")
				}
				want = 0
			default:
				r.runtimes.failStart = true
				if err := r.actions.checkQuota(r.ctx); err == nil {
					t.Fatal("expected automatic switch failure")
				}
			}
			if mode == "start failed" {
				// A later, unrelated manual attempt is not another automatic failure.
				if _, p := r.activate("agy_other"); p == nil {
					t.Fatal("expected manual failure after the automatic failure")
				}
			}
			for range 2 {
				if _, err := r.actions.RecoverProviderSwitches(r.ctx); err != nil {
					t.Fatal(err)
				}
				if err := r.actions.checkQuota(r.ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := r.st.DispatchEvents(r.ctx, 100); err != nil {
					t.Fatal(err)
				}
			}
			snap, err := r.st.ProviderActivations(r.ctx)
			if err != nil || snap.Providers[current.Provider].State != contract.ProviderHeld {
				t.Fatal("wrong switch state", snap, err)
			}
			if got := rows(t, r.st, "SELECT count(*) FROM deliveries WHERE to_id='s3' AND wake=1"); got != want {
				t.Fatalf("got %d wakes, want %d", got, want)
			}
			if want > 0 {
				limits, err := r.st.ACPLimits(r.ctx, *now)
				if err != nil || limits[current.Account].NoticePending {
					t.Fatal("left a waiting notice behind", limits, err)
				}
				var text string
				if err := r.st.Read().QueryRow(`SELECT json_extract(body,'$.text') FROM events WHERE type='notice.posted' ORDER BY seq DESC LIMIT 1`).Scan(&text); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(text, "Antigravity") || !strings.Contains(text, "held") || !strings.Contains(text, "dyna account list --runtimes") || strings.Contains(text, "retry automatically") || strings.Contains(text, "agy_other") || strings.Contains(text, "fixture") {
					t.Fatal("unsafe or unhelpful notice", text)
				}
			}
		})
	}
}

func TestAgyQuotaTargetResetNeedsObservedHeadroom(t *testing.T) {
	r, _, binary, now := agyQuotaRig(t)
	first := failACPQuota(t, r, contract.HarnessAgy)
	writeFile(t, binary+".source.spent", "")
	writeFile(t, binary+".target.spent", "")
	*now = now.Add(30 * time.Second)
	writeFile(t, binary+".target.reset", now.Add(5*time.Second).Format(time.RFC3339))
	for _, step := range []time.Duration{0, 10 * time.Second} {
		*now = now.Add(step)
		if err := r.actions.checkQuota(r.ctx); err != nil || r.runtimes.names[first.Provider] != first {
			t.Fatal("a reset alone cannot prove headroom", err)
		}
	}
	if got := file(binary + ".reads"); got != "source\ntarget\n" {
		t.Fatal("additional probes between rechecks", got)
	}
	if err := os.Remove(binary + ".target.reset"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(20 * time.Second)
	if err := r.actions.checkQuota(r.ctx); err != nil || r.runtimes.names[first.Provider] != first {
		t.Fatal("replacement is still spent after reset", err)
	}
	if err := os.Remove(binary + ".target.spent"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	if err := r.actions.checkQuota(r.ctx); err != nil || r.runtimes.names[first.Provider].Account != "agy_other" {
		t.Fatal("fresh target headroom didn't switch", err)
	}
}
