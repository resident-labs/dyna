package logging

import (
	"encoding/base64"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
)

// DynaSelectedAuthHeader names the credential that served a Dyna request, its ID encoded as the engine encodes eligible IDs
// (base64url without padding). Dyna's engine reads it to see a session move to another account.
const DynaSelectedAuthHeader = "X-Dyna-Selected-Auth"

const ginDynaSelectedAuthKey = "__dyna_selected_auth__"

// dynaSelectedAuth holds the latest credential selected for a request until its response headers are committed. The
// scheduler selects on its own goroutine and may select again on a retry, so the latest selection before the commit wins.
type dynaSelectedAuth struct {
	mu sync.Mutex
	id string
}

// DynaSelectedAuthMiddleware puts the selected credential in the response headers just before they are committed, as
// CPATraceIDMiddleware does for its trace ID. It wraps the writer before any handler runs, so a flusher a handler takes
// early commits through it too. Only a request DynaSelectedAuthCallback was asked for sets the header.
func DynaSelectedAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		state := &dynaSelectedAuth{}
		c.Set(ginDynaSelectedAuthKey, state)
		c.Writer = &dynaSelectedAuthWriter{ResponseWriter: c.Writer, state: state}
		c.Next()
	}
}

// DynaSelectedAuthCallback returns the callback that records the credential selected for the request, or nil when the
// middleware is not installed.
func DynaSelectedAuthCallback(c *gin.Context) func(string) {
	if c == nil {
		return nil
	}
	value, exists := c.Get(ginDynaSelectedAuthKey)
	state, ok := value.(*dynaSelectedAuth)
	if !exists || !ok {
		return nil
	}
	return func(authID string) {
		state.mu.Lock()
		state.id = strings.TrimSpace(authID)
		state.mu.Unlock()
	}
}

type dynaSelectedAuthWriter struct {
	gin.ResponseWriter
	state *dynaSelectedAuth
}

func (w *dynaSelectedAuthWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *dynaSelectedAuthWriter) WriteHeader(statusCode int) {
	w.apply()
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *dynaSelectedAuthWriter) WriteHeaderNow() {
	w.apply()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *dynaSelectedAuthWriter) Write(data []byte) (int, error) {
	w.apply()
	return w.ResponseWriter.Write(data)
}

func (w *dynaSelectedAuthWriter) WriteString(data string) (int, error) {
	w.apply()
	return w.ResponseWriter.WriteString(data)
}

func (w *dynaSelectedAuthWriter) Flush() { _ = w.FlushError() }

// FlushError keeps the header on a streamed response while forwarding transport errors.
func (w *dynaSelectedAuthWriter) FlushError() error {
	w.apply()
	return httpwire.FlushResponse(w.ResponseWriter)
}

func (w *dynaSelectedAuthWriter) apply() {
	if w.ResponseWriter.Written() {
		return
	}
	w.state.mu.Lock()
	id := w.state.id
	w.state.mu.Unlock()
	if id != "" {
		w.ResponseWriter.Header().Set(DynaSelectedAuthHeader, base64.RawURLEncoding.EncodeToString([]byte(id)))
	}
}
