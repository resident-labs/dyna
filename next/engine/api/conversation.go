package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
)

// Conversation and Pin are the engine's, in contract/private, so the engine names them without importing this package.
type (
	Conversation = private.Conversation
	Pin          = private.Pin
)

// Conversations is the engine side of a runtime conversation's stream.
type Conversations interface {
	// RuntimeHello opens the conversation for a new worker process.
	RuntimeHello(context.Context, Conversation) (contract.RuntimeHello, *contract.Error)
	RestoreSkills(context.Context, Conversation) ([]contract.ContextSection, *contract.Error)
	// CheckConversation refuses unless the conversation's generation, workspace and activation are still the session's current
	// ones and the session is open, and then whatever the pin names is live on that generation.
	CheckConversation(context.Context, Conversation, Pin) *contract.Error
	// RuntimeChannel checks the binding, returning a legacy turn or a stop to send alone.
	RuntimeChannel(context.Context, Conversation, contract.TurnID) (inherited, stop contract.TurnID, problem *contract.Error)
	// CheckRuntimeStart drops obsolete starts without interrupting stops or steers.
	CheckRuntimeStart(context.Context, Conversation, contract.TurnID) *contract.Error
	// GrantRuntimeContext records ownership after all outstanding replays drain.
	GrantRuntimeContext(context.Context, Conversation, contract.TurnID) *contract.Error
	// CheckRuntimeAdmission is for new work only, never for reporting its results.
	CheckRuntimeAdmission(context.Context, contract.SessionID) *contract.Error
	// RuntimeTurnOutput ends a turn whose runtime knows no shell jobs: the engine reads them from compute. A repeat of an output
	// already recorded is answered as the first was. It checks the conversation and the pin {output} as CheckConversation does.
	RuntimeTurnOutput(context.Context, Conversation, contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error)
	// RuntimeDeliveryDone marks an input read by the turn that took it, and by no later turn it was given to again, checking
	// the conversation and the pin {turn, delivery} as CheckConversation does in the write that marks it.
	RuntimeDeliveryDone(context.Context, Conversation, contract.TurnID, contract.DeliveryDoneRequest) (contract.DeliveryDoneResponse, *contract.Error)
	// RuntimeTool pins and claims one engine-side invocation. It never retries
	// an operation whose result was lost, including across engine restarts.
	RuntimeTool(context.Context, Conversation, contract.ToolRequest, func() ([]byte, *contract.Error)) ([]byte, *contract.Error)
	// Compute hands one call of the conversation's turn to its box and returns the box's answer: or, for a room MCP server's
	// bootstrap alone, a call of no turn. The engine adds the conversation's workspace and rights; the call names only its turn
	// and what to do.
	Compute(context.Context, Conversation, contract.ComputeCall) (contract.ComputeAnswerRequest, *contract.Error)
}

func (a *API) SetConversations(engine Conversations) { a.conversations = engine }

// SetConversationDrain shares the shutdown fence with the local model route.
func (a *API) SetConversationDrain(d *model.Drain) { a.drain = d }

type conversationLink struct {
	http.Handler
	*model.WorkerDrain
}

// SetConversationModelRoute configures the account admission a runtime's checked model call goes through.
func (a *API) SetConversationModelRoute(route func(Conversation, Pin) http.Handler) {
	a.conversationModel = route
}

// computeBodyLimit bounds a runtime's tool call: a write's content is the largest.
const computeBodyLimit = 16 << 20

// Conversation serves one runtime conversation's stream, opened by the engine host, with messages as the only box channel it
// reads. It serves only what that conversation needs; every request is checked against the binding first, and every other route
// is not found. The engine opens one for each stream it serves. lost runs when the channel's reader goes, by a disconnect, a
// reset or a failed write, with messages still open: what it read last may not have arrived, so the engine ends the link and
// starts the next one from its committed turn state.
func (a *API) Conversation(c Conversation, messages <-chan contract.BoxMessage, lost func()) http.Handler {
	mux := http.NewServeMux()
	if c.Session == "" || c.Room == "" || c.Workspace == "" || c.Activation.Provider == "" || c.Activation.Account == "" || c.Activation.Generation <= 0 || c.Model.ID == "" || (c.Agent != "" && (c.Agent == "." || c.Agent == ".." || strings.ContainsAny(c.Agent, `/\`))) || c.Generation == "" || c.Generation == "." || c.Generation == ".." || strings.ContainsAny(c.Generation, `/\`) || a.conversations == nil || lost == nil {
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "this conversation's binding is incomplete"})
		})
		return mux
	}
	var link *model.WorkerDrain
	if a.drain != nil {
		link = a.drain.Worker()
	}
	acp := c.Activation.Provider == contract.ProviderAgy || c.Activation.Provider == contract.ProviderVibe
	caller := contract.Principal{Kind: contract.PrincipalSession, Session: c.Session}
	pinCheck := func(ctx context.Context, pin Pin) *contract.Error {
		return a.conversations.CheckConversation(ctx, c, pin)
	}
	check := func(w http.ResponseWriter, r *http.Request, pin Pin) bool {
		if problem := pinCheck(r.Context(), pin); problem != nil {
			writeError(w, problem)
			return false
		}
		return true
	}
	mux.HandleFunc("GET "+contract.RuntimeHelloPath, func(w http.ResponseWriter, r *http.Request) {
		ctx := contract.WithWorkerToolModes(r.Context(), r.Header.Get(contract.ToolModesHeader))
		hello, problem := a.conversations.RuntimeHello(ctx, c)
		if problem != nil {
			writeError(w, problem)
			return
		}
		if hello.ToolMode != "" {
			w.Header().Set(contract.ToolModeHeader, string(hello.ToolMode))
		}
		if link != nil && c.Agent == "" {
			link.FreshHello()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hello)
	})
	if c.Agent == "" {
		mux.HandleFunc("POST /v1/runtime/skills", func(w http.ResponseWriter, r *http.Request) {
			sections, problem := a.conversations.RestoreSkills(r.Context(), c)
			if problem != nil {
				writeError(w, problem)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(contract.ComputeContextResponse{Sections: sections})
		})
	}
	// Each message goes to one reader, so a second reader would take messages the first never sees.
	var reading atomic.Bool
	var stopped, fenced contract.TurnID
	// The worker handles frames synchronously, but retries its queued output
	// independently. A new channel GET proves it finished handling every frame
	// on its previous response, even if the underlying link was replaced.
	var gate sync.Mutex
	var drain chan struct{}
	var replay, finishing contract.TurnID
	var settling chan struct{}
	nextGET := make(chan struct{})
	// Both a context request and a result prove the worker received this
	// turn. A previous result cannot speak for a later turn whose start the
	// worker may still reject. Keep its stream open for normal redispatch.
	awaitReplay := func(turn contract.TurnID) <-chan struct{} {
		if drain != nil && replay != turn {
			return nil
		}
		if drain != nil {
			select {
			case drain <- struct{}{}:
			default:
			}
		}
		return nextGET
	}
	mux.HandleFunc("GET /v1/box/channel", func(w http.ResponseWriter, r *http.Request) {
		if !reading.CompareAndSwap(false, true) {
			if !check(w, r, Pin{}) {
				return
			}
			writeError(w, &contract.Error{Code: contract.ErrConflict, Message: "this conversation's channel already has a reader"})
			return
		}
		defer reading.Store(false)
		inherited, stop, problem := a.conversations.RuntimeChannel(r.Context(), c, stopped)
		if problem != nil {
			writeError(w, problem)
			return
		}
		// Absent ToolModeHeader is a normal legacy worker, never a 409.
		workerMode := contract.ParseToolMode(r.Header.Get(contract.ToolModeHeader))
		if reporter, ok := a.conversations.(interface {
			ReportWorkerToolMode(Conversation, contract.ToolMode)
		}); ok {
			reporter.ReportWorkerToolMode(c, workerMode)
		}
		stopped = ""
		gate.Lock()
		close(nextGET)
		nextGET = make(chan struct{})
		drain = make(chan struct{}, 1)
		replay = ""
		gate.Unlock()
		if stop != "" {
			w.Header().Set("Content-Type", "application/x-ndjson")
			msg := contract.BoxMessage{Body: contract.TurnStop{Turn: stop, Reason: "Stopped by request"}}
			if json.NewEncoder(w).Encode(msg) != nil || http.NewResponseController(w).Flush() != nil {
				lost()
				return
			}
			stopped = stop
			return
		}
		var sent contract.TurnID
		if streamBoxMessages(w, r, messages, drain, func(bodyPtr *contract.BoxMessageBody) *contract.Error {
			body := *bodyPtr
			switch body.(type) {
			case contract.TurnStart, contract.TurnSteer, contract.HandoffAsk:
				if problem := a.conversations.CheckRuntimeAdmission(r.Context(), c.Session); problem != nil {
					return problem
				}
			}
			if stop, ok := body.(contract.TurnStop); ok && inherited != "" && stop.Turn == inherited {
				// The stop arrived after this GET began. Redispatch from the
				// durable request on a clean link, before any further replay.
				return &contract.Error{Code: contract.ErrUnavailable, Message: "reconnect to stop inherited turn"}
			}
			if steer, ok := body.(contract.TurnSteer); ok {
				// A dispatch can have queued both Start and its steers. The
				// wire omits the owner, so never send the steers alone.
				if fenced != "" && steer.Turn == fenced {
					return &contract.Error{Code: contract.ErrStale, Message: "engine draining"}
				}
				gate.Lock()
				skip := finishing != "" && finishing == steer.Turn
				gate.Unlock()
				if skip {
					return &contract.Error{Code: contract.ErrStale, Message: "turn is settling"}
				}
			}
			start, ok := body.(contract.TurnStart)
			if !ok || c.Agent != "" {
				return nil
			}
			// A compute-only reconnect cannot lose frames on this open GET.
			if sent == start.Turn {
				return &contract.Error{Code: contract.ErrStale, Message: "start already on this stream"}
			}
			// Readiness-loss gate: never dispatch a new TurnStart to a live core-mode worker
			// whose compute workspace is no longer core-ready. Fence matching steers alongside the
			// refused start, leave sent unset so the start replays once readiness returns, and keep
			// active attempts (inherited), stops, receipts, and outputs flowing.
			if workerMode == contract.ToolModeCore && inherited != start.Turn {
				if checker, ok := a.conversations.(interface {
					WorkspaceCoreReady(Conversation) bool
				}); ok && !checker.WorkspaceCoreReady(c) {
					fenced = start.Turn
					return &contract.Error{Code: contract.ErrStale, Message: "compute workspace is not core-tools ready"}
				}
			}
			if start.Replay {
				// Reserve the replay before checking the durable turn. An output
				// already in progress can still fail, so check after it returns.
				// Never hold the gate while waiting for compute or sending data.
				gate.Lock()
				if finishing == start.Turn {
					gate.Unlock()
					return &contract.Error{Code: contract.ErrStale, Message: "turn is settling"}
				}
				replay = start.Turn
				pending := settling
				gate.Unlock()
				if pending != nil {
					select {
					case <-pending:
					case <-r.Context().Done():
						return &contract.Error{Code: contract.ErrUnavailable, Message: r.Context().Err().Error()}
					}
				}
				if problem := a.conversations.CheckRuntimeStart(r.Context(), c, start.Turn); problem != nil {
					gate.Lock()
					replay = ""
					gate.Unlock()
					return problem
				}
			}
			// Render mode-dependent TurnStart.Instructions right at worker handoff using
			// this GET's actual workerMode so cold starts and engine reconnects never carry stale legacy text.
			if renderer, ok := a.conversations.(interface {
				PrepareRuntimeStart(context.Context, Conversation, *contract.TurnStart, contract.ToolMode) *contract.Error
			}); ok {
				if problem := renderer.PrepareRuntimeStart(r.Context(), c, &start, workerMode); problem != nil {
					if start.Replay {
						gate.Lock()
						replay = ""
						gate.Unlock()
					}
					return problem
				}
			}
			if link != nil && !link.Start(start.Turn) {
				if start.Replay {
					gate.Lock()
					replay = ""
					gate.Unlock()
				}
				fenced = start.Turn
				sent = start.Turn
				return &contract.Error{Code: contract.ErrStale, Message: "engine draining"}
			}
			if fenced == start.Turn {
				fenced = ""
			}
			*bodyPtr = start
			sent = start.Turn
			return nil
		}) != nil {
			lost()
		}
	})
	transcriptDir := filepath.Join("conversations", c.Generation)

	githubPaths := []string{"/github/", contract.GitHubAgyPath}
	if c.Agent != "" {
		// An agent has its own turn ID and transcript. It may not finish a session turn,
		// acknowledge a delivery, obtain a provider exit or call the session's tools.
		transcriptDir = filepath.Join("agents", c.Agent, c.Generation)

		githubPaths = []string{contract.GitHubReadPath}
		conversationCall(mux, contract.MethodAgentStarted, pinCheck, func(req contract.AgentStartedRequest) (Pin, *contract.Error) {
			return Pin{Turn: contract.TurnID(req.ID)}, namesTurn(contract.TurnID(req.ID))
		}, func(ctx context.Context, req contract.AgentStartedRequest) (contract.AgentStartedResponse, *contract.Error) {
			if !filepath.IsLocal(req.Transcript) {
				return contract.AgentStartedResponse{}, invalid()
			}
			req.Transcript = filepath.Join(transcriptDir, req.Transcript)
			response, problem := a.service.AgentStarted(ctx, caller, req)
			if problem == nil && link != nil && acp {
				link.ACPAgentStarted(contract.TurnID(req.ID))
			}
			return response, problem
		})
		conversationCall(mux, contract.MethodAgentEnded, pinCheck, func(req contract.AgentEndedRequest) (Pin, *contract.Error) {
			return Pin{Turn: contract.TurnID(req.ID)}, namesTurn(contract.TurnID(req.ID))
		}, func(ctx context.Context, req contract.AgentEndedRequest) (contract.AgentEndedResponse, *contract.Error) {
			response, problem := a.service.AgentEnded(ctx, caller, req)
			if problem == nil && link != nil {
				link.Settled(contract.TurnID(req.ID))
			}
			return response, problem
		})
	} else {
		// Settlement and receipts check their own pins in the engine, together
		// with the durable turn state, including after a lost acknowledgment.
		runtimePost(mux, contract.MethodTurnOutput, func(r *http.Request, req contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error) {
			if problem := namesTurn(req.Turn); problem != nil {
				return contract.TurnOutputResponse{}, problem
			}
			if req.ShellJobs != 0 || len(req.Jobs) > 0 || len(req.HostJobs) > 0 {
				return contract.TurnOutputResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "a runtime has no shell jobs: the engine reads them from compute"}
			}
			gate.Lock()
			if settling != nil {
				gate.Unlock()
				return contract.TurnOutputResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "another output is settling"}
			}
			settling = make(chan struct{})
			req.AwaitReplay = awaitReplay(req.Turn) != nil
			gate.Unlock()
			response, problem := a.conversations.RuntimeTurnOutput(r.Context(), c, req)
			if problem == nil && link != nil {
				link.Settled(req.Turn)
			}
			gate.Lock()
			// A retrying worker will not consume another steer. EndTurn hands any
			// unread ones back to the queue. Do not carry this across worker links.
			if problem != nil && problem.Code == contract.ErrUnavailable {
				finishing = req.Turn
			} else if finishing == req.Turn {
				finishing = ""
			}
			close(settling)
			settling = nil
			gate.Unlock()
			return response, problem
		})
		conversationCall(mux, contract.MethodTurnActivity, pinCheck, func(req contract.TurnActivityRequest) (Pin, *contract.Error) {
			return Pin{Turn: req.Turn}, namesTurn(req.Turn)
		}, func(ctx context.Context, req contract.TurnActivityRequest) (contract.TurnActivityResponse, *contract.Error) {
			return a.service.TurnActivity(ctx, caller, req)
		})
		runtimePost(mux, contract.MethodDeliveryDone, func(r *http.Request, req contract.DeliveryDoneRequest) (contract.DeliveryDoneResponse, *contract.Error) {
			turn := contract.TurnID(r.Header.Get(contract.TurnHeader))
			if turn == "" || req.Delivery <= 0 {
				return contract.DeliveryDoneResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "a delivery is done in the turn that took it"}
			}
			return a.conversations.RuntimeDeliveryDone(r.Context(), c, turn, req)
		})
		// The outgoing conversation's private summary answers one outstanding HandoffAsk of its own generation.
		conversationCall(mux, contract.MethodHandoffResult, pinCheck, func(req contract.HandoffResultRequest) (Pin, *contract.Error) {
			if req.Request == "" {
				return Pin{}, &contract.Error{Code: contract.ErrInvalid, Message: "the result names no handoff request"}
			}
			if req.Generation != c.Generation {
				return Pin{}, &contract.Error{Code: contract.ErrStale, Message: "the handoff request is another conversation's"}
			}
			return Pin{Handoff: req.Request}, nil
		}, func(ctx context.Context, req contract.HandoffResultRequest) (contract.HandoffResultResponse, *contract.Error) {
			return a.service.HandoffResult(ctx, caller, req)
		})
		conversationCall(mux, contract.MethodBoxNotice, pinCheck, func(contract.BoxNoticeRequest) (Pin, *contract.Error) { return Pin{}, nil }, func(ctx context.Context, req contract.BoxNoticeRequest) (contract.BoxNoticeResponse, *contract.Error) {
			return a.service.BoxNotice(ctx, caller, req)
		})
	}
	// A runtime's transcript files live under its generation's own folder of the session's transcripts, so it can neither write
	// another generation's record nor a box's or an agent's.
	conversationCall(mux, contract.MethodTranscriptAppend, pinCheck, func(contract.TranscriptAppendRequest) (Pin, *contract.Error) { return Pin{}, nil }, func(ctx context.Context, req contract.TranscriptAppendRequest) (contract.TranscriptAppendResponse, *contract.Error) {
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
		route := a.conversationModel(c, pin)
		if link != nil {
			route = link.Model(pin.Turn, route)
		}
		route.ServeHTTP(w, r)
	})
	admitCall := func(w http.ResponseWriter) func() {
		if link == nil {
			return func() {}
		}
		finish := link.Call()
		if finish == nil {
			writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "engine shutting down, this call did not run"})
		}
		return finish
	}
	proxyResponse := func(w http.ResponseWriter, r *http.Request, turn contract.TurnID) {
		if link == nil || turn == "" || r.Context().Err() != nil {
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			slog.Warn("runtime proxy answer write failed", "session", c.Session, "turn", turn, "err", err)
			return
		}
		link.ProxyResponse(turn)
	}
	// Compute: each call is the X-Dyna-Turn pin's, checked live, and goes to the box as one typed call.
	compute := func(path string, op func(http.ResponseWriter, *http.Request, *contract.ComputeCall) *contract.Error, answer func(contract.ComputeAnswerRequest) any) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			finish := admitCall(w)
			if finish == nil {
				return
			}
			defer finish()
			call := contract.ComputeCall{Turn: contract.TurnID(r.Header.Get(contract.TurnHeader))}
			if call.Turn == "" {
				writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "a compute call names its turn"})
				return
			}
			if problem := op(w, r, &call); problem != nil {
				writeError(w, problem)
				return
			}
			var result contract.ComputeAnswerRequest
			var problem *contract.Error
			switch {
			case call.Tool != nil && strings.HasPrefix(call.Tool.Tool, "mcp__dyna__"):
				if c.Agent != "" {
					problem = forbidden()
				} else {
					tool := a.dynaTool(r.Context(), c, call)
					result.Tool = &tool
				}
			case c.Agent != "" && call.Tool != nil && call.Tool.Tool == "post":
				result, problem = a.agentPost(r.Context(), c, call)
			default:
				// For an agent, Compute reads its pin and workspace grant in one snapshot.
				if c.Agent == "" && !check(w, r, Pin{Turn: call.Turn}) {
					return
				}
				result, problem = a.conversations.Compute(r.Context(), c, call)
			}
			if problem != nil {
				writeError(w, problem)
				return
			}
			if call.Context {
				// An old runner handles Stop without blocking until Context
				// returns. Drain the replay now, before that can change. Context
				// is independent of the outgoing queue, so receipts still flow.
				gate.Lock()
				if settling != nil {
					gate.Unlock()
					writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "another request is settling"})
					return
				}
				settling = make(chan struct{})
				wait := awaitReplay(call.Turn)
				gate.Unlock()
				if wait != nil {
					select {
					case <-wait:
					case <-r.Context().Done():
					}
				}
				problem = a.conversations.GrantRuntimeContext(r.Context(), c, call.Turn)
				gate.Lock()
				close(settling)
				settling = nil
				gate.Unlock()
				if problem != nil {
					writeError(w, problem)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if result.Tool != nil {
				if encoded := contract.FormatEndPosts(result.Tool.EndPosts); encoded != "" {
					w.Header().Set(contract.EndPostsHeader, encoded)
				}
				if result.Tool.TaskCompleted != "" {
					w.Header().Set(contract.TaskCompletedHeader, string(result.Tool.TaskCompleted))
				}
			}
			err := json.NewEncoder(w).Encode(answer(result))
			if link == nil {
				return
			}
			// ACP uses its own model transport. Its Start only needs the
			// preflight hold until Context. Each tool has a separate hold.
			if call.Context && acp {
				link.Settled(call.Turn)
			}
			// Remote decodes one JSON value and closes the body. Flush it
			// without END_STREAM: on HTTP/2 the peer then resets this stream
			// after decoding or on abandonment. A handler return alone can
			// leave even the first byte buffered when shutdown cuts the link.
			// Non-200 replies use ReadAll and must be allowed to reach EOF.
			if err == nil {
				err = http.NewResponseController(w).Flush()
			}
			if err != nil {
				slog.Warn("runtime answer write failed", "session", c.Session, "turn", call.Turn, "path", path, "err", err)
				return
			}
			if r.ProtoMajor == 2 {
				select {
				case <-r.Context().Done():
				case <-time.After(time.Minute):
					slog.Warn("runtime answer delivery unconfirmed", "session", c.Session, "turn", call.Turn, "path", path)
				}
			}
		})
	}
	compute("/v1/tool.call", func(w http.ResponseWriter, r *http.Request, call *contract.ComputeCall) *contract.Error {
		req, problem := decodeBody[contract.ToolRequest](http.MaxBytesReader(w, r.Body, computeBodyLimit))
		if problem != nil {
			return problem
		}
		if req.Turn != call.Turn || req.Call == "" {
			return &contract.Error{Code: contract.ErrInvalid, Message: "a tool call names its turn and a call ID"}
		}
		if r.Header.Get(contract.CanEndTurnHeader) == "1" {
			call.CanEndTurn = true
		}
		call.Tool = req
		return nil
	}, func(answer contract.ComputeAnswerRequest) any { return answer.Tool })
	if c.Agent == "" {
		compute("/v1/tool.step_aside", func(w http.ResponseWriter, r *http.Request, call *contract.ComputeCall) *contract.Error {
			sender, problem := decodeBody[contract.Interrupt](http.MaxBytesReader(w, r.Body, 4<<10))
			call.StepAside = sender
			return problem
		}, func(contract.ComputeAnswerRequest) any { return struct{}{} })
		compute("/v1/compute.files", func(w http.ResponseWriter, r *http.Request, call *contract.ComputeCall) *contract.Error {
			req, problem := decodeBody[contract.ComputeFilesRequest](http.MaxBytesReader(w, r.Body, 1<<20))
			if problem == nil && len(req.Paths) == 0 {
				problem = &contract.Error{Code: contract.ErrInvalid, Message: "name the files to read"}
			}
			if problem != nil {
				return problem
			}
			call.Files = req.Paths
			return nil
		}, func(answer contract.ComputeAnswerRequest) any {
			return contract.ComputeFilesResponse{Files: answer.Files}
		})
		compute("/v1/compute.attach", func(w http.ResponseWriter, r *http.Request, call *contract.ComputeCall) *contract.Error {
			input, problem := decodeBody[contract.TurnInput](http.MaxBytesReader(w, r.Body, 1<<20))
			call.Attach = input
			return problem
		}, func(answer contract.ComputeAnswerRequest) any { return answer.Attach })
		compute("/v1/compute.context", func(w http.ResponseWriter, r *http.Request, call *contract.ComputeCall) *contract.Error {
			_, problem := decodeBody[struct{}](http.MaxBytesReader(w, r.Body, 1<<10))
			call.Context = true
			return problem
		}, func(answer contract.ComputeAnswerRequest) any {
			return contract.ComputeContextResponse{Sections: answer.Context}
		})
	}
	// GitHub's tools as the room allows them. Starting a session and listing them is the conversation's; anything else, a tool
	// call above all, is the active turn's.
	githubCaller := Caller{Principal: caller, Room: c.Room}
	for _, path := range githubPaths {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			var pin Pin
			if r.Method == http.MethodPost {
				finish := admitCall(w)
				if finish == nil {
					return
				}
				defer finish()
				body, bootstrap, ok := mcpBody(w, r)
				if !ok {
					writeError(w, invalid())
					return
				}
				r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
				if !bootstrap {
					if pin.Turn = contract.TurnID(r.Header.Get(contract.TurnHeader)); pin.Turn == "" {
						writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "a tool call names its turn"})
						return
					}
				}
			}
			if !check(w, r, pin) {
				return
			}
			// The binding chooses compact descriptions, never the write grant.
			readOnly := path == contract.GitHubReadPath
			if readOnly && acp {
				r.URL.Path = contract.GitHubAgyPath
			}
			a.githubTools(githubCaller, w, r, readOnly, pin.Turn != "")
			proxyResponse(w, r, pin.Turn)
		})
	}
	// The room's MCP servers, which compute runs: like GitHub's, starting a session and listing the tools is the conversation's,
	// and anything else is the active turn's. The box holds each server's session, so none is issued here and nothing streams.
	mux.HandleFunc(contract.RuntimeMCPPath+"{server}/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		finish := admitCall(w)
		if finish == nil {
			return
		}
		defer finish()
		body, bootstrap, ok := mcpBody(w, r)
		if !ok {
			writeError(w, invalid())
			return
		}
		// One message a request, as MCP has been since 2025-06-18: a batch's answers would add up past any bound. mcpBody
		// writes a batch again as an array.
		if bytes.HasPrefix(body, []byte("[")) {
			writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "a room MCP server takes one JSON-RPC message a request, never a batch"})
			return
		}
		call := contract.ComputeCall{MCP: &contract.ComputeMCP{Server: r.PathValue("server"), Body: body}}
		if !bootstrap {
			if call.Turn = contract.TurnID(r.Header.Get(contract.TurnHeader)); call.Turn == "" {
				writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "a tool call names its turn"})
				return
			}
		}
		// The engine checks the pin with the conversation's grant of servers, in one read.
		answer, problem := a.conversations.Compute(r.Context(), c, call)
		if problem != nil {
			writeError(w, problem)
			return
		}
		defer proxyResponse(w, r, call.Turn)
		if len(answer.MCP) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer.MCP)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, &contract.Error{Code: contract.ErrNotFound, Message: "route not found"})
	})
	if link != nil {
		return conversationLink{mux, link}
	}
	return mux
}

// dynaTool runs a runtime's call of a Dyna tool, checked to its live turn, in the engine through the session's own methods.
// Only a call that reads the session's files or drives its desktop goes to compute, as the runtime sent it.
func (a *API) dynaTool(ctx context.Context, c Conversation, call contract.ComputeCall) contract.ToolResult {
	forward := a.sessionForward(c)
	direct := func(ctx context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
		return a.conversations.RuntimeTool(ctx, c, *call.Tool, func() ([]byte, *contract.Error) { return forward(ctx, method, body) })
	}
	return dynamcp.RunInEngine(ctx, *call.Tool, c.Room, direct, func(ctx context.Context) contract.ToolResult {
		if problem := a.conversations.CheckConversation(ctx, c, Pin{Turn: call.Turn}); problem != nil {
			return contract.ToolResult{Error: problem.Message}
		}
		answer, problem := a.conversations.Compute(ctx, c, call)
		if problem != nil {
			return contract.ToolResult{Error: problem.Message}
		}
		if answer.Tool == nil {
			return contract.ToolResult{Error: "compute answered the call without its result"}
		}
		return *answer.Tool
	})
}

// An agent may post only to its own workflow parent. The attempt, not
// the tool arguments, names the sender. Only compute can resolve local paths.
func (a *API) agentPost(ctx context.Context, c Conversation, call contract.ComputeCall) (contract.ComputeAnswerRequest, *contract.Error) {
	var answer contract.ComputeAnswerRequest
	input, problem := decodeBody[struct {
		Text  string   `json:"text"`
		Paths []string `json:"paths"`
	}](bytes.NewReader(call.Tool.Args))
	if problem != nil {
		return answer, problem
	}
	if len(input.Paths) != 0 {
		return a.conversations.Compute(ctx, c, call)
	}
	_, problem = a.conversations.RuntimeTool(ctx, c, *call.Tool, func() ([]byte, *contract.Error) {
		_, p := a.service.AgentPost(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: c.Session}, contract.AgentPostRequest{ID: contract.AgentID(call.Turn), Text: input.Text})
		return nil, p
	})
	if problem == nil {
		answer.Tool = &contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "Posted."}}}
	}
	return answer, problem
}

// conversationCall serves one method on a conversation's stream. The body is decoded strictly and its pin checked against the
// binding before the engine sees it.
func conversationCall[Req, Res any](mux *http.ServeMux, m contract.Method, check func(context.Context, Pin) *contract.Error, pin func(Req) (Pin, *contract.Error), fn func(context.Context, Req) (Res, *contract.Error)) {
	runtimePost(mux, m, func(r *http.Request, req Req) (Res, *contract.Error) {
		p, problem := pin(req)
		if problem == nil {
			problem = check(r.Context(), p)
		}
		if problem != nil {
			var zero Res
			return zero, problem
		}
		return fn(r.Context(), req)
	})
}

func runtimePost[Req, Res any](mux *http.ServeMux, m contract.Method, fn func(*http.Request, Req) (Res, *contract.Error)) {
	mux.HandleFunc("POST /v1/"+string(m), func(w http.ResponseWriter, r *http.Request) {
		req, problem := decodeBody[Req](http.MaxBytesReader(w, r.Body, 4<<20))
		if problem != nil {
			writeError(w, problem)
			return
		}
		result, problem := fn(r, *req)
		if problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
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
