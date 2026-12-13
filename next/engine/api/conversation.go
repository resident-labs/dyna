package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// Conversation and Pin are the engine's, in contract/private, so the engine names them without importing this package.
type (
	Conversation = private.Conversation
	Pin          = private.Pin
)

// Conversations is the engine side of a runtime conversation's stream.
type Conversations interface {
	RuntimeHello(context.Context, Conversation) (contract.RuntimeHello, *contract.Error)
	// CheckConversation refuses unless the conversation's generation, workspace and activation are still the session's current
	// ones and the session is open, and then whatever the pin names is live on that generation.
	CheckConversation(context.Context, Conversation, Pin) *contract.Error
	// RuntimeTurnOutput ends a turn whose runtime knows no shell jobs: the engine reads them from compute. A repeat of an output
	// already recorded is answered as the first was.
	RuntimeTurnOutput(context.Context, Conversation, contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error)
	// RuntimeMCP names the room MCP servers the conversation may call, as its RuntimeHello does.
	RuntimeMCP(context.Context, Conversation) ([]string, *contract.Error)
	// RuntimeDeliveryDone marks an input read by the turn that took it, and by no later turn it was given to again.
	RuntimeDeliveryDone(context.Context, Conversation, contract.TurnID, contract.DeliveryDoneRequest) (contract.DeliveryDoneResponse, *contract.Error)
}

func (a *API) SetConversations(engine Conversations) { a.conversations = engine }

// SetConversationModelRoute configures the account admission a runtime's checked model call goes through.
func (a *API) SetConversationModelRoute(route func(Conversation, Pin) http.Handler) {
	a.conversationModel = route
}

// SetConversationComputeRoute configures where a runtime's checked tool and compute calls go, pinned to their turn.
func (a *API) SetConversationComputeRoute(route func(Conversation, contract.TurnID) http.Handler) {
	a.conversationCompute = route
}

// SetConversationMCPRoute configures where a runtime's checked call to a granted room MCP server goes. turn is empty for a
// request that only starts a session or lists tools.
func (a *API) SetConversationMCPRoute(route func(c Conversation, server string, turn contract.TurnID) http.Handler) {
	a.conversationMCP = route
}

// conversationComputePaths are the compute paths a runtime reaches, each pinned to the active turn: a tool call, the step aside after
// a steer, the bytes of compute files a frame shows, the files of an input stored in compute, and the project context of the
// compute checkout.
var conversationComputePaths = []string{"/v1/tool.call", "/v1/tool.step_aside", "/v1/compute.files", "/v1/compute.attach", "/v1/compute.context"}

// Conversation serves one runtime conversation's stream, opened by the engine host, with messages as the only box channel it
// reads. It serves only what that conversation needs; every request is checked against the binding first, and every other route
// is not found. The engine opens one for each stream it serves. A message taken off messages that could not be written to the
// runtime goes to lost, which must end the stream's link so that the engine sends it again on the next one: the runtime never
// got it, and nothing else would tell.
func (a *API) Conversation(c Conversation, messages <-chan contract.BoxMessage, lost func(contract.BoxMessage, error)) http.Handler {
	mux := http.NewServeMux()
	if c.Session == "" || c.Room == "" || c.Workspace == "" || c.Activation.Provider == "" || c.Activation.Account == "" || c.Activation.Generation <= 0 || (c.Agent != "" && (c.Agent == "." || c.Agent == ".." || strings.ContainsAny(c.Agent, `/\`))) || c.Generation == "" || c.Generation == "." || c.Generation == ".." || strings.ContainsAny(c.Generation, `/\`) || a.conversations == nil || lost == nil {
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "this conversation's binding is incomplete"})
		})
		return mux
	}
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: c.Session}
	check := func(w http.ResponseWriter, r *http.Request, pin Pin) bool {
		if problem := a.conversations.CheckConversation(r.Context(), c, pin); problem != nil {
			writeError(w, problem)
			return false
		}
		return true
	}
	mux.HandleFunc("GET "+contract.RuntimeHelloPath, func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, Pin{}) {
			return
		}
		hello, problem := a.conversations.RuntimeHello(r.Context(), c)
		if problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hello)
	})
	// Each message goes to one reader, so a second reader would take messages the first never sees.
	var reading atomic.Bool
	mux.HandleFunc("GET /v1/box/channel", func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r, Pin{}) {
			return
		}
		if !reading.CompareAndSwap(false, true) {
			writeError(w, &contract.Error{Code: contract.ErrConflict, Message: "this conversation's channel already has a reader"})
			return
		}
		defer reading.Store(false)
		if message, err := streamBoxMessages(w, r, messages); err != nil {
			lost(message, err)
		}
	})
	transcriptDir := filepath.Join("conversations", c.Generation)
	computePaths := conversationComputePaths
	githubPaths := []string{"/github/", contract.GitHubAgyPath}
	if c.Agent != "" {
		// An agent has its own turn ID and transcript. It may not finish a session turn,
		// acknowledge a delivery, obtain a provider exit or call the session's tools.
		transcriptDir = filepath.Join("agents", c.Agent, c.Generation)
		computePaths = []string{"/v1/tool.call"}
		githubPaths = nil
		if c.Agent != "advisor" {
			githubPaths = []string{contract.GitHubReadPath}
		}
		conversationCall(mux, contract.MethodAgentStarted, check, func(req contract.AgentStartedRequest) (Pin, *contract.Error) {
			return Pin{Turn: contract.TurnID(req.ID)}, namesTurn(contract.TurnID(req.ID))
		}, func(ctx context.Context, req contract.AgentStartedRequest) (contract.AgentStartedResponse, *contract.Error) {
			if !filepath.IsLocal(req.Transcript) {
				return contract.AgentStartedResponse{}, invalid()
			}
			req.Transcript = filepath.Join(transcriptDir, req.Transcript)
			return a.service.AgentStarted(ctx, caller, req)
		})
		conversationCall(mux, contract.MethodAgentEnded, check, func(req contract.AgentEndedRequest) (Pin, *contract.Error) {
			return Pin{Turn: contract.TurnID(req.ID)}, namesTurn(contract.TurnID(req.ID))
		}, func(ctx context.Context, req contract.AgentEndedRequest) (contract.AgentEndedResponse, *contract.Error) {
			return a.service.AgentEnded(ctx, caller, req)
		})
	} else {
		conversationCall(mux, contract.MethodTurnOutput, check, func(req contract.TurnOutputRequest) (Pin, *contract.Error) {
			return Pin{Output: req.Turn}, namesTurn(req.Turn)
		}, func(ctx context.Context, req contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error) {
			if req.ShellJobs != 0 || len(req.Jobs) > 0 || len(req.HostJobs) > 0 {
				return contract.TurnOutputResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "a runtime has no shell jobs: the engine reads them from compute"}
			}
			return a.conversations.RuntimeTurnOutput(ctx, c, req)
		})
		conversationCall(mux, contract.MethodTurnActivity, check, func(req contract.TurnActivityRequest) (Pin, *contract.Error) {
			return Pin{Turn: req.Turn}, namesTurn(req.Turn)
		}, func(ctx context.Context, req contract.TurnActivityRequest) (contract.TurnActivityResponse, *contract.Error) {
			return a.service.TurnActivity(ctx, caller, req)
		})
		// An input is read by the turn that took it: the runtime names that turn, so a late answer cannot mark the input read for a
		// later turn it was given to again.
		mux.HandleFunc("POST /v1/"+string(contract.MethodDeliveryDone), func(w http.ResponseWriter, r *http.Request) {
			turn := contract.TurnID(r.Header.Get(contract.TurnHeader))
			req, problem := decodeBody[contract.DeliveryDoneRequest](w, r, 4<<20)
			if problem == nil && (turn == "" || req.Delivery <= 0) {
				problem = &contract.Error{Code: contract.ErrInvalid, Message: "a delivery is done in the turn that took it"}
			}
			if problem != nil {
				writeError(w, problem)
				return
			}
			pin := Pin{Turn: turn, Delivery: req.Delivery}
			if !check(w, r, pin) {
				return
			}
			result, problem := a.conversations.RuntimeDeliveryDone(r.Context(), c, turn, *req)
			if problem != nil {
				writeError(w, problem)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(result)
		})
		conversationCall(mux, contract.MethodBoxNotice, check, func(contract.BoxNoticeRequest) (Pin, *contract.Error) { return Pin{}, nil }, func(ctx context.Context, req contract.BoxNoticeRequest) (contract.BoxNoticeResponse, *contract.Error) {
			return a.service.BoxNotice(ctx, caller, req)
		})
	}
	// A runtime's transcript files live under its generation's own folder of the session's transcripts, so it can neither write
	// another generation's record nor a box's or an agent's.
	conversationCall(mux, contract.MethodTranscriptAppend, check, func(contract.TranscriptAppendRequest) (Pin, *contract.Error) { return Pin{}, nil }, func(ctx context.Context, req contract.TranscriptAppendRequest) (contract.TranscriptAppendResponse, *contract.Error) {
		if !filepath.IsLocal(req.Path) {
			return contract.TranscriptAppendResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "transcript path must be local"}
		}
		req.Path = filepath.Join(transcriptDir, req.Path)
		return a.service.TranscriptAppend(ctx, caller, req)
	})
	mux.HandleFunc("/model/", func(w http.ResponseWriter, r *http.Request) {
		pin := Pin{Turn: contract.TurnID(r.Header.Get(contract.TurnHeader)), Handoff: r.Header.Get(contract.HandoffHeader)}
		if (pin.Turn == "") == (pin.Handoff == "") || (c.Agent != "" && pin.Handoff != "") {
			writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "a model call names either its turn or its handoff request"})
			return
		}
		if !check(w, r, pin) {
			return
		}
		if a.conversationModel == nil {
			writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "no model route for conversations"})
			return
		}
		// The route reads the pin from here, never from the runtime's headers.
		for name := range r.Header {
			if strings.HasPrefix(name, "X-Dyna-") {
				r.Header.Del(name)
			}
		}
		a.conversationModel(c, pin).ServeHTTP(w, r)
	})
	for _, path := range computePaths {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			turn := contract.TurnID(r.Header.Get(contract.TurnHeader))
			if turn == "" {
				writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "a compute call names its turn"})
				return
			}
			if !check(w, r, Pin{Turn: turn}) {
				return
			}
			if a.conversationCompute == nil {
				writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "no compute route for conversations"})
				return
			}
			a.conversationCompute(c, turn).ServeHTTP(w, r)
		})
	}
	// GitHub's tools as the room allows them. Starting a session and listing them is the conversation's; anything else, a tool
	// call above all, is the active turn's.
	githubCaller := Caller{Principal: caller, Room: c.Room}
	for _, path := range githubPaths {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			var pin Pin
			if r.Method == http.MethodPost && !mcpPin(w, r, &pin) {
				return
			}
			if !check(w, r, pin) {
				return
			}
			a.githubTools(githubCaller, w, r, path == contract.GitHubReadPath)
		})
	}
	// A room MCP server the engine granted the conversation, by the same rule as GitHub's tools.
	mux.HandleFunc("POST "+contract.RuntimeMCPPath+"{server}/", func(w http.ResponseWriter, r *http.Request) {
		var pin Pin
		if !mcpPin(w, r, &pin) || !check(w, r, pin) {
			return
		}
		granted, problem := a.conversations.RuntimeMCP(r.Context(), c)
		if problem != nil {
			writeError(w, problem)
			return
		}
		server := r.PathValue("server")
		if !slices.Contains(granted, server) {
			writeError(w, &contract.Error{Code: contract.ErrForbidden, Message: "this conversation has no MCP server named " + server})
			return
		}
		if a.conversationMCP == nil {
			writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "no MCP route for conversations"})
			return
		}
		a.conversationMCP(c, server, pin.Turn).ServeHTTP(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, &contract.Error{Code: contract.ErrNotFound, Message: "route not found"})
	})
	return mux
}

// conversationCall serves one method on a conversation's stream. The body is decoded strictly and its pin checked against the
// binding before the engine sees it.
func conversationCall[Req, Res any](mux *http.ServeMux, m contract.Method, check func(http.ResponseWriter, *http.Request, Pin) bool, pin func(Req) (Pin, *contract.Error), fn func(context.Context, Req) (Res, *contract.Error)) {
	mux.HandleFunc("POST /v1/"+string(m), func(w http.ResponseWriter, r *http.Request) {
		req, problem := decodeBody[Req](w, r, 4<<20)
		if problem != nil {
			writeError(w, problem)
			return
		}
		p, problem := pin(*req)
		if problem != nil {
			writeError(w, problem)
			return
		}
		if !check(w, r, p) {
			return
		}
		result, problem := fn(r.Context(), *req)
		if problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
}

// mcpPin reads an MCP POST body in place of the request's and sets the pin it needs: none to start a session or list tools,
// the turn in X-Dyna-Turn for anything else. It writes the refusal itself.
func mcpPin(w http.ResponseWriter, r *http.Request, pin *Pin) bool {
	body, bootstrap, ok := mcpBody(w, r)
	if !ok {
		writeError(w, invalid())
		return false
	}
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	if !bootstrap {
		if pin.Turn = contract.TurnID(r.Header.Get(contract.TurnHeader)); pin.Turn == "" {
			writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "a tool call names its turn"})
			return false
		}
	}
	return true
}

// namesTurn refuses a request that does not name the turn it acts for: an empty pin would be the conversation alone.
func namesTurn(turn contract.TurnID) *contract.Error {
	if turn == "" {
		return &contract.Error{Code: contract.ErrInvalid, Message: "the request names no turn"}
	}
	return nil
}

// mcpBootstrap are the MCP methods a runtime may send outside a turn: they start a session and list the tools, and change nothing.
var mcpBootstrap = []string{"initialize", "notifications/initialized", "tools/list", "ping"}

// mcpBody reads an MCP request body, one JSON-RPC message or a batch, and says whether every message in it is a bootstrap
// method. The body it returns is written again from what it read, so the MCP server parses exactly the methods checked here:
// a repeated key is gone, and a key JSON-RPC does not have is refused. ok is false for a body that is not JSON-RPC messages.
func mcpBody(w http.ResponseWriter, r *http.Request) (body []byte, bootstrap, ok bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		return nil, false, false
	}
	var messages []map[string]json.RawMessage
	raw = bytes.TrimSpace(raw)
	batch := len(raw) > 0 && raw[0] == '['
	if batch {
		err = json.Unmarshal(raw, &messages)
	} else {
		var one map[string]json.RawMessage
		err = json.Unmarshal(raw, &one)
		messages = []map[string]json.RawMessage{one}
	}
	if err != nil || len(messages) == 0 || slices.ContainsFunc(messages, func(m map[string]json.RawMessage) bool { return m == nil }) {
		return nil, false, false
	}
	bootstrap = true
	for _, m := range messages {
		// Only JSON-RPC's own keys, as spelled: a decoder that matches keys without regard to case cannot read a second method.
		for key := range m {
			if !slices.Contains([]string{"jsonrpc", "id", "method", "params", "result", "error"}, key) {
				return nil, false, false
			}
		}
		var method string
		if json.Unmarshal(m["method"], &method) != nil || !slices.Contains(mcpBootstrap, method) {
			bootstrap = false
		}
	}
	if batch {
		body, err = json.Marshal(messages)
	} else {
		body, err = json.Marshal(messages[0])
	}
	return body, bootstrap, err == nil
}
