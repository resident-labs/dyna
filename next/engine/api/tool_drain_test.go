package api

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/model"
)

// Exercise the shipping HTTP/2 protocol. In particular Remote doesn't send
// the private model-delivery receipt on a tool request.
func drainingLink(t *testing.T, a *API, c Conversation, messages <-chan contract.BoxMessage) (*model.Drain, *http.Client) {
	t.Helper()
	d := model.NewDrain()
	a.SetConversationDrain(d)
	a.SetConversationModelRoute(func(Conversation, Pin) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "done") })
	})
	h := a.Conversation(c, messages, func() {})
	s, peer := net.Pipe()
	go provider.ServeLink(t.Context(), s, h)
	transport, err := provider.ClientLink(t.Context(), peer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { transport.Close() })
	return d, &http.Client{Transport: transport}
}

func workerPost(t *testing.T, client *http.Client, path, body string) *http.Response {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://dyna"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set(contract.TurnHeader, "turn-1")
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestDrainFollowsModelEOFThroughParallelTools(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, service, engine := conversationAPI(t)
		a := New(sessionListService{service}, nil)
		a.SetConversations(engine)
		d, client := drainingLink(t, a, testConversation, nil)
		response := workerPost(t, client, "/model/v1/messages", `{}`)
		done := d.Begin()
		if data, err := io.ReadAll(response.Body); err != nil || string(data) != "done" {
			t.Fatalf("model: %q %v", data, err)
		}
		response.Body.Close()
		synctest.Wait()
		if models, rounds, calls := d.Pending(); models != 0 || rounds != 1 || calls != 0 {
			t.Fatalf("after EOF: %d, %d, %d", models, rounds, calls)
		}
		// The model is completely delivered. Only now does the worker issue its
		// batch, with both workspace tools and a nested direct call.
		remote := compute.NewRemote(client)
		var batch sync.WaitGroup
		for _, name := range []string{"write", "edit", "bash", "mcp__dyna__session"} {
			batch.Go(func() {
				got := remote.Call(t.Context(), contract.ToolRequest{Turn: "turn-1", Call: name, Root: "script", Tool: name, Args: json.RawMessage(`{"action":"list"}`)})
				if got.Error != "" || got.IsError || len(got.Content) == 0 {
					t.Errorf("%s: %+v", name, got)
				}
			})
		}
		batch.Wait()
		synctest.Wait()
		if len(engine.compute) != 3 || len(service.callers) != 1 {
			t.Fatalf("compute=%v direct=%v", engine.compute, service.callers)
		}
		// An old output cannot release the new round, even on the same link.
		old := workerPost(t, client, "/v1/turn.output", `{"turn":"turn-0","outcome":"completed"}`)
		old.Body.Close()
		late := workerPost(t, client, "/model/v1/messages", `{}`)
		if late.Header.Get(contract.ModelNotAdmittedHeader) != "draining" {
			t.Fatal("no refusal receipt")
		}
		select {
		case <-done:
			t.Fatal("closed before receipt")
		default:
		}
		late.Body.Close()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("did not release after receipt")
		}
		if got := remote.Call(t.Context(), contract.ToolRequest{Turn: "turn-1", Call: "late", Tool: "write"}); !strings.Contains(got.Error, "did not run") || len(engine.compute) != 3 {
			t.Fatalf("late effect: %+v", got)
		}
	})
}

func TestDrainWaitsForPeerToCloseToolResponse(t *testing.T) {
	for _, mode := range []string{"consumed", "abandoned", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, _, engine := conversationAPI(t)
				d, client := drainingLink(t, a, testConversation, nil)
				response := workerPost(t, client, "/v1/tool.call", `{"turn":"turn-1","call":"call","tool":"bash"}`)
				synctest.Wait()
				start := time.Now()
				done := d.Begin()
				select {
				case <-done:
					t.Fatal("closed link before worker read")
				default:
				}
				if mode == "consumed" {
					var result contract.ToolResult
					if err := json.NewDecoder(response.Body).Decode(&result); err != nil || len(result.Content) != 1 || result.Content[0].Text != "ran bash" {
						t.Fatalf("result %+v: %v", result, err)
					}
				}
				if mode != "timeout" {
					response.Body.Close()
				}
				<-done
				response.Body.Close()
				var want time.Duration
				if mode == "timeout" {
					want = time.Minute
				}
				if elapsed := time.Since(start); elapsed != want || len(engine.compute) != 1 {
					t.Fatalf("wait %v calls %v", elapsed, engine.compute)
				}
			})
		})
	}
}

func TestDrainFencesNewStartButAllowsContextReplayAndStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, _ := conversationAPI(t)
		messages := make(chan contract.BoxMessage, 3)
		messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-1", Replay: true}}
		d, client := drainingLink(t, a, testConversation, messages)
		get := func() *http.Response {
			r, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://dyna/v1/box/channel", nil)
			resp, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}
		first := get()
		dec := json.NewDecoder(first.Body)
		var frame contract.BoxMessage
		if err := dec.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		done := d.Begin()
		result := make(chan error, 1)
		go func() { _, err := compute.NewRemote(client).Context(t.Context(), "turn-1"); result <- err }()
		if err := dec.Decode(&frame); err != io.EOF {
			t.Fatalf("expected replay EOF: %v", err)
		}
		first.Body.Close()
		select {
		case <-done:
			t.Fatal("drain skipped Context")
		case <-result:
			t.Fatal("Context bypassed replay gate")
		default:
		}
		messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn-2"}}
		// Dispatch can have queued both frames before shutdown. The worker
		// applies a steer to its active turn, so neither may arrive alone.
		messages <- contract.BoxMessage{Body: contract.TurnSteer{Turn: "turn-2", Queue: contract.QueueSteer}}
		stop := contract.TurnStop{Turn: "turn-1"}
		messages <- contract.BoxMessage{Body: stop}
		close(messages)
		second := get()
		if err := json.NewDecoder(second.Body).Decode(&frame); err != nil || frame.Body != stop {
			t.Fatalf("expected stop only: %+v %v", frame, err)
		}
		second.Body.Close()
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		reply := workerPost(t, client, "/v1/turn.output", `{"turn":"turn-1","outcome":"completed"}`)
		reply.Body.Close()
		if reply.StatusCode != 200 {
			t.Fatalf("terminal output: %d", reply.StatusCode)
		}
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("pending Start kept drain open")
		}
	})
}

type roomProxyEngine struct {
	*conversationEngine
	serve func() string
}

func (e roomProxyEngine) Compute(ctx context.Context, c Conversation, call contract.ComputeCall) (contract.ComputeAnswerRequest, *contract.Error) {
	if call.MCP == nil || call.Turn != e.turn {
		return contract.ComputeAnswerRequest{}, invalid()
	}
	return contract.ComputeAnswerRequest{MCP: json.RawMessage(e.serve())}, nil
}

type drainingProxyService struct {
	*conversationService
	serve func() string
}

func (s drainingProxyService) GitHubTools() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, s.serve()) })
}

func TestDrainProtectsACPProxyThroughEOF(t *testing.T) {
	for _, path := range []string{contract.GitHubAgyPath, contract.GitHubReadPath, "/github/", contract.RuntimeMCPPath + "tools/"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := testConversation
				c.Activation.Provider = contract.ProviderAgy
				started, release := make(chan struct{}), make(chan struct{})
				const request = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write"}}`
				want := `{"jsonrpc":"2.0","id":1,"result":"` + strings.Repeat("a", 131081) + `"}`
				serve := func() string { close(started); <-release; return want }
				if path == contract.GitHubReadPath {
					c.Agent = "reader"
				}
				service := drainingProxyService{&conversationService{}, serve}
				a := New(service, nil)
				a.SetConversations(roomProxyEngine{&conversationEngine{turn: "turn-1"}, serve})
				messages := make(chan contract.BoxMessage)
				close(messages)
				d, client := drainingLink(t, a, c, messages)
				// Establish a channel before terminal output, as a live worker does.
				channel, err := client.Get("http://dyna/v1/box/channel")
				if err != nil {
					t.Fatal(err)
				}
				channel.Body.Close()
				result := make(chan string, 1)
				r, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://dyna"+path, strings.NewReader(request))
				r.Header.Set(contract.TurnHeader, "turn-1")
				go func() {
					response, err := client.Do(r)
					if err != nil {
						t.Error(err)
						result <- ""
						return
					}
					defer response.Body.Close()
					data, err := io.ReadAll(response.Body) // the production worker proxies require END_STREAM
					if err != nil {
						t.Error(err)
					}
					result <- string(data)
				}()
				<-started
				done := d.Begin()
				select {
				case <-done:
					t.Fatal("proxy abandoned during effect")
				default:
				}
				close(release)
				if got := <-result; got != want {
					t.Fatalf("received %d of %d bytes", len(got), len(want))
				}
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("handler return mistaken for delivery")
				default:
				}
				var terminal *http.Response
				if c.Agent != "" {
					terminal = workerPost(t, client, "/v1/agent.ended", `{"id":"turn-1","outcome":"completed"}`)
				} else {
					terminal = workerPost(t, client, "/v1/turn.output", `{"turn":"turn-1","outcome":"completed"}`)
				}
				terminal.Body.Close()
				select {
				case <-done:
				default:
					t.Fatal("settlement did not release proxy")
				}
			})
		})
	}
}
