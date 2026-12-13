package provider

import (
	"context"
	"net"
	"net/http"
	"os"
	"sync/atomic"

	"golang.org/x/net/http2"
)

// Worker keeps one Runner alive across successive engine connections. A
// replacement link supersedes the previous one, not the conversation itself.
func Worker(ctx context.Context, run func(context.Context, *http.Client) error) error {
	file := os.NewFile(3, "conversation-listener")
	listener, err := net.FileListener(file)
	file.Close()
	if err != nil {
		return err
	}
	return serveWorker(ctx, listener, run)
}

type transport struct {
	active atomic.Pointer[http2.ClientConn]
}

// RoundTrip sends exactly once. On disconnect the caller owns any recovery;
// only it can know whether a request is safe to issue again.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.active.Load().RoundTrip(req)
}

func serveWorker(ctx context.Context, listener net.Listener, run func(context.Context, *http.Client) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	defer listener.Close()
	var t transport
	defer func() {
		if last := t.active.Load(); last != nil {
			last.Close()
		}
	}()
	result := make(chan error, 1)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil && t.active.Load() != nil {
				return <-result
			}
			return err
		}
		session, err := new(http2.Transport).NewClientConn(conn)
		if err != nil {
			conn.Close()
			continue
		}
		if old := t.active.Swap(session); old != nil {
			old.Close()
		} else {
			go func() {
				result <- run(ctx, &http.Client{Transport: &t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
				cancel()
			}()
		}
	}
}
