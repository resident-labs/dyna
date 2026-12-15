package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/model"
)

func directTurn(t *testing.T) (*Service, private.Conversation, contract.TurnID) {
	t.Helper()
	ctx := t.Context()
	s, room, _, _ := agySetup(t)
	s.now = time.Now
	sid := startOn(t, s, room, "split", "other", "host")
	readySession(t, s, sid)
	activation := activateTestModel(t, s)
	if _, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{Workspace: "compute", Conversations: true, ComputeOnly: true}); p != nil {
		t.Fatal(p)
	}
	wakeSession(t, s, ctx, room, sid)
	event, err := s.engineEvent(room, contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	event.Time = event.Time.Add(time.Second)
	d, err := s.dispatchConversation(ctx, sid, "turn_direct", event, false, false, "")
	if err != nil || d.Turn != "turn_direct" {
		t.Fatalf("dispatch %s: %v", d.Turn, err)
	}
	c := private.Conversation{Session: sid, Room: room, Generation: d.Conversation.Generation, Workspace: d.Conversation.Workspace, Activation: activation, Model: d.Conversation.Model}
	return s, c, d.Turn
}

// No compute channel exists in this fixture. The parent can hear about a
// failure without giving a stale or replaced workspace any new authority.
func TestRuntimeDirectPostWithoutCompute(t *testing.T) {
	for _, state := range []contract.BoxState{contract.BoxLost, contract.BoxFailed} {
		t.Run(string(state), func(t *testing.T) {
			s, c, turn := directTurn(t)
			ctx := t.Context()
			session, err := s.store.Session(ctx, c.Session)
			if err != nil {
				t.Fatal(err)
			}
			b, err := s.store.Box(ctx, session.Box)
			if err != nil {
				t.Fatal(err)
			}
			event, err := s.engineEvent(c.Room, contract.BoxChanged{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.store.TransitionBox(ctx, b, state, "offline", event); err != nil {
				t.Fatal(err)
			}
			post := func(s *Service, binding private.Conversation, call, args string) contract.ToolResult {
				t.Helper()
				server := api.New(newBoxService(s), nil)
				server.SetConversations(s)
				h := server.Conversation(binding, nil, func() {})
				req := contract.ToolRequest{Turn: turn, Tool: "mcp__dyna__post", Call: call, Root: "script", Args: json.RawMessage(args)}
				data, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				limited, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				r := httptest.NewRequestWithContext(limited, http.MethodPost, "/v1/tool.call", bytes.NewReader(data))
				r.Header.Set(contract.TurnHeader, string(turn))
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var out contract.ToolResult
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
					t.Fatalf("%d: %s", w.Code, w.Body)
				}
				return out
			}
			const text = `{"text":"compute is offline","mentions":["parent"]}`
			if got := post(s, c, "first", text); got.Error != "" || got.IsError {
				t.Fatalf("post: %+v", got)
			}
			next := New(s.store, fakeBoxes{}, s.profiles, s.now)
			for _, service := range []*Service{s, next} {
				if got := post(service, c, "first", text); !got.IsError || len(got.Content) == 0 || !strings.Contains(got.Content[0].Text, "unknown") {
					t.Fatalf("replayed: %+v", got)
				}
			}
			if got := post(s, c, "second", text); got.IsError || got.Error != "" {
				t.Fatalf("another nested post: %+v", got)
			}
			if got := post(s, c, "file", `{"text":"file","paths":["/box/a"]}`); !got.IsError {
				t.Fatalf("workspace call: %+v", got)
			}
			stale := c
			stale.Workspace = "replaced"
			if got := post(s, stale, "stale", text); !got.IsError {
				t.Fatalf("stale binding posted: %+v", got)
			}
			if got := s.computePending(c.Session); got != 0 {
				t.Fatalf("%d compute calls", got)
			}
		})
	}
}

func TestRuntimeSealJoinsDirectCalls(t *testing.T) {
	s, c, turn := directTurn(t)
	ctx := t.Context()
	started, release := make(chan struct{}), make(chan struct{})
	pending := make(chan *contract.Error, 1)
	go func() {
		_, p := s.RuntimeTool(ctx, c, contract.ToolRequest{Turn: turn, Call: "first"}, func() ([]byte, *contract.Error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, nil
		})
		pending <- p
	}()
	select {
	case <-started:
	case p := <-pending:
		t.Fatalf("never started: %v", p)
	case <-time.After(5 * time.Second):
		t.Fatal("no invocation")
	}
	// Mark first, then use the same idempotent settlement barrier as a retried output.
	if err := s.store.SealRuntimeTools(ctx, c.Session, turn); err != nil {
		t.Fatal(err)
	}
	if _, p := s.RuntimeTool(ctx, c, contract.ToolRequest{Turn: turn, Call: "late"}, func() ([]byte, *contract.Error) { t.Fatal("ran after seal"); return nil, nil }); p == nil {
		t.Fatal("accepted after seal")
	}
	limited, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := s.sealRuntimeTools(limited, c.Session, turn); err != context.DeadlineExceeded {
		t.Fatalf("did not join running call: %v", err)
	}
	close(release)
	if p := <-pending; p != nil {
		t.Fatal(p)
	}
	if err := s.sealRuntimeTools(ctx, c.Session, turn); err != nil {
		t.Fatal(err)
	}
}

type drainingResumeHost struct {
	fixtureRuntime
	resumeHandler func(http.Handler)
}

func (h *drainingResumeHost) Resume(_ context.Context, _ private.Activation, _ contract.SessionID, _ string, handler http.Handler) error {
	h.resumeHandler(handler)
	return nil
}

func TestDrainStartsWithTheGrantedTurnOnStrictResume(t *testing.T) {
	for _, mode := range []string{"warm", "fresh-hello"} {
		t.Run(mode, func(t *testing.T) {
			s, c, turn := directTurn(t)
			ctx := t.Context()
			if _, err := s.store.ClaimWorker(ctx, c, turn); err != nil {
				t.Fatal(err)
			}
			if p := s.GrantRuntimeContext(ctx, c, turn); p != nil {
				t.Fatal(p)
			}
			session, current, p := s.currentConversation(ctx, c, private.Pin{Turn: turn})
			if p != nil {
				t.Fatal(p)
			}
			d := model.NewDrain()
			server := api.New(newBoxService(s), nil)
			server.SetConversations(s)
			server.SetConversationDrain(d)
			entered := false
			host := &drainingResumeHost{resumeHandler: func(h http.Handler) {
				entered = true
				if mode == "fresh-hello" {
					// A new runner reopened the same HOME. The old model batch is no
					// longer live. Its start is durable and belongs on the next link.
					w := httptest.NewRecorder()
					h.ServeHTTP(w, httptest.NewRequest("GET", contract.RuntimeHelloPath, nil))
					if w.Code != 200 {
						t.Fatalf("hello: %d %s", w.Code, w.Body)
					}
					if problem := s.CheckRuntimeStart(ctx, c, turn); problem != nil {
						t.Fatal(problem)
					}
					select {
					case <-d.Begin():
					default:
						t.Fatal("fresh runner kept an old grant open until the global cutoff")
					}
					return
				}
				// No new hello, Start, Context or model stream since the warm resume.
				done := d.Begin()
				if _, rounds, _ := d.Pending(); rounds != 1 {
					t.Fatalf("warm resume has %d open rounds", rounds)
				}
				request := contract.ToolRequest{Turn: turn, Tool: "mcp__dyna__post", Call: "resumed", Args: json.RawMessage(`{"text":"once","mentions":["parent"]}`)}
				raw, _ := json.Marshal(request)
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/tool.call", bytes.NewReader(raw))
				r.Header.Set(contract.TurnHeader, string(turn))
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var result contract.ToolResult
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Error != "" || result.IsError {
					t.Fatalf("direct call: %d %s", w.Code, w.Body)
				}
				select {
				case <-done:
					t.Fatal("first tool ended the batch")
				default:
				}
			}}
			s.SetRuntime(ctx, ctx, host, server.Conversation)
			if err := s.runtimeTarget(session, "", current).serve(ctx, nil); err != nil || !entered {
				t.Fatalf("strict resume: %v, entered=%v", err, entered)
			}
			select {
			case <-d.Begin():
			default:
				t.Fatal("disconnected link kept a turn open")
			}
		})
	}
}
