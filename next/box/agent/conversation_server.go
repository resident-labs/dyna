package agent

import (
	"context"
	"crypto/rand"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/harness/acp"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Workers of one provider share loopback, but not engine clients or tools.
// Each new listener gets a private header shared only with its own harness.
const conversationHeader = "X-Dyna-Conversation"

type conversationServer struct {
	*http.Server
	URL     string
	Headers map[string]string
	Errors  <-chan error
	// The channel and loopback handlers take a shared lock while entering
	// the harness. Once parked, admit nothing more through shutdown.
	gate   sync.RWMutex
	parked bool
}

func (s *conversationServer) Models(textOnly ...contract.TextOnlyModel) ModelsConfig {
	return modelsAt(s.URL, s.Headers, textOnly...)
}

func serveConversation(ctx context.Context, client *http.Client, pin func() (contract.TurnID, string), mux *http.ServeMux) (*conversationServer, error) {
	proxy := modelRoute(client.Transport)
	mux.Handle("/v1/", proxy)
	return serveScoped(ctx, pin, mux)
}

// sandboxServer names the tool server behind server to a harness.
func sandboxServer(server *conversationServer) acp.MCPServer {
	return acp.MCPServer{Name: "sandbox", URL: server.URL + agySandboxPath, Headers: server.Headers}
}

// servePigTools serves a PiG agent's tools on a listener of their own.
func servePigTools(ctx context.Context, tools []compute.Tool, turn func() contract.TurnID) (*conversationServer, error) {
	sandbox, mux := sandboxmcp.New(tools, turn), http.NewServeMux()
	sandbox.ServePiG()
	mux.Handle(agySandboxPath, sandbox)
	return serveScoped(ctx, func() (contract.TurnID, string) { return turn(), "" }, mux)
}

// serveScoped grants no default routes. An ACP role gets only the MCP
// handlers for that role, never the session's model or Dyna endpoints.
func serveScoped(ctx context.Context, pin func() (contract.TurnID, string), mux *http.ServeMux) (*conversationServer, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	token := rand.Text()
	errs := make(chan error, 1)
	server := &conversationServer{URL: "http://" + listener.Addr().String(), Headers: map[string]string{conversationHeader: token}, Errors: errs}
	server.Server = &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(conversationHeader) != token {
				http.Error(w, "wrong conversation", http.StatusForbidden)
				return
			}
			server.gate.RLock()
			defer server.gate.RUnlock()
			if server.parked {
				http.Error(w, "conversation parked", http.StatusServiceUnavailable)
				return
			}
			r.Header.Del(conversationHeader)
			r.Header.Del(contract.TurnHeader)
			r.Header.Del(contract.HandoffHeader)
			turn, handoff := pin()
			// A new turn waits for an in-progress summary before calling
			// the model. Do not relabel that summary as the new turn.
			if handoff != "" {
				r.Header.Set(contract.HandoffHeader, handoff)
			} else if turn != "" {
				r.Header.Set(contract.TurnHeader, string(turn))
			}
			mux.ServeHTTP(w, r)
		}),
	}
	go func() { errs <- server.Serve(listener) }()
	return server, nil
}
