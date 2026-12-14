package provider

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Speak the real HTTP/2 link protocol without an engine, provider or clock.
func attachModelLink(t *testing.T, tr *transport, handler http.HandlerFunc) *workerLink {
	t.Helper()
	server, client := net.Pipe()
	go ServeLink(t.Context(), server, handler)
	conn, err := ClientLink(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	link := &workerLink{conn, make(chan struct{})}
	if old := tr.active.Swap(link); old != nil {
		close(old.replaced)
		old.Close()
	}
	return link
}

func TestWorkerModelWaitsForReplacement(t *testing.T) {
	for _, dead := range []bool{false, true} {
		name, pin := "draining", contract.TurnHeader
		if dead {
			name, pin = "disconnected", contract.HandoffHeader
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tr transport
				first := attachModelLink(t, &tr, func(w http.ResponseWriter, r *http.Request) {
					if dead || r.Header.Get(pin) != "original" {
						t.Error("unexpected first request")
					}
					// Refuse before reading the upload, as the drain does.
					w.Header().Set(contract.ModelNotAdmittedHeader, "draining")
					w.WriteHeader(503)
				})
				if dead {
					first.Close()
				}
				payload := strings.Repeat("x", 2<<20)
				req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://dyna/model/v1/messages?x=1", io.NopCloser(strings.NewReader(payload)))
				req.Header.Set(pin, "original")
				if !dead {
					req.ContentLength = int64(len(payload))
				}
				done := make(chan error, 1)
				go func() {
					resp, err := tr.RoundTrip(req)
					if err == nil {
						resp.Body.Close()
						if resp.StatusCode != 201 {
							err = errors.New(resp.Status)
						}
					}
					done <- err
				}()
				synctest.Wait()
				if len(done) != 0 {
					t.Fatalf("did not wait: %v", <-done)
				}
				attachModelLink(t, &tr, func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil || string(body) != payload || r.Method != "POST" || r.URL.RequestURI() != "/model/v1/messages?x=1" || r.Header.Get(pin) != "original" {
						t.Errorf("changed request: %s %s pin=%q bytes=%d err=%v", r.Method, r.URL, r.Header.Get(pin), len(body), err)
					}
					w.WriteHeader(201)
				})
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestWorkerDoesNotWaitOrReplayWithoutModelReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		status     int
		receipt    []string
	}{
		{"tool", "/v1/mcp/tool/", 503, []string{"draining"}},
		{"provider", "/model/v1/messages", 503, nil},
		{"wrong status", "/model/v1/messages", 500, []string{"draining"}},
		{"wrong value", "/model/v1/messages", 503, []string{"other"}},
		{"ambiguous", "/model/v1/messages", 503, []string{"draining", "other"}},
		{"disconnect after upload", "/model/v1/messages", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tr transport
				attachModelLink(t, &tr, func(w http.ResponseWriter, r *http.Request) {
					if tc.status == 0 {
						io.Copy(io.Discard, r.Body)
						tr.active.Load().Close()
						return
					}
					for _, v := range tc.receipt {
						w.Header().Add(contract.ModelNotAdmittedHeader, v)
					}
					w.WriteHeader(tc.status)
				})
				req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://dyna"+tc.path, strings.NewReader("payload"))
				start := time.Now()
				resp, err := tr.RoundTrip(req)
				if time.Since(start) != 0 {
					t.Fatal("waited for a replacement without proof of refusal")
				}
				if tc.status == 0 {
					if err == nil {
						t.Fatal("disconnect did not fail")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != tc.status {
					t.Fatal(resp.Status)
				}
			})
		})
	}
}

func TestWorkerModelWaitBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tr transport
		attachModelLink(t, &tr, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(contract.ModelNotAdmittedHeader, "draining")
			w.WriteHeader(503)
		})
		req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://dyna/model/v1/messages", nil)
		start := time.Now()
		if _, err := tr.RoundTrip(req); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 2*time.Minute {
			t.Fatalf("waited %v: %v", time.Since(start), err)
		}
	})
}

func TestWorkerModelKeepsOnlyAdmissibleUploads(t *testing.T) {
	const size = contract.MaxModelRequestBytes + 1024
	for _, length := range []int64{size, -1} {
		source := &io.LimitedReader{R: zeros{}, N: size}
		req, _ := http.NewRequestWithContext(t.Context(), "POST", "http://dyna/model/v1/messages", source)
		req.ContentLength = length
		out, err := keepModelBody(req)
		if err != nil {
			t.Fatal(err)
		}
		if source.N < size-(contract.MaxModelRequestBytes+1) || (length == size && source.N != size) || out.GetBody != nil {
			t.Fatalf("buffered oversized request: length=%d unread=%d", length, source.N)
		}
		n, err := io.Copy(io.Discard, out.Body)
		out.Body.Close()
		if n != size || err != nil {
			t.Fatalf("streamed %d bytes: %v", n, err)
		}
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
