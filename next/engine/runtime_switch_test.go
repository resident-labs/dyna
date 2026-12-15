package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

// Only the container and model are scripted. The worker speaks the provider's
// HTTP/2 protocol, including a stream reset independent of the compute channel.
type switchHost struct {
	fakeRuntimes
	links chan switchLink
}

type switchLink struct {
	activation private.Activation
	generation string
	resumed    bool
	client     *http.Client
}

func (h *switchHost) Serve(ctx context.Context, a private.Activation, _ contract.SessionID, g string, handler http.Handler) error {
	return h.connect(ctx, switchLink{activation: a, generation: g}, handler)
}
func (h *switchHost) Resume(ctx context.Context, a private.Activation, _ contract.SessionID, g string, handler http.Handler) error {
	return h.connect(ctx, switchLink{activation: a, generation: g, resumed: true}, handler)
}
func (*switchHost) Reattach(context.Context, private.Activation, contract.SessionID, string, http.Handler) error {
	return providerhost.ErrCapacity
}
func (*switchHost) Retire(context.Context, private.Activation, contract.SessionID, string) error {
	return nil
}

func (h *switchHost) connect(ctx context.Context, link switchLink, handler http.Handler) error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	client, err := new(net.Dialer).DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		return err
	}
	defer client.Close()
	server, err := listener.Accept()
	if err != nil {
		return err
	}
	defer server.Close()
	stop := context.AfterFunc(ctx, func() { server.Close(); client.Close() })
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); provider.ServeLink(ctx, server, handler) }()
	transport, err := provider.ClientLink(ctx, client)
	if err != nil {
		return err
	}
	link.client = &http.Client{Transport: transport}
	select {
	case h.links <- link:
	case <-ctx.Done():
		return ctx.Err()
	}
	<-done
	return providerhost.ErrDisconnected
}

func TestRuntimeSwitchPreservesDirtyCheckoutAndJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	s, room, _, owner := agySetup(t)
	s.now = time.Now
	sid := startOn(t, s, room, "split", "other", "host")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	host := &switchHost{fakeRuntimes: fakeRuntimes{names: map[contract.AccountProvider]private.Activation{}}, links: make(chan switchLink)}
	actions := s.providerGate
	actions.SetProviderRuntimes(host, contract.HarnessPig)
	var credentials []model.Credential
	for _, id := range []string{"a", "b"} {
		if err := s.store.SaveProxyAuth(ctx, store.ProxyAuth{ID: id, Provider: "codex", Record: []byte("{}")}, true); err != nil {
			t.Fatal(err)
		}
		if err := s.store.BindAccount(ctx, contract.AccountID(id), id, contract.ProviderOpenAI, id); err != nil {
			t.Fatal(err)
		}
		credentials = append(credentials, model.Credential{ID: id, State: model.CredentialConnected, Models: []string{"m", "next"}})
	}
	actions.credentials = func(context.Context) ([]model.Credential, error) { return credentials, nil }
	activate := func(id contract.AccountID) {
		t.Helper()
		if _, p := actions.AccountsActivate(ctx, owner, contract.AccountsActivateRequest{Account: id, Confirm: true}); p != nil {
			t.Fatal(p)
		}
	}
	activate("a")
	if hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil || !hello.ComputeOnly {
		t.Fatalf("compute: %+v %v", hello, p)
	}
	server := api.New(newBoxService(s), nil)
	server.SetConversations(s)
	s.SetRuntime(ctx, ctx, host, server.Conversation)
	box := newComputeBox(t, s, sid, "compute")
	messages, p := testChannel(t, s, ctx, caller)
	if p != nil {
		t.Fatal(p)
	}
	box.serve(ctx, messages)
	var link switchLink
	var start contract.TurnStart
	var remote *compute.Remote
	var stream io.ReadCloser
	var messagesIn *json.Decoder
	openChannel := func() {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna/v1/box/channel", nil)
		resp, err := link.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		stream = resp.Body
		messagesIn = json.NewDecoder(stream)
	}
	receive := func(summary string) {
		t.Helper()
		select {
		case link = <-host.links:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		openChannel()
		var m contract.BoxMessage
		if err := messagesIn.Decode(&m); err != nil {
			t.Fatalf("channel: %v", err)
		}
		var ok bool
		start, ok = m.Body.(contract.TurnStart)
		if !ok || start.Conversation == nil || start.Conversation.Generation != link.generation || link.generation == "" || start.Conversation.Summary != summary {
			t.Fatalf("unexpected dispatch: %+v", m.Body)
		}
		remote = compute.NewRemote(link.client)
	}
	request := func(method contract.Method, body any, want int) {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna/v1/"+string(method), bytes.NewReader(data))
		req.Header.Set(contract.TurnHeader, string(start.Turn))
		req.Header.Set("Content-Type", "application/json")
		resp, err := link.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: %s %+v", method, resp.Status, contract.ReadError(resp.Body))
		}
	}
	post := func(method contract.Method, body any) { t.Helper(); request(method, body, http.StatusOK) }
	call := func(id, name string, args any, dest any) {
		t.Helper()
		result := remote.Call(ctx, toolRequest(start.Turn, id, name, args))
		if err := json.Unmarshal(result.Structured, dest); err != nil || result.Error != "" || result.IsError {
			t.Fatalf("%s: %+v, %v", id, result, err)
		}
	}
	wakeSession(t, s, ctx, room, sid)
	receive("")
	if link.activation.Account != "a" || link.resumed {
		t.Fatalf("first worker: %+v", link)
	}
	first, turn := link, start.Turn
	post(contract.MethodDeliveryDone, contract.DeliveryDoneRequest{Delivery: start.Inputs[0].Delivery})
	command := map[string]string{"command": `set -eu
 git init -q
 echo tracked > notes
 git add notes
 git -c user.name=fixture -c user.email=test@example.invalid commit -qm initial
 echo dirty >> notes
 mkfifo release
 echo ran >> effects
 cat release`}
	ran := make(chan contract.ToolResult, 1)
	go func(r *compute.Remote) { ran <- r.Call(ctx, toolRequest(turn, "run", "bash", command)) }(remote)
	waitFor(t, func() bool { _, err := os.Stat(filepath.Join(box.dir, "effects")); return err == nil })
	if err := remote.StepAside(ctx, turn, contract.Interrupt{Kind: contract.InterruptOwner}); err != nil {
		t.Fatal(err)
	}
	var job shell.Result
	result := <-ran
	if err := json.Unmarshal(result.Structured, &job); err != nil || !job.Running || job.Job == "" {
		t.Fatalf("background: %+v, %v", result, err)
	}
	// Lose the model stream, but not its worker. The same logical tool call
	// on the resumed stream must return its original job, not run again.
	stream.Close()
	receive("")
	if !link.resumed || link.activation != first.activation || link.generation != first.generation || start.Turn != turn {
		t.Fatalf("reconnected to another turn: %+v %+v", link, start)
	}
	var replay shell.Result
	call("run", "bash", command, &replay)
	if replay.Job != job.Job {
		t.Fatalf("reran command: %+v", replay)
	}
	finish := func() {
		t.Helper()
		output := contract.TurnOutputRequest{Turn: start.Turn, Outcome: contract.TurnCompleted, Model: start.Model.ID, Final: "done"}
		post(contract.MethodTurnOutput, output)
		post(contract.MethodTurnOutput, output) // same output after a lost ACK
	}
	// A worker with a queued result is told to finish reading the replay
	// and reconnect before the engine will settle it.
	request(contract.MethodTurnOutput, contract.TurnOutputRequest{Turn: start.Turn, Outcome: contract.TurnCompleted, Model: start.Model.ID, Final: "done"}, http.StatusServiceUnavailable)
	if err := messagesIn.Decode(new(contract.BoxMessage)); err != io.EOF {
		t.Fatalf("expected end of replay, got %v", err)
	}
	stream.Close()
	openChannel()
	finish()
	// The outgoing model is still connected. Only the next generation on
	// this same activation gets its private answer, never a later account.
	profile := contract.Profile{Name: "second", Provider: contract.ModelProviderOpenAI, Model: "next", AllowedModels: []string{"next"}, Thinking: "low"}
	if _, p := s.ProfileSet(ctx, owner, contract.ProfileSetRequest{Profile: profile, Create: true}); p != nil {
		t.Fatal(p)
	}
	if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: profile.Name}); p != nil {
		t.Fatal(p)
	}
	var message contract.BoxMessage
	if err := messagesIn.Decode(&message); err != nil {
		t.Fatal(err)
	}
	ask, ok := message.Body.(contract.HandoffAsk)
	if !ok || ask.Generation != first.generation || ask.Request == "" {
		t.Fatalf("expected a private handoff: %+v", message.Body)
	}
	const summary = "The checkout is dirty. The original job awaits release."
	post(contract.MethodHandoffResult, contract.HandoffResultRequest{Generation: ask.Generation, Request: ask.Request, Summary: summary})
	wakeSession(t, s, ctx, room, sid)
	receive(summary)
	if link.resumed || link.activation != first.activation || link.generation == first.generation || start.Model.ID != profile.Model || s.Stale(sid) {
		t.Fatalf("wrong model transition: %+v %+v", link, start)
	}
	post(contract.MethodDeliveryDone, contract.DeliveryDoneRequest{Delivery: start.Inputs[0].Delivery})
	finish()
	for _, account := range []contract.AccountID{"b", "a"} {
		old, stale := link, remote
		activate(account)
		wakeSession(t, s, ctx, room, sid)
		receive("")
		if link.resumed || link.activation.Account != account || link.activation.Generation <= old.activation.Generation || link.generation == old.generation || link.generation == first.generation {
			t.Fatalf("reused worker: %+v", link)
		}
		if result := stale.Call(ctx, toolRequest(start.Turn, "late", "bash", map[string]string{"command": "echo late >> effects"})); result.Error == "" {
			t.Fatalf("stale link acted: %+v", result)
		}
		post(contract.MethodDeliveryDone, contract.DeliveryDoneRequest{Delivery: start.Inputs[0].Delivery})
		var jobs shell.Jobs
		call("list", "job", shell.JobCall{Action: "list"}, &jobs)
		if len(jobs.Jobs) != 1 || jobs.Jobs[0].Job != job.Job || jobs.Jobs[0].Status != "running" {
			t.Fatalf("lost job: %+v", jobs)
		}
		if account == "b" {
			finish()
		}
	}
	var checkout shell.Result
	call("checkout", "bash", map[string]string{"command": "git status --porcelain -- notes; cat effects; printf survived > release"}, &checkout)
	if checkout.Output != " M notes\nran\n" {
		t.Fatalf("lost checkout or repeated write: %+v", checkout)
	}
	var ended shell.Result
	call("output", "job", shell.JobCall{Action: "output", Job: job.Job}, &ended)
	if ended.Job != job.Job || ended.Running || ended.Output != "survived" || ended.ExitCode == nil || *ended.ExitCode != 0 {
		t.Fatalf("lost job result: %+v", ended)
	}
	finish()
}
