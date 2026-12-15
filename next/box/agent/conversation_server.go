package agent

import (
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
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

func (s *conversationServer) CoreModels(textOnly ...contract.TextOnlyModel) ModelsConfig {
	return coreModelsCopy(modelsAt(s.URL, s.Headers, textOnly...))
}

// roomMCP exposes only the names granted by the engine, through its checked
// route. The runtime never receives an add-on command, URL or environment.
func (s *conversationServer) roomMCP(names []string) map[string]pig.MCPServer {
	servers := make(map[string]pig.MCPServer, len(names))
	for _, name := range names {
		servers[name] = pig.MCPServer{URL: s.URL + contract.RuntimeMCPPath + url.PathEscape(name) + "/", Headers: s.Headers, Exposure: "deferred"}
	}
	return servers
}

func serveConversation(ctx context.Context, client *http.Client, pin func() (contract.TurnID, string), mux *http.ServeMux) (*conversationServer, error) {
	proxy := modelRoute(client.Transport)
	mux.Handle("/v1/", proxy)
	for _, path := range []string{"/github/", contract.GitHubAgyPath, contract.GitHubReadPath} {
		mux.Handle(path, proxy)
	}
	mux.Handle(contract.RuntimeMCPPath, roomMCPRoute(client.Transport))
	return serveScoped(ctx, pin, mux)
}

// Room servers use streamable HTTP MCP, not the model path rewrite.
func roomMCPRoute(transport http.RoundTripper) http.Handler {
	return &httputil.ReverseProxy{Transport: transport, FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host = "http", "dyna"
	}}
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
