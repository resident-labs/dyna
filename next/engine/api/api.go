// Package api serves the engine's local HTTP API.
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/coder/websocket"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
	"github.com/resident-labs/dyna/engine/connect"
	"github.com/resident-labs/dyna/engine/githubwrites"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

type API struct {
	service     Service
	maintenance func(context.Context, MaintenanceRequest) (store.RuntimeTicket, *contract.Error)
	methods     map[contract.Method]method
	Build       string
	Restart     *contract.EngineRestart
	Stopping    <-chan struct{}
	// RoomName names a room, so a session that names its own room by name acts in it.
	RoomName   func(contract.RoomID) contract.RoomName
	model      func(Caller) http.Handler
	localModel http.Handler
	git        func(Caller) http.Handler
	github     http.Handler
	gh         func(contract.RoomID) http.Handler
	githubRoom func(contract.RoomID) http.Handler
	web        *Web
	files      func(Caller) http.Handler
	shared     func(Caller) http.Handler
	browser    func(Caller) http.Handler
	connect    ConnectOperations

	drain             *model.Drain
	conversations     Conversations
	conversationModel func(Conversation, Pin) http.Handler
}

type ConnectOperations interface {
	Start(context.Context, contract.ConnectStartRequest) error
	Status(context.Context) (contract.ConnectStatusResponse, error)
	Cancel(context.Context) error
	Unlink(context.Context) error
}

func (a *API) SetConnectOperations(ops ConnectOperations) { a.connect = ops }

func New(service Service, model func(Caller) http.Handler) *API {
	a := &API{service: service, model: model}
	a.methods = a.table()
	return a
}

func (a *API) SetFilesRoute(route func(Caller) http.Handler)   { a.files = route }
func (a *API) SetSharedRoute(route func(Caller) http.Handler)  { a.shared = route }
func (a *API) SetBrowserRoute(route func(Caller) http.Handler) { a.browser = route }

// SetLocalModelRoute configures the owner socket's model route before opening sockets.
func (a *API) SetLocalModelRoute(route http.Handler) { a.localModel = route }

// SetGitHubRead configures the GitHub route of a Run's socket before opening sockets.
func (a *API) SetGitHubRead(route http.Handler) { a.github = route }

func (a *API) SetGitHubRoomRead(route func(contract.RoomID) http.Handler) { a.githubRoom = route }

// SetGHRoute configures the stock GitHub CLI proxy on authenticated box sockets.
func (a *API) SetGHRoute(route func(contract.RoomID) http.Handler) { a.gh = route }

func (a *API) githubRead(c Caller, w http.ResponseWriter, r *http.Request) {
	var handler http.Handler
	if held, ok := a.service.(interface{ GitHubTools() http.Handler }); ok {
		handler = held.GitHubTools()
	}
	a.serveGitHub(c, w, r, handler, true, true)
}

// MCP and stock gh both get the socket's identity and current grant, never one from the request.
func (a *API) serveGitHub(c Caller, w http.ResponseWriter, r *http.Request, handler http.Handler, readOnly, work bool) {
	if work && a.conversations != nil {
		if problem := a.conversations.CheckRuntimeAdmission(r.Context(), c.Principal.Session); problem != nil {
			writeError(w, problem)
			return
		}
	}
	if handler == nil {
		writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "GitHub reads are not available: the engine has no GitHub token"})
		return
	}
	var grant contract.GitHubWrites
	if writes, ok := a.service.(interface {
		GitHubWritesOf(context.Context, contract.RoomID) (contract.GitHubWrites, error)
	}); ok && !readOnly {
		var err error
		if grant, err = writes.GitHubWritesOf(r.Context(), c.Room); err != nil {
			writeError(w, &contract.Error{Code: contract.ErrUnavailable, Message: "the room's githubWrites setting could not be read"})
			return
		}
	}
	handler.ServeHTTP(w, r.WithContext(githubwrites.WithSession(githubwrites.WithAllowed(r.Context(), grant), c.Principal.Session)))
}

// SetGitRoute configures the per-box git route before opening sockets.
func (a *API) SetGitRoute(route func(Caller) http.Handler) { a.git = route }

// runTrackRequest is a Run's pr.track or issue.track. A Run lists no sessions, so it names one as a post does.
type runTrackRequest struct {
	Repo    contract.RepoName `json:"repo"`
	Number  int               `json:"number"`
	Session string            `json:"session,omitempty"`
}

// runCall serves one path of a Run's socket.
func runCall[Req, Res any](mux *http.ServeMux, method contract.Method, fn func(context.Context, Req) (Res, *contract.Error)) {
	mux.HandleFunc("POST /v1/"+string(method), func(w http.ResponseWriter, r *http.Request) {
		var req Req
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, badBody(err))
			return
		}
		result, err := fn(r.Context(), req)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
}

// runHandler is all a Run's socket serves. POST /v1/post posts in the room, and POST /v1/pr.track and /v1/issue.track
// track a PR or an issue for one of its sessions. Every other path is GitHub's, because gh sends its API paths unchanged
// over a Unix socket. The method table is not involved: no method is open to a Run.
func (a *API) runHandler(sub contract.SubscriptionID, room contract.RoomID) http.Handler {
	mux := http.NewServeMux()
	runCall(mux, contract.MethodPost, func(ctx context.Context, req contract.PostRequest) (contract.PostResponse, *contract.Error) {
		return a.service.HookPost(ctx, sub, room, req)
	})
	runCall(mux, contract.MethodPrTrack, func(ctx context.Context, req runTrackRequest) (contract.PrTrackResponse, *contract.Error) {
		return a.service.HookTrack(ctx, room, req.Session, contract.PrTrackRequest{Repo: req.Repo, Number: req.Number})
	})
	runCall(mux, contract.MethodIssueTrack, func(ctx context.Context, req runTrackRequest) (contract.IssueTrackResponse, *contract.Error) {
		return a.service.HookTrackIssue(ctx, room, req.Session, contract.IssueTrackRequest{Repo: req.Repo, Number: req.Number})
	})
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, _ *http.Request) { writeError(w, forbidden()) })
	if a.githubRoom != nil {
		mux.Handle("/", a.githubRoom(room))
	} else if a.github != nil {
		mux.Handle("/", a.github)
	}
	return mux
}

type callerKey struct{}

type computeAnswerSignals struct {
	endPosts      []contract.EventID
	taskCompleted contract.TurnID
}

type computeAnswerSignalsKey struct{}

type canEndTurnKey struct{}

func requestCaller(ctx context.Context, fallback Caller) Caller {
	if c, ok := ctx.Value(callerKey{}).(Caller); ok {
		return c
	}
	return fallback
}

func (a *API) handler(c Caller) http.Handler {
	if box(c) {
		// A listener can predate hello or be recreated after it. Read the assignment at admission.
		c.boxHarness = a.service.BoxHarness
	}
	mux := http.NewServeMux()
	for m := range a.methods {
		mux.HandleFunc("POST /v1/"+string(m), func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if m == contract.MethodComputeAnswer {
				endPosts := contract.ParseEndPosts(r.Header.Get(contract.EndPostsHeader))
				taskCompleted := contract.TurnID(r.Header.Get(contract.TaskCompletedHeader))
				if len(endPosts) > 0 || taskCompleted != "" {
					ctx = context.WithValue(ctx, computeAnswerSignalsKey{}, computeAnswerSignals{endPosts: endPosts, taskCompleted: taskCompleted})
				}
			} else if m == contract.MethodPost && r.Header.Get(contract.CanEndTurnHeader) == "1" {
				ctx = context.WithValue(ctx, canEndTurnKey{}, true)
			}
			result, problem := a.invoke(ctx, requestCaller(ctx, c), m, http.MaxBytesReader(w, r.Body, bodyLimit(m)))
			// A dispatch interrupted by shutdown must lose its socket. Even a
			// 503 is a terminal answer to compute, which would abandon the turn.
			if m == contract.MethodAgentDispatch && problem != nil {
				select {
				case <-a.Stopping:
					<-ctx.Done()
					return
				default:
				}
			}
			if problem != nil {
				writeError(w, problem)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if m == contract.MethodConnectStatus || m == contract.MethodWorkflow2Script {
				w.Header().Set("Cache-Control", "no-store")
			}
			_ = json.NewEncoder(w).Encode(result)
		})
	}
	// Workflows v2's methods answer under workflow2.* too, their name before the switch from v1: a box keeps the binary it
	// started with until it restarts, and its runs and its agents' dyna command go on through the deploy. Removed with v1.
	for _, m := range []contract.Method{contract.MethodWorkflow2Run, contract.MethodWorkflow2Send, contract.MethodWorkflow2Steer, contract.MethodWorkflow2Stop, contract.MethodWorkflow2List, contract.MethodWorkflow2Status, contract.MethodWorkflow2Node, contract.MethodWorkflow2NodeStart, contract.MethodWorkflow2NodeEnd, contract.MethodWorkflow2Take, contract.MethodWorkflow2ItemEnd, contract.MethodWorkflow2Post, contract.MethodWorkflow2StatusLine, contract.MethodWorkflow2Ended} {
		mux.HandleFunc("POST /v1/workflow2."+strings.TrimPrefix(string(m), "workflow."), func(w http.ResponseWriter, r *http.Request) {
			r = r.Clone(r.Context())
			r.URL.Path, r.URL.RawPath = "/v1/"+string(m), ""
			mux.ServeHTTP(w, r)
		})
	}
	mux.HandleFunc("GET /v1/shell/watch", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		w.Header().Set("Cache-Control", "no-store")
		if !owner(c) || !hasScope(c, contract.ScopeTerminal) {
			writeError(w, forbidden())
			return
		}
		id := contract.SessionID(r.URL.Query().Get("session"))
		if id == "" {
			writeError(w, invalid())
			return
		}
		ch, problem := a.service.ShellWatch(r.Context(), id)
		if problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, ok := w.(http.Flusher)
		if !ok {
			return
		}
		f.Flush()
		for job := range ch {
			data, err := json.Marshal(job)
			if err != nil {
				return
			}
			if _, err = fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			f.Flush()
		}
	})
	mux.HandleFunc("GET /v1/voice", func(w http.ResponseWriter, r *http.Request) {
		caller := requestCaller(r.Context(), c)
		if !owner(caller) || !hasScope(caller, contract.ScopeOperate) {
			writeError(w, forbidden())
			return
		}
		room := contract.RoomID(r.URL.Query().Get("room"))
		if room == "" {
			writeError(w, invalid())
			return
		}
		run, problem := a.service.Voice(r.Context(), room)
		if problem != nil {
			writeError(w, problem)
			return
		}
		page, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer page.CloseNow()
		if err := run(page); err != nil {
			_ = page.Close(websocket.StatusInternalError, "voice call ended")
		}
	})
	mux.HandleFunc("GET /v1/terminal", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if !owner(c) || !hasScope(c, contract.ScopeTerminal) {
			writeError(w, forbidden())
			return
		}
		q := r.URL.Query()
		session, host := contract.SessionID(q.Get("box")), contract.HostName(q.Get("host"))
		cols, e1 := strconv.Atoi(q.Get("cols"))
		rows, e2 := strconv.Atoi(q.Get("rows"))
		if (session == "") == (host == "") || e1 != nil || e2 != nil || cols < 1 || cols > 1000 || rows < 1 || rows > 1000 {
			writeError(w, invalid())
			return
		}
		argv, release, err := a.service.Terminal(r.Context(), session, host)
		if err != nil {
			writeError(w, err)
			return
		}
		defer release()
		terminal(w, r, argv, uint16(cols), uint16(rows))
	})
	mux.HandleFunc("GET /v1/computers/stream", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if !owner(c) || !hasScope(c, contract.ScopeComputers) {
			writeError(w, forbidden())
			return
		}
		session := contract.SessionID(r.URL.Query().Get("session"))
		if session == "" {
			writeError(w, invalid())
			return
		}
		argv, release, err := a.service.ComputerStream(r.Context(), session)
		if err != nil {
			writeError(w, err)
			return
		}
		defer release()
		computerStream(w, r, argv)
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if !user(c) || !hasScope(c, contract.ScopeRead) {
			writeError(w, forbidden())
			return
		}
		room := contract.RoomID(r.URL.Query().Get("room"))
		if c.Principal.Kind == contract.PrincipalSession {
			if room == "here" || (c.RoomName != "" && room == contract.RoomID(c.RoomName)) {
				room = c.Room
			}
			if room == "" || room != c.Room {
				writeError(w, forbidden())
				return
			}
		}
		combined := r.URL.Query().Has("roomAfter")
		if combined && c.Principal.Kind != contract.PrincipalOwner {
			writeError(w, forbidden())
			return
		}
		if combined && room == "" {
			writeError(w, invalid())
			return
		}
		var after int64
		s := r.URL.Query().Get("after")
		if !combined && r.Header.Get("Last-Event-ID") != "" {
			s = r.Header.Get("Last-Event-ID")
		}
		if s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n < 0 {
				writeError(w, invalid())
				return
			}
			after = n
		}
		var ch <-chan contract.Event
		var err *contract.Error
		if combined {
			roomAfter, parseErr := strconv.ParseInt(r.URL.Query().Get("roomAfter"), 10, 64)
			if parseErr != nil || roomAfter < 0 {
				writeError(w, invalid())
				return
			}
			if last := r.Header.Get("Last-Event-ID"); last != "" {
				n, parseErr := strconv.ParseInt(last, 10, 64)
				if parseErr != nil || n < 0 {
					writeError(w, invalid())
					return
				}
				after, roomAfter = max(after, n), max(roomAfter, n)
			}
			ch, err = a.service.CombinedEvents(r.Context(), c.Principal, room, after, roomAfter)
		} else {
			ch, err = a.service.Events(r.Context(), c.Principal, room, after)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, ok := w.(http.Flusher)
		if !ok {
			return
		}
		hello := contract.StreamHello{Build: a.Build, HeartbeatMs: 15000}
		if c.Principal.Kind == contract.PrincipalOwner {
			hello.RoomUnion = true
			hello.Restart = a.Restart
		}
		data, marshalErr := json.Marshal(hello)
		if marshalErr != nil {
			return
		}
		if _, writeErr := fmt.Fprintf(w, "event: hello\ndata: %s\n\n", data); writeErr != nil {
			return
		}
		f.Flush()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if _, err := fmt.Fprint(w, "event: heartbeat\ndata: {}\n\n"); err != nil {
					return
				}
				f.Flush()
			case <-r.Context().Done():
				return
			case event, ok := <-ch:
				if !ok {
					return
				}
				data, err := json.Marshal(event)
				if err != nil {
					return
				}
				if event.Seq != 0 {
					if _, err = fmt.Fprintf(w, "id: %d\n", event.Seq); err != nil {
						return
					}
				}
				if _, err = fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
					return
				}
				f.Flush()
			}
		}
	})
	// A failed probe can recover without tearing down the box stream and
	// its in-flight calls. Each receipt belongs to exactly one open GET on
	// this box socket. Closing the GET retires it.
	var recoveries sync.Map
	mux.HandleFunc("POST /v1/box/channel/ready", func(w http.ResponseWriter, r *http.Request) {
		if !box(requestCaller(r.Context(), c)) {
			writeError(w, forbidden())
			return
		}
		ch, ok := recoveries.LoadAndDelete(r.Header.Get(contract.ComputeRecoveryHeader))
		if !ok {
			writeError(w, &contract.Error{Code: contract.ErrStale, Message: "workspace probe no longer pending"})
			return
		}
		close(ch.(chan struct{}))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/box/channel", func(w http.ResponseWriter, r *http.Request) {
		c := requestCaller(r.Context(), c)
		if !box(c) {
			writeError(w, forbidden())
			return
		}
		ctx := contract.WithComputeCoreReady(r.Context(), r.Header.Get(contract.ComputeReadyHeader) == contract.ComputeReadyValue)
		if reason := r.Header.Get(contract.ComputeFailureHeader); reason != "" {
			reason, err := url.QueryUnescape(reason)
			if err != nil || len(reason) > 4096 || r.Header.Get(contract.ComputeWorkspaceHeader) == "" {
				writeError(w, invalid())
				return
			}
			recovered := make(chan struct{})
			key := rand.Text()
			recoveries.Store(key, recovered)
			defer recoveries.Delete(key)
			w.Header().Set(contract.ComputeRecoveryHeader, key)
			ctx = contract.WithComputeFailure(ctx, r.Header.Get(contract.ComputeWorkspaceHeader), reason, recovered)
		}
		ch, err := a.service.BoxChannel(ctx, c.Principal, r.URL.Query().Get("binary"))
		if err != nil {
			writeError(w, err)
			return
		}
		// A box's channel resumes from the engine's durable state on the box's next connection.
		_ = streamBoxMessages(w, r, ch, nil, nil)
	})
	mux.HandleFunc("/v1/visual-share/{digest}", func(w http.ResponseWriter, r *http.Request) {
		caller := requestCaller(r.Context(), c)
		if !owner(caller) || !hasScope(caller, contract.ScopeAdmin) {
			writeError(w, forbidden())
			return
		}
		visualShare(w, r)
	})
	if user(c) && a.files != nil {
		files := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := requestCaller(r.Context(), c)
			scope := contract.ScopeFiles
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				scope = contract.ScopeRead
			case http.MethodPost:
				scope = contract.ScopeOperate
			}
			if !hasScope(c, scope) {
				writeError(w, forbidden())
				return
			}
			a.files(c).ServeHTTP(w, r)
		})
		mux.Handle("/v1/files", files)
		mux.Handle("/v1/files/", files)
	}
	if a.shared != nil {
		shared := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			caller := requestCaller(r.Context(), c)
			if !owner(caller) || !hasScope(caller, contract.ScopeRead) {
				writeError(w, forbidden())
				return
			}
			a.shared(caller).ServeHTTP(w, r)
		})
		mux.Handle("GET /v1/rooms/{room}/shared/tree", shared)
		mux.Handle("GET /v1/rooms/{room}/shared/file", shared)
	}
	if box(c) && a.browser != nil {
		browserHandler := a.browser(c)
		mux.Handle("GET /v1/browser/sync", browserHandler)
		mux.Handle("POST /v1/browser/sync", browserHandler)
	}
	if box(c) && a.git != nil {
		git := a.git(c)
		mux.HandleFunc("/git/", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") && a.conversations != nil {
				if problem := a.conversations.CheckRuntimeAdmission(r.Context(), c.Principal.Session); problem != nil {
					writeError(w, problem)
					return
				}
			}
			git.ServeHTTP(w, r)
		})
	}
	if box(c) && a.model != nil {
		mux.HandleFunc("/model/", func(w http.ResponseWriter, r *http.Request) {
			if !allows(r.Context(), tools.LegacyHarnessAccess, c) {
				writeError(w, forbidden())
				return
			}
			a.model(c).ServeHTTP(w, r)
		})
	}
	if box(c) && a.gh != nil {
		gh := a.gh(c.Room)
		for _, path := range []string{contract.GHPath, contract.GHReadPath} {
			handler := http.StripPrefix(strings.TrimSuffix(path, "/"), gh)
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				a.serveGitHub(c, w, r, handler, path == contract.GHReadPath, true)
			})
		}
	}
	if box(c) {
		mux.HandleFunc(contract.GitHubReadPath, func(w http.ResponseWriter, r *http.Request) { a.githubRead(c, w, r) })
		mux.HandleFunc(contract.AgyExitPath, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Dyna-Exit", "Antigravity in boxes is retired; use a PiG profile")
			w.WriteHeader(http.StatusForbidden)
		})
	}
	// Never on the web listener, which Connect carries off the host.
	if owner(c) && !c.Web && a.maintenance != nil {
		runCall(mux, RuntimeMaintenance, a.maintenance)
	}
	if owner(c) && !c.Web && a.localModel != nil {
		mux.Handle("/model/", a.localModel)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, &contract.Error{Code: contract.ErrNotFound, Message: "route not found"})
	})
	return mux
}

func hasScope(c Caller, scope contract.Scope) bool {
	return !c.Web || slices.Contains(c.Scopes, scope)
}

func owner(c Caller) bool { return c.Principal.Kind == contract.PrincipalOwner }
func box(c Caller) bool {
	return c.Principal.Kind == contract.PrincipalSession && c.Box != "" && c.Principal.Session != ""
}

// session says the caller acts for a session in its own room: its box socket, or a tool call the engine runs for it.
func session(c Caller) bool { return box(c) || c.toolCall }
func user(c Caller) bool    { return owner(c) || box(c) }

// allows checks a method's access rule from the registry table.
func allows(ctx context.Context, access tools.Access, c Caller) bool {
	switch access {
	case tools.OwnerAccess:
		return owner(c)
	case tools.UserAccess:
		return user(c)
	case tools.BoxAccess:
		return box(c)
	case tools.LegacyHarnessAccess:
		if !box(c) {
			return false
		}
		harness, err := c.boxHarness(ctx, c.Box)
		return err == nil && harness == contract.HarnessPig
	case tools.OwnerLocalAccess:
		return owner(c) && !c.Web
	}
	return false
}

// pinRoom holds a session to its own room: an omitted room or its own room name becomes the caller's, and any other is refused.
func pinRoom(room *contract.RoomID, c Caller) *contract.Error {
	if *room == "" || (c.RoomName != "" && *room == contract.RoomID(c.RoomName)) {
		*room = c.Room
	}
	if *room != c.Room {
		return contract.ForeignRoom(*room, c.Room)
	}
	return nil
}

// roomOf finds the room a request acts in, or nil. A refresh, a track and a subscription scoped to a session or the
// machine name their target another way, so an omitted room stays omitted: filling it would turn an empty refresh
// into one of the whole room, and the engine refuses a track or a machine subscription that names a room. With no room,
// a session subscription's session names are looked up in the caller's own room.
func roomOf(req any) *contract.RoomID {
	switch r := req.(type) {
	case *contract.SessionRefreshRequest, *contract.PrTrackRequest, *contract.IssueTrackRequest:
		return nil
	case *contract.SubscriptionAddRequest:
		if r.Scope != contract.ScopeRoom {
			return nil
		}
	}
	field := reflect.ValueOf(req).Elem().FieldByName("Room")
	if !field.IsValid() {
		return nil
	}
	room, _ := field.Addr().Interface().(*contract.RoomID)
	return room
}

// method is one engine method in the table: it decodes its body strictly as the method's request, holds a session to its
// own room and acts for the caller.
type method func(ctx context.Context, c Caller, body io.Reader) (any, *contract.Error)

// table registers every engine method once. The registry's method table is the one authorization source, which invoke
// applies; op.submit and device.scopes name no scope there because their handlers check it themselves, by operation kind
// or for any owner device.
func (a *API) table() map[contract.Method]method {
	t := map[contract.Method]method{}
	call(t, contract.MethodWebSearch, a.service.WebSearch)
	call(t, contract.MethodGitSign, a.service.GitSign)
	call(t, contract.MethodSigningKey, a.service.SigningKey)
	call(t, contract.MethodWebsearchSetKey, a.service.WebsearchSetKey)
	call(t, contract.MethodWebsearchRemoveKey, a.service.WebsearchRemoveKey)
	call(t, contract.MethodConnectStart, func(ctx context.Context, _ contract.Principal, req contract.ConnectStartRequest) (contract.ConnectStartResponse, *contract.Error) {
		if a.connect == nil {
			return contract.ConnectStartResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect unavailable"}
		}
		if err := a.connect.Start(ctx, req); err != nil {
			return contract.ConnectStartResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect start failed"}
		}
		return contract.ConnectStartResponse{}, nil
	})
	call(t, contract.MethodConnectStatus, func(ctx context.Context, _ contract.Principal, _ contract.ConnectStatusRequest) (contract.ConnectStatusResponse, *contract.Error) {
		if a.connect == nil {
			return contract.ConnectStatusResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect unavailable"}
		}
		out, err := a.connect.Status(ctx)
		if err != nil {
			return contract.ConnectStatusResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect status unavailable"}
		}
		if a.web != nil {
			routes, tunnel := a.web.routeOrigins(ctx)
			out.Routes = connect.RankedRoutes(routes, tunnel)
			out.Tunnel = tunnel
		}
		return out, nil
	})
	call(t, contract.MethodConnectCancel, func(ctx context.Context, _ contract.Principal, _ contract.ConnectCancelRequest) (contract.ConnectCancelResponse, *contract.Error) {
		if a.connect == nil || a.connect.Cancel(ctx) != nil {
			return contract.ConnectCancelResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect cancel failed"}
		}
		return contract.ConnectCancelResponse{}, nil
	})
	call(t, contract.MethodConnectUnlink, func(ctx context.Context, _ contract.Principal, _ contract.ConnectUnlinkRequest) (contract.ConnectUnlinkResponse, *contract.Error) {
		if a.connect == nil || a.connect.Unlink(ctx) != nil {
			return contract.ConnectUnlinkResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Connect unlink failed"}
		}
		return contract.ConnectUnlinkResponse{}, nil
	})
	call(t, contract.MethodWebLogin, func(ctx context.Context, p contract.Principal, req contract.WebLoginRequest) (contract.WebLoginResponse, *contract.Error) {
		if a.web == nil {
			return contract.WebLoginResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "the engine was started without --web.listen"}
		}
		return a.web.login(ctx, p, req)
	})
	call(t, contract.MethodContextPrompt, a.service.ContextPrompt)
	call(t, contract.MethodContextSnapshot, a.service.ContextSnapshot)
	call(t, contract.MethodTaskStart, a.service.TaskStart)
	call(t, contract.MethodTaskList, a.service.TaskList)
	call(t, contract.MethodTaskCancel, a.service.TaskCancel)
	call(t, contract.MethodTaskResume, a.service.TaskResume)
	call(t, contract.MethodGoalSet, a.service.GoalSet)
	call(t, contract.MethodGoalList, a.service.GoalList)
	call(t, contract.MethodGoalItem, a.service.GoalItem)
	call(t, contract.MethodGoalDone, a.service.GoalDone)
	call(t, contract.MethodGoalJournal, a.service.GoalJournal)
	call(t, contract.MethodWorkflow2Run, a.service.Workflow2Run)
	call(t, contract.MethodWorkflow2Script, a.service.Workflow2Script)
	call(t, contract.MethodWorkflow2Apply, a.service.Workflow2Apply)
	call(t, contract.MethodWorkflow2Send, a.service.Workflow2Send)
	call(t, contract.MethodWorkflow2Steer, a.service.Workflow2Steer)
	call(t, contract.MethodWorkflow2Stop, a.service.Workflow2Stop)
	call(t, contract.MethodWorkflow2List, a.service.Workflow2List)
	call(t, contract.MethodWorkflow2Status, a.service.Workflow2Status)
	call(t, contract.MethodWorkflow2Node, a.service.Workflow2Node)
	call(t, contract.MethodWorkflow2NodeStart, a.service.Workflow2NodeStart)
	call(t, contract.MethodWorkflow2NodeEnd, a.service.Workflow2NodeEnd)
	call(t, contract.MethodWorkflow2Take, a.service.Workflow2Take)
	call(t, contract.MethodWorkflow2ItemEnd, a.service.Workflow2ItemEnd)
	call(t, contract.MethodWorkflow2Post, a.service.Workflow2Post)
	call(t, contract.MethodWorkflow2StatusLine, a.service.Workflow2StatusLine)
	call(t, contract.MethodWorkflow2Ended, a.service.Workflow2Ended)
	call(t, contract.MethodSubscriptionAdd, a.service.SubscriptionAdd)
	call(t, contract.MethodSubscriptionList, a.service.SubscriptionList)
	call(t, contract.MethodSubscriptionRemove, a.service.SubscriptionRemove)
	call(t, contract.MethodSubscriptionSetEnabled, a.service.SubscriptionSetEnabled)
	call(t, contract.MethodAddonList, a.service.AddonList)
	call(t, contract.MethodAddonSetEnabled, a.service.AddonSetEnabled)
	call(t, contract.MethodAddonSetRootOnly, a.service.AddonSetRootOnly)
	call(t, contract.MethodAddonSetHosts, a.service.AddonSetHosts)
	call(t, contract.MethodBoxNotice, a.service.BoxNotice)
	call(t, contract.MethodMCPAdd, a.service.MCPAdd)
	call(t, contract.MethodMCPAuthorize, a.service.MCPAuthorize)
	call(t, contract.MethodMCPList, a.service.MCPList)
	call(t, contract.MethodMCPRemove, a.service.MCPRemove)
	call(t, contract.MethodPackageAdd, a.service.PackageAdd)
	call(t, contract.MethodPackageList, a.service.PackageList)
	call(t, contract.MethodPackageRemove, a.service.PackageRemove)
	call(t, contract.MethodSkillList, a.service.SkillList)
	call(t, contract.MethodSkillRemove, a.service.SkillRemove)
	call(t, contract.MethodSkillSave, a.service.SkillSave)
	call(t, contract.MethodImageList, a.service.ImageList)
	call(t, contract.MethodImageRemove, a.service.ImageRemove)
	call(t, contract.MethodImageSave, a.service.ImageSave)
	call(t, contract.MethodImageShow, a.service.ImageShow)
	call(t, contract.MethodInstructionsGet, a.service.InstructionsGet)
	call(t, contract.MethodInstructionsSet, a.service.InstructionsSet)
	call(t, contract.MethodDevicePair, func(ctx context.Context, p contract.Principal, req contract.DevicePairRequest) (contract.DevicePairResponse, *contract.Error) {
		out, problem := a.service.DevicePair(ctx, p, req)
		if a.web != nil {
			out.Routes = a.web.PublicRoutes()
		}
		return out, problem
	})
	call(t, contract.MethodDeviceList, a.service.DeviceList)
	callAs(t, contract.MethodDeviceScopes, func(_ context.Context, c Caller, _ contract.DeviceScopesRequest) (contract.DeviceScopesResponse, *contract.Error) {
		if c.Web {
			return contract.DeviceScopesResponse{Scopes: c.Scopes, Host: c.Host}, nil
		}
		return contract.DeviceScopesResponse{Scopes: store.FullDeviceScopes}, nil
	})
	call(t, contract.MethodDeviceRevoke, a.service.DeviceRevoke)
	call(t, contract.MethodDeviceSetScopes, a.service.DeviceSetScopes)
	call(t, contract.MethodDeviceSetHost, a.service.DeviceSetHost)
	call(t, contract.MethodConversationRead, a.service.ConversationRead)
	call(t, contract.MethodRoomSetLimits, a.service.RoomSetLimits)
	call(t, contract.MethodRoomPause, a.service.RoomPause)
	call(t, contract.MethodSessionStop, a.service.SessionStop)
	call(t, contract.MethodAgentDispatch, a.service.AgentDispatch)
	call(t, contract.MethodAgentControl, a.service.AgentControl)
	call(t, contract.MethodAgentStarted, a.service.AgentStarted)
	call(t, contract.MethodAgentEnded, a.service.AgentEnded)
	call(t, contract.MethodAgentPost, a.service.AgentPost)
	call(t, contract.MethodRoomList, a.service.RoomList)
	call(t, contract.MethodSessionList, a.service.SessionList)
	call(t, contract.MethodHostexecRun, a.service.HostexecRun)
	call(t, contract.MethodHostexecStop, a.service.HostexecStop)
	call(t, contract.MethodHostexecList, a.service.HostexecList)
	callAs(t, contract.MethodOpSubmit, func(ctx context.Context, c Caller, req contract.OpSubmitRequest) (contract.OpSubmitResponse, *contract.Error) {
		if c.Web {
			scope := a.service.OperationScope(req.Operation.Kind)
			if scope == "" || !hasScope(c, scope) {
				return contract.OpSubmitResponse{}, forbidden()
			}
		}
		if req.Operation.Kind == (contract.HostexecRunArgs{}).OpKind() || c.toolCall && !tools.AgentOperation(req.Operation.Kind) {
			return contract.OpSubmitResponse{}, forbidden()
		}
		if session(c) {
			if problem := pinRoom(&req.Operation.Room, c); problem != nil {
				return contract.OpSubmitResponse{}, problem
			}
			if grant, ok := req.Operation.Args.(contract.HostexecGrantArgs); ok {
				grant.Room = c.Room
				// A to with a session and no kind names that session; only an empty to means the caller.
				if grant.To == (contract.Principal{}) {
					grant.To = c.Principal
				}
				req.Operation.Args = grant
			}
		}
		return a.service.OpSubmit(ctx, c.Principal, req)
	})
	call(t, contract.MethodOpDecide, a.service.OpDecide)
	call(t, contract.MethodOpWithdraw, a.service.OpWithdraw)
	call(t, contract.MethodOpList, a.service.OpList)
	call(t, contract.MethodCouncilAdd, a.service.CouncilAdd)
	call(t, contract.MethodCouncilSet, a.service.CouncilSet)
	call(t, contract.MethodCouncilRemove, a.service.CouncilRemove)
	call(t, contract.MethodCouncilAsk, a.service.CouncilAsk)
	call(t, contract.MethodCouncilAnswer, a.service.CouncilAnswer)
	call(t, contract.MethodQuestionAsk, a.service.QuestionAsk)
	call(t, contract.MethodQuestionAnswer, a.service.QuestionAnswer)
	call(t, contract.MethodQuestionList, a.service.QuestionList)
	call(t, contract.MethodHostAdd, a.service.HostAdd)
	call(t, contract.MethodHostList, a.service.HostList)
	call(t, contract.MethodHostRemove, a.service.HostRemove)
	call(t, contract.MethodPoolAdd, a.service.PoolAdd)
	call(t, contract.MethodPoolList, a.service.PoolList)
	call(t, contract.MethodPoolRemove, a.service.PoolRemove)
	call(t, contract.MethodPoolSet, a.service.PoolSet)
	call(t, contract.MethodServiceSet, a.service.ServiceSet)
	call(t, contract.MethodServiceList, a.service.ServiceList)
	call(t, contract.MethodServiceShow, a.service.ServiceShow)
	call(t, contract.MethodServiceLogs, a.service.ServiceLogs)
	call(t, contract.MethodServiceRestart, a.service.ServiceRestart)
	call(t, contract.MethodServiceStop, a.service.ServiceStop)
	call(t, contract.MethodServiceStart, a.service.ServiceStart)
	call(t, contract.MethodServiceUpdate, a.service.ServiceUpdate)
	call(t, contract.MethodServiceRollback, a.service.ServiceRollback)
	call(t, contract.MethodServiceRemove, a.service.ServiceRemove)
	call(t, contract.MethodServiceSecretSet, a.service.ServiceSecretSet)
	call(t, contract.MethodServiceSend, a.service.ServiceSend)
	call(t, contract.MethodRoomHosts, a.service.RoomHosts)
	call(t, contract.MethodProfileList, a.service.ProfileList)
	call(t, contract.MethodProfileSet, a.service.ProfileSet)
	call(t, contract.MethodProfileRemove, a.service.ProfileRemove)
	call(t, contract.MethodAccountsList, a.service.AccountsList)
	call(t, contract.MethodAccountsSetLimits, a.service.AccountsSetLimits)
	call(t, contract.MethodAccountsActivate, a.service.AccountsActivate)
	call(t, contract.MethodAccountsRefresh, a.service.AccountsRefresh)
	call(t, contract.MethodAccountsRemove, a.service.AccountsRemove)
	call(t, contract.MethodAccountsRename, a.service.AccountsRename)
	call(t, contract.MethodAccountsResume, a.service.AccountsResume)
	call(t, contract.MethodAccountsConnect, a.service.AccountsConnect)
	call(t, contract.MethodAccountsReconnect, a.service.AccountsReconnect)
	call(t, contract.MethodAccountsConnectCallback, a.service.AccountsConnectCallback)
	call(t, contract.MethodAccountsConnectStatus, a.service.AccountsConnectStatus)
	call(t, contract.MethodAccountsConnectCancel, a.service.AccountsConnectCancel)
	call(t, contract.MethodAgyUse, a.service.AgyUse)
	call(t, contract.MethodAgyImport, a.service.AgyImport)
	call(t, contract.MethodVibeImport, a.service.VibeImport)
	call(t, contract.MethodAccountsSetKey, a.service.AccountsSetKey)
	call(t, contract.MethodAccountsImportOAuth, a.service.AccountsImportOAuth)
	call(t, contract.MethodAccountsQuota, a.service.AccountsQuota)
	call(t, contract.MethodProxyKey, a.service.ProxyKey)
	call(t, contract.MethodProxyUsage, a.service.ProxyUsage)
	call(t, contract.MethodRoomCreate, a.service.RoomCreate)
	call(t, contract.MethodRoomDelete, a.service.RoomDelete)
	call(t, contract.MethodHostSetLimits, a.service.HostSetLimits)
	call(t, contract.MethodHostAgySeed, a.service.HostAgySeed)
	call(t, contract.MethodHostSet, a.service.HostSet)
	call(t, contract.MethodRoomGitHub, func(ctx context.Context, who contract.Principal, req contract.RoomGitHubRequest) (contract.RoomGitHubResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			RoomGitHub(context.Context, contract.Principal, contract.RoomGitHubRequest) (contract.RoomGitHubResponse, *contract.Error)
		}); ok {
			return service.RoomGitHub(ctx, who, req)
		}
		return contract.RoomGitHubResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "GitHub accounts unavailable"}
	})
	call(t, contract.MethodDiscordConfigure, func(ctx context.Context, who contract.Principal, req contract.DiscordConfigureRequest) (contract.DiscordConfigureResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordConfigure(context.Context, contract.Principal, contract.DiscordConfigureRequest) (contract.DiscordConfigureResponse, *contract.Error)
		}); ok {
			return service.DiscordConfigure(ctx, who, req)
		}
		return contract.DiscordConfigureResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodRoomDiscord, func(ctx context.Context, who contract.Principal, req contract.RoomDiscordRequest) (contract.RoomDiscordResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			RoomDiscord(context.Context, contract.Principal, contract.RoomDiscordRequest) (contract.RoomDiscordResponse, *contract.Error)
		}); ok {
			return service.RoomDiscord(ctx, who, req)
		}
		return contract.RoomDiscordResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordAPI, func(ctx context.Context, who contract.Principal, req contract.DiscordAPIRequest) (contract.DiscordAPIResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordAPI(context.Context, contract.Principal, contract.DiscordAPIRequest) (contract.DiscordAPIResponse, *contract.Error)
		}); ok {
			return service.DiscordAPI(ctx, who, req)
		}
		return contract.DiscordAPIResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordExport, func(ctx context.Context, who contract.Principal, req contract.DiscordExportRequest) (contract.DiscordFolderResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordExport(context.Context, contract.Principal, contract.DiscordExportRequest) (contract.DiscordFolderResponse, *contract.Error)
		}); ok {
			return service.DiscordExport(ctx, who, req)
		}
		return contract.DiscordFolderResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordPlan, func(ctx context.Context, who contract.Principal, req contract.DiscordPlanRequest) (contract.DiscordFolderResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordPlan(context.Context, contract.Principal, contract.DiscordPlanRequest) (contract.DiscordFolderResponse, *contract.Error)
		}); ok {
			return service.DiscordPlan(ctx, who, req)
		}
		return contract.DiscordFolderResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordApply, func(ctx context.Context, who contract.Principal, req contract.DiscordApplyRequest) (contract.DiscordFolderResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordApply(context.Context, contract.Principal, contract.DiscordApplyRequest) (contract.DiscordFolderResponse, *contract.Error)
		}); ok {
			return service.DiscordApply(ctx, who, req)
		}
		return contract.DiscordFolderResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordCheck, func(ctx context.Context, who contract.Principal, req contract.DiscordCheckRequest) (contract.DiscordCheckResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordCheck(context.Context, contract.Principal, contract.DiscordCheckRequest) (contract.DiscordCheckResponse, *contract.Error)
		}); ok {
			return service.DiscordCheck(ctx, who, req)
		}
		return contract.DiscordCheckResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordPolicy, func(ctx context.Context, who contract.Principal, req contract.DiscordPolicyRequest) (contract.DiscordPolicyResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordPolicy(context.Context, contract.Principal, contract.DiscordPolicyRequest) (contract.DiscordPolicyResponse, *contract.Error)
		}); ok {
			return service.DiscordPolicy(ctx, who, req)
		}
		return contract.DiscordPolicyResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordInstructions, func(ctx context.Context, who contract.Principal, req contract.DiscordInstructionsRequest) (contract.DiscordInstructionsResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordInstructions(context.Context, contract.Principal, contract.DiscordInstructionsRequest) (contract.DiscordInstructionsResponse, *contract.Error)
		}); ok {
			return service.DiscordInstructions(ctx, who, req)
		}
		return contract.DiscordInstructionsResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordRead, func(ctx context.Context, who contract.Principal, req contract.DiscordReadRequest) (contract.DiscordReadResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordRead(context.Context, contract.Principal, contract.DiscordReadRequest) (contract.DiscordReadResponse, *contract.Error)
		}); ok {
			return service.DiscordRead(ctx, who, req)
		}
		return contract.DiscordReadResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodDiscordSend, func(ctx context.Context, who contract.Principal, req contract.DiscordSendRequest) (contract.DiscordSendResponse, *contract.Error) {
		if service, ok := a.service.(interface {
			DiscordSend(context.Context, contract.Principal, contract.DiscordSendRequest) (contract.DiscordSendResponse, *contract.Error)
		}); ok {
			return service.DiscordSend(ctx, who, req)
		}
		return contract.DiscordSendResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "Discord unavailable"}
	})
	call(t, contract.MethodOwnerTimezone, a.service.OwnerTimezone)
	call(t, contract.MethodOwnerAccountRoom, a.service.OwnerAccountRoom)
	call(t, contract.MethodRoomSet, a.service.RoomSet)
	call(t, contract.MethodRoomRepoAdd, a.service.RoomRepoAdd)
	call(t, contract.MethodRoomRepoRemove, a.service.RoomRepoRemove)
	call(t, contract.MethodRoomRepos, a.service.RoomRepos)
	call(t, contract.MethodRepoCISet, a.service.RepoCISet)
	call(t, contract.MethodSessionStart, a.service.SessionStart)
	call(t, contract.MethodComposeList, a.service.ComposeList)
	call(t, contract.MethodSessionMove, a.service.SessionMove)
	call(t, contract.MethodSessionClose, a.service.SessionClose)
	call(t, contract.MethodSessionSetProfile, a.service.SessionSetProfile)
	call(t, contract.MethodSessionSetSize, a.service.SessionSetSize)
	call(t, contract.MethodSessionRename, a.service.SessionRename)
	call(t, contract.MethodSessionAccount, a.service.SessionAccount)
	call(t, contract.MethodSessionResponsibilities, a.service.SessionResponsibilities)
	call(t, contract.MethodSessionSetAccount, a.service.SessionSetAccount)
	call(t, contract.MethodSessionSetBranch, a.service.SessionSetBranch)
	call(t, contract.MethodSessionClear, a.service.SessionClear)
	call(t, contract.MethodSessionReplaceBox, a.service.SessionReplaceBox)
	call(t, contract.MethodSessionRestart, a.service.SessionRestart)
	call(t, contract.MethodSessionRefresh, a.service.SessionRefresh)
	call(t, contract.MethodSessionSearch, a.service.SessionSearch)
	call(t, contract.MethodPostSearch, a.service.PostSearch)
	call(t, contract.MethodSearchPosts, a.service.SearchPosts)
	call(t, contract.MethodSearchSessions, a.service.SearchSessions)
	call(t, contract.MethodSearchRooms, a.service.SearchRooms)
	call(t, contract.MethodHistoryRead, a.service.HistoryRead)
	call(t, contract.MethodTranscriptDigest, a.service.TranscriptDigest)
	call(t, contract.MethodPrList, a.service.PrList)
	call(t, contract.MethodPrStatus, a.service.PrStatus)
	call(t, contract.MethodPrTrack, a.service.PrTrack)
	call(t, contract.MethodPrUntrack, a.service.PrUntrack)
	call(t, contract.MethodIssueList, a.service.IssueList)
	call(t, contract.MethodIssueStatus, a.service.IssueStatus)
	call(t, contract.MethodIssueTrack, a.service.IssueTrack)
	call(t, contract.MethodIssueUntrack, a.service.IssueUntrack)
	call(t, contract.MethodPost, func(ctx context.Context, p contract.Principal, req contract.PostRequest) (contract.PostResponse, *contract.Error) {
		if req.EndTurn && ctx.Value(canEndTurnKey{}) != true {
			return contract.PostResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "post --end-turn requires a turn-capable foreground shell; send a normal post without --end-turn"}
		}
		return a.service.Post(ctx, p, req)
	})
	call(t, contract.MethodEventsList, a.service.EventsList)
	call(t, contract.MethodShellOutput, a.service.ShellOutput)
	call(t, contract.MethodBoxStats, a.service.BoxStats)
	call(t, contract.MethodBoxStatsReport, a.service.BoxStatsReport)
	call(t, contract.MethodComputeAnswer, func(ctx context.Context, p contract.Principal, req contract.ComputeAnswerRequest) (contract.ComputeAnswerResponse, *contract.Error) {
		if sig, ok := ctx.Value(computeAnswerSignalsKey{}).(computeAnswerSignals); ok && req.Tool != nil {
			req.Tool.EndPosts = sig.endPosts
			req.Tool.TaskCompleted = sig.taskCompleted
		}
		return a.service.ComputeAnswer(ctx, p, req)
	})
	call(t, contract.MethodComputerChanged, a.service.ComputerChanged)
	call(t, contract.MethodComputerStart, func(ctx context.Context, p contract.Principal, req contract.ComputerStartRequest) (contract.ComputerStartResponse, *contract.Error) {
		if req.Session == "" {
			return contract.ComputerStartResponse{}, invalid()
		}
		return a.service.ComputerStart(ctx, p, req)
	})
	call(t, contract.MethodBrowserCreate, a.service.BrowserCreate)
	call(t, contract.MethodBrowserList, a.service.BrowserList)
	call(t, contract.MethodBrowserRemove, a.service.BrowserRemove)
	call(t, contract.MethodVoiceStatus, a.service.VoiceStatus)
	call(t, contract.MethodVoiceStop, a.service.VoiceStop)
	call(t, contract.MethodBoxHello, a.service.BoxHello)
	call(t, contract.MethodBoxCompacted, a.service.BoxCompacted)
	call(t, contract.MethodTurnOutput, a.service.TurnOutput)
	call(t, contract.MethodTurnActivity, a.service.TurnActivity)
	call(t, contract.MethodDeliveryDone, a.service.DeliveryDone)
	call(t, contract.MethodDiffSaved, a.service.DiffSaved)
	call(t, contract.MethodTranscriptAppend, a.service.TranscriptAppend)
	call(t, contract.MethodTranscriptFetch, a.service.TranscriptFetch)
	call(t, contract.MethodTranscriptRead, a.service.TranscriptRead)
	call(t, contract.MethodSessionWork, a.service.SessionWork)
	call(t, contract.MethodShellJobEnded, a.service.ShellJobEnded)
	call(t, contract.MethodShellJobRunning, a.service.ShellJobRunning)
	return t
}

// call registers a method that acts as the caller's principal.
func call[Req, Resp any](t map[contract.Method]method, m contract.Method, fn func(context.Context, contract.Principal, Req) (Resp, *contract.Error)) {
	callAs(t, m, func(ctx context.Context, c Caller, req Req) (Resp, *contract.Error) { return fn(ctx, c.Principal, req) })
}

// callAs registers a method that needs the whole caller.
func callAs[Req, Resp any](t map[contract.Method]method, m contract.Method, fn func(context.Context, Caller, Req) (Resp, *contract.Error)) {
	if _, ok := tools.MethodRule(m); !ok {
		panic("no method table entry for " + string(m))
	}
	t[m] = func(ctx context.Context, c Caller, body io.Reader) (any, *contract.Error) {
		req, problem := decodeBody[Req](body)
		if problem != nil {
			return nil, problem
		}
		if room := roomOf(req); room != nil && session(c) {
			if m == contract.MethodPost && *room != "" {
				// Post alone authorizes its narrow cross-room exception in the service and store.
			} else if problem := pinRoom(room, c); problem != nil {
				return nil, problem
			}
		}
		result, problem := fn(ctx, c, *req)
		if problem != nil {
			return nil, problem
		}
		return result, nil
	}
}

// invoke runs one method of the table for a caller: the method's access rule and scope first, then the method itself.
func (a *API) invoke(ctx context.Context, c Caller, m contract.Method, body io.Reader) (any, *contract.Error) {
	rule, _ := tools.MethodRule(m)
	if rule.Access == tools.OwnerAccess && !owner(c) {
		return nil, &contract.Error{Code: contract.ErrForbidden, Message: string(m) + " is the owner's. The room's root can run it with the owner CLI on the engine host (skill dyna-admin); ask your parent."}
	}
	allowed := allows(ctx, rule.Access, c) && (rule.Scope == "" || hasScope(c, rule.Scope))
	if c.toolCall {
		// A session's tool call reaches what its agent sees, and never a method of its box or its harness.
		allowed = rule.AgentVisible()
	}
	if !allowed {
		return nil, forbidden()
	}
	// A process in the box can also call the session API directly. This is
	// a work gate, not a gate on turn output, job events or tool answers.
	if box(c) && a.conversations != nil && rule.Scope != contract.ScopeRead {
		if problem := a.conversations.CheckRuntimeAdmission(ctx, c.Principal.Session); problem != nil {
			return nil, problem
		}
	}
	return a.methods[m](ctx, c, body)
}

// roomName is the room's name, or none when the engine has no lookup.
func (a *API) roomName(room contract.RoomID) contract.RoomName {
	if a.RoomName == nil {
		return ""
	}
	return a.RoomName(room)
}

// sessionForward runs a runtime's Dyna tool calls for its conversation's session through invoke, as the session's box socket
// runs them: in the session's room, and only the methods and operations its agent sees. An in-box agent's conversation runs
// none. The engine checks the conversation and its turn before it calls.
func (a *API) sessionForward(c Conversation) func(context.Context, contract.Method, []byte) ([]byte, *contract.Error) {
	caller := Caller{Principal: contract.Principal{Kind: contract.PrincipalSession, Session: c.Session}, Room: c.Room, RoomName: a.roomName(c.Room), toolCall: true}
	return func(ctx context.Context, m contract.Method, body []byte) ([]byte, *contract.Error) {
		if c.Agent != "" {
			return nil, forbidden()
		}
		if int64(len(body)) > bodyLimit(m) {
			return nil, &contract.Error{Code: contract.ErrTooLarge, Message: string(m) + " request is too large"}
		}
		result, problem := a.invoke(ctx, caller, m, bytes.NewReader(body))
		if problem != nil {
			return nil, problem
		}
		data, err := json.Marshal(result)
		if err != nil {
			return nil, &contract.Error{Code: contract.ErrUnavailable, Message: "invalid " + string(m) + " response"}
		}
		return data, nil
	}
}

// bodyLimit bounds a method's request body.
func bodyLimit(m contract.Method) int64 {
	if m == contract.MethodComputeAnswer {
		// The files a prompt shows come to 52 MiB at most, which base64 makes 70.
		return 80 << 20
	}
	return 4 << 20
}

// decodeBody reads a request body as exactly one JSON value of Req: an unknown field, a null or anything after the value is refused.
func decodeBody[Req any](body io.Reader) (*Req, *contract.Error) {
	var req *Req
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, badBody(err)
	}
	if req == nil {
		return nil, invalid()
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, invalid()
	}
	return req, nil
}

// streamBoxMessages flushes one NDJSON line per message. Closing the channel
// or requesting a drain ends the response normally. A disconnect, reset or
// failed write returns the reason the reader went away.
func streamBoxMessages(w http.ResponseWriter, r *http.Request, ch <-chan contract.BoxMessage, drain <-chan struct{}, admit func(contract.BoxMessageBody) *contract.Error) error {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher := http.NewResponseController(w)
	if err := flusher.Flush(); err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	for {
		select {
		case <-r.Context().Done():
			return r.Context().Err()
		case <-drain:
			return nil
		case message, ok := <-ch:
			if !ok {
				return nil
			}
			if admit != nil {
				if problem := admit(message.Body); problem != nil {
					if problem.Code == contract.ErrStale {
						continue
					}
					return errors.New(problem.Message)
				}
			}
			err := enc.Encode(message)
			if err == nil {
				err = flusher.Flush()
			}
			if err != nil {
				return err
			}
		}
	}
}

// badBody refuses a request body. The decode error, if any, names an unknown field the way the dyna tool does, so a
// client sees which field to drop; any other decode error stays a bare refusal.
func badBody(decode error) *contract.Error {
	if field, unknown := strings.CutPrefix(decode.Error(), "json: unknown field "); unknown {
		return &contract.Error{Code: contract.ErrInvalid, Message: "unknown field " + field}
	}
	return invalid()
}
func invalid() *contract.Error {
	return &contract.Error{Code: contract.ErrInvalid, Message: "invalid request"}
}
func forbidden() *contract.Error {
	return &contract.Error{Code: contract.ErrForbidden, Message: "forbidden"}
}
func writeError(w http.ResponseWriter, err *contract.Error) {
	status := http.StatusInternalServerError
	switch err.Code {
	case contract.ErrInvalid, contract.ErrCrossRoomAttachment, contract.ErrCommandTooLong:
		status = http.StatusBadRequest
	case contract.ErrForbidden, contract.ErrNoGrant:
		status = http.StatusForbidden
	case contract.ErrNotFound:
		status = http.StatusNotFound
	case contract.ErrConflict, contract.ErrRoomLimited, contract.ErrProfileExists, contract.ErrStale, contract.ErrMoveBusy, contract.ErrHasChildren, contract.ErrParentClosing, contract.ErrSessionClosing, contract.ErrPortTaken, contract.ErrPortPrivileged:
		status = http.StatusConflict
	case contract.ErrTooLarge:
		status = http.StatusRequestEntityTooLarge
	case contract.ErrRateLimited:
		status = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "60")
	case contract.ErrUnavailable, contract.ErrReconnectUnavailable:
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(err)
}

// feedHandler serves a feed service's per-service Unix socket. The socket listener fixes the service ID, room
// and name, so no token is needed and a service cannot spoof another service or room.
func (a *API) feedHandler(id contract.ServiceID, room contract.RoomID, name contract.ServiceName) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var req contract.FeedMessageRequest
		const bodyLimit = 128 << 10
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, bodyLimit))
		if err := dec.Decode(&req); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeError(w, &contract.Error{Code: contract.ErrTooLarge, Message: "request body too large"})
				return
			}
			writeError(w, invalid())
			return
		}
		var extra json.RawMessage
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			writeError(w, invalid())
			return
		}
		resp, problem := a.service.ServiceFeedMessage(r.Context(), id, room, name, req)
		if problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("GET /v1/outbox", func(w http.ResponseWriter, r *http.Request) {
		wait := 25 * time.Second
		if raw := r.URL.Query().Get("wait"); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d < 0 {
				writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "wait must be a non-negative duration"})
				return
			}
			wait = d
		}
		limit := 20
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				writeError(w, &contract.Error{Code: contract.ErrInvalid, Message: "limit must be a positive integer"})
				return
			}
			limit = n
		}
		resp, problem := a.service.ServiceFeedOutbox(r.Context(), id, wait, limit)
		if problem != nil {
			if r.Context().Err() != nil {
				return
			}
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("POST /v1/outbox/{id}", func(w http.ResponseWriter, r *http.Request) {
		msgID := r.PathValue("id")
		if problem := a.service.ServiceFeedAck(r.Context(), id, msgID); problem != nil {
			writeError(w, problem)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	return mux
}
