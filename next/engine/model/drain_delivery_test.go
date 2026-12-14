package model

import (
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
)

func drainLink(t *testing.T, d *Drain, next http.HandlerFunc) *provider.ClientConnection {
	t.Helper()
	server, client := net.Pipe()
	go provider.ServeLink(t.Context(), server, d.Conversation(next))
	link, err := provider.ClientLink(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { link.Close() })
	return link
}

// The shutdown path closes the bridge as soon as Begin resolves. Returning
// from ServeHTTP alone is too early: HTTP/2 hasn't sent END_STREAM yet.
func TestConversationDrainWaitsForWorkerEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := NewDrain()
		const terminal = "data: [DONE]\n\n"
		link := drainLink(t, d, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/model/v1/responses" || r.Header.Get(contract.ModelDeliveryHeader) != "" {
				t.Errorf("link control reached model: %v", r)
			}
			w.WriteHeader(http.StatusEarlyHints)
			clear(w.Header()) // as ReverseProxy does after forwarding 1xx
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			io.WriteString(w, terminal)
		})
		call := func(status int) *http.Response {
			t.Helper()
			r, _ := http.NewRequestWithContext(t.Context(), "POST", "http://dyna/model/v1/responses", strings.NewReader("{}"))
			resp, err := link.RoundTrip(r)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != status || resp.Header.Get(contract.ModelDeliveryHeader) != "" {
				t.Fatalf("unexpected response: %d %v", resp.StatusCode, resp.Header)
			}
			return resp
		}
		resp := call(200)
		synctest.Wait() // handler returned, worker has not read the response
		zero := d.Begin()
		select {
		case <-zero:
			t.Fatal("drained before worker read the response")
		default:
		}
		late := call(503)
		if late.Header.Get(contract.ModelNotAdmittedHeader) != "draining" {
			t.Fatal("missing refusal")
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != terminal {
			t.Fatalf("terminal event: %q, %v", body, err)
		}
		select {
		case <-zero:
			t.Fatal("drained before refusal delivered")
		default:
		}
		late.Body.Close()
		select {
		case <-zero:
		default:
			t.Fatal("worker receipts did not release drain")
		}
	})
}

func TestConversationDrainAbandonedResponseStillWaitsForHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := NewDrain()
		release := make(chan struct{})
		link := drainLink(t, d, func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			<-release
		})
		r, _ := http.NewRequestWithContext(t.Context(), "POST", "http://dyna/model/v1/responses", nil)
		resp, err := link.RoundTrip(r)
		if err != nil {
			t.Fatal(err)
		}
		zero := d.Begin()
		resp.Body.Close()
		synctest.Wait()
		select {
		case <-zero:
			t.Fatal("early close released a running handler")
		default:
		}
		close(release)
		synctest.Wait()
		select {
		case <-zero:
		default:
			t.Fatal("abandoned response leaked a hold")
		}
	})
}

func TestConversationDrainBoundsMissingReceipts(t *testing.T) {
	for _, name := range []string{"old worker", "lost link", "no receipt"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := NewDrain()
				link := drainLink(t, d, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
				r, _ := http.NewRequestWithContext(t.Context(), "POST", "http://dyna/model/v1/messages", nil)
				if name != "old worker" {
					r.Header.Set(contract.ModelDeliveryHeader, "1")
				}
				resp, err := link.ClientConn.RoundTrip(r) // bypass the worker's receipt sender
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				synctest.Wait()
				start := time.Now()
				zero := d.Begin()
				if name == "lost link" {
					link.Close()
				}
				<-zero
				var want time.Duration
				if name == "no receipt" {
					want = time.Minute
				}
				if elapsed := time.Since(start); elapsed != want {
					t.Fatalf("drain waited %v, want %v", elapsed, want)
				}
			})
		})
	}
}
