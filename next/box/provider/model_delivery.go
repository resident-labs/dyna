package provider

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// This is a private HTTP/2 control stream on the same connection as the
// response. It is neither routed through the engine API nor replayed.
const deliveryPath = "/.dyna-link/model-delivery"

func (c *ClientConnection) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(req.URL.Path, "/model/") {
		return c.ClientConn.RoundTrip(req)
	}
	out := req.Clone(req.Context())
	out.Header.Set(contract.ModelDeliveryHeader, "1")
	resp, err := c.ClientConn.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	id := resp.Header.Get(contract.ModelDeliveryHeader)
	resp.Header.Del(contract.ModelDeliveryHeader)
	if id != "" {
		resp.Body = &deliveryBody{resp.Body, sync.OnceFunc(func() {
			// An early Close abandons the response. In either case the worker
			// no longer needs the link, even if its caller has canceled.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ack, _ := http.NewRequestWithContext(ctx, "POST", "http://dyna"+deliveryPath, nil)
			ack.Header.Set(contract.ModelDeliveryHeader, id)
			if reply, err := c.ClientConn.RoundTrip(ack); err == nil {
				reply.Body.Close()
			}
		})}
	}
	return resp, nil
}

type deliveryBody struct {
	io.ReadCloser
	release func()
}

func (b *deliveryBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.release()
	}
	return n, err
}

func (b *deliveryBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}

// One registry per link. A nil entry belongs to a running handler. A non-nil
// entry holds just the drain release and a timeout, never a request or body.
type modelReceipts struct {
	next    http.Handler
	mu      sync.Mutex
	pending map[string]func()
}

func (s *modelReceipts) release(id string) {
	s.mu.Lock()
	done := s.pending[id]
	delete(s.pending, id)
	s.mu.Unlock()
	if done != nil {
		done()
	}
}

func (s *modelReceipts) close() {
	s.mu.Lock()
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, done := range pending {
		if done != nil {
			done()
		}
	}
}

func (s *modelReceipts) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	marker := r.Header.Get(contract.ModelDeliveryHeader)
	r.Header.Del(contract.ModelDeliveryHeader)
	if r.URL.Path == deliveryPath {
		if r.Method == http.MethodPost {
			s.release(marker)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if marker != "1" || !strings.HasPrefix(r.URL.Path, "/model/") {
		s.next.ServeHTTP(w, r)
		return
	}
	id := rand.Text()
	s.mu.Lock()
	if s.pending == nil || len(s.pending) >= 128 {
		s.mu.Unlock()
		http.Error(w, "too many outstanding model responses", http.StatusServiceUnavailable)
		return
	}
	s.pending[id] = nil
	s.mu.Unlock()
	out := &deliveryWriter{ResponseWriter: w, id: id}
	returned := false
	defer func() {
		done := out.done
		s.mu.Lock()
		_, pending := s.pending[id]
		if done != nil && pending && returned && r.Context().Err() == nil {
			// The response may stream for hours. Only start the lost-receipt
			// timeout after the handler has finished writing it.
			timer := time.AfterFunc(time.Minute, func() { s.release(id) })
			s.pending[id] = func() { timer.Stop(); done() }
			s.mu.Unlock()
			return
		}
		// Handler aborted, caller already left, or this link was lost.
		delete(s.pending, id)
		s.mu.Unlock()
		if done != nil {
			done()
		}
	}()
	s.next.ServeHTTP(out, r)
	returned = true
}

type deliveryWriter struct {
	http.ResponseWriter
	id   string
	done func()
}

func (w *deliveryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *deliveryWriter) Flush()                      { _ = http.NewResponseController(w.ResponseWriter).Flush() }

// ReverseProxy clears response headers after forwarding informational 1xx
// responses. Keep the private marker on the final response only.
func (w *deliveryWriter) WriteHeader(status int) {
	if status < 200 {
		w.Header().Del(contract.ModelDeliveryHeader)
	} else if w.done != nil {
		w.Header().Set(contract.ModelDeliveryHeader, w.id)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *deliveryWriter) AfterModelDelivery(done func()) {
	w.done = done
	w.Header().Set(contract.ModelDeliveryHeader, w.id)
}
