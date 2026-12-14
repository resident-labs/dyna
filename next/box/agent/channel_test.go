package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestRunningSumIsTheChecksumOfThisBinary(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(data)
	got, err := runningSum()
	if err != nil {
		t.Fatal(err)
	}
	if got != hex.EncodeToString(want[:]) {
		t.Fatalf("sum=%s, want %x", got, want)
	}
}

func TestChannelReportsBinaryOnEveryConnection(t *testing.T) {
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Query().Get("binary"))
		if len(seen) == 2 {
			_, _ = w.Write([]byte("{\"type\":\"shell.watch.stop\",\"body\":{}}\n"))
		}
	}))
	defer server.Close()
	c := &Client{http: server.Client()}
	c.http.Transport = rewriteTransport{base: server.URL, next: c.http.Transport}
	done := errors.New("second connection reached the handler")
	err := c.Channel(context.Background(), "abc", func(contract.BoxMessage) error { return done }, func(bool) {})
	if !errors.Is(err, done) || len(seen) != 2 || seen[0] != "abc" || seen[1] != "abc" {
		t.Fatalf("err=%v seen=%v", err, seen)
	}
}

func TestChannelReconnectsAfterAnHTTP2StreamReset(t *testing.T) {
	var connections atomic.Int32
	client := &Client{http: conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if connections.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"type":`))
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write([]byte(`{"type":"shell.watch.stop","body":{}}`))
	}))}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := errors.New("second connection reached the handler")
	err := client.Channel(ctx, "", func(contract.BoxMessage) error { return done }, func(bool) {})
	if !errors.Is(err, done) || connections.Load() != 2 {
		t.Fatalf("error %v after %d connections", err, connections.Load())
	}
}

func TestChannelStillRejectsMalformedMessages(t *testing.T) {
	client := &Client{http: conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"type":!}`))
	}))}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := client.Channel(ctx, "", func(contract.BoxMessage) error { return nil }, func(bool) {})
	if err == nil || ctx.Err() != nil {
		t.Fatalf("malformed message: %v", err)
	}
}

// conversationClient is the host-supplied HTTP/2 link to one fake engine.
func conversationClient(t *testing.T, handler http.Handler) *http.Client {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	engine := httptest.NewUnstartedServer(handler)
	engine.Config.Protocols = protocols
	engine.Start()
	t.Cleanup(engine.Close)
	transport := &http.Transport{Protocols: protocols, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", engine.Listener.Addr().String())
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}
