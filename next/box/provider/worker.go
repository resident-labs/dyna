package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// ParkedExit is the worker's explicit acknowledgement of both settlement and
// successful adapter shutdown. Any other exit permanently ends this worker.
const ParkedExit = 78

var ErrParked = errors.New("provider worker parked")

// ErrStateLost is a clean terminal refusal: the adapter could not reopen the
// exact state and knows no child remains. A joined shutdown error is not clean.
var ErrStateLost = errors.New("provider conversation state lost")

type workerKey struct{}
type lifecycle struct {
	resume   bool
	adapter  contract.Harness
	proxy    string
	home     string
	listener *net.UnixListener
	idle     atomic.Pointer[idleCheck]
	ended    chan struct{} // closed when the adapter has returned; nil until it runs
}

// joined waits for the adapter to return. A lifecycle that never ran one has nothing to wait for.
func (l *lifecycle) joined(limit time.Duration) bool {
	if l.ended == nil {
		return true
	}
	select {
	case <-l.ended:
		return true
	case <-time.After(limit):
		return false
	}
}

type idleCheck struct {
	after   time.Duration
	settled func() bool
}

// Use the original minute poll before a worker connects and for the long
// idle window. A shorter grace period needs finer disconnect detection and
// a quicker recheck when the transcript is busy at the first checkpoint.
func (l *lifecycle) poll() {
	interval := time.Minute
	if check := l.idle.Load(); check != nil {
		interval = min(interval, check.after/10)
	}
	l.listener.SetDeadline(time.Now().Add(interval))
}

// SetIdleCheck registers the adapter's settlement proof. No callback means no
// eviction: a closed link is not evidence of a quiet turn or a synced transcript.
func SetIdleCheck(ctx context.Context, after time.Duration, check func() bool) {
	if life, ok := ctx.Value(workerKey{}).(*lifecycle); ok && check != nil {
		life.idle.Store(&idleCheck{after: after, settled: check})
		if after < 10*time.Minute {
			life.poll() // shorten the first Accept already waiting for a reconnect
		}
	}
}

// Adapter is the harness selected by the activation, independently of the engine hello.
func Adapter(ctx context.Context) contract.Harness {
	if life, ok := ctx.Value(workerKey{}).(*lifecycle); ok {
		return life.adapter
	}
	return ""
}

// Proxy is the manager's container-local host:port, absent for PiG.
func Proxy(ctx context.Context) string {
	if life, ok := ctx.Value(workerKey{}).(*lifecycle); ok {
		return life.proxy
	}
	return ""
}

// Home is the conversation's private folder. Conversations can share a process, so
// neither the HOME variable nor the working directory of the process names it.
func Home(ctx context.Context) string {
	if life, ok := ctx.Value(workerKey{}).(*lifecycle); ok {
		return life.home
	}
	return ""
}

// Resuming requires the adapter to open this exact worker's settled state.
// Missing state must fail, not start a new conversation under the same key.
func Resuming(ctx context.Context) bool {
	life, ok := ctx.Value(workerKey{}).(*lifecycle)
	return ok && life.resume
}

// Worker serves the one conversation whose listener it inherits, or, as the
// runtime's shared process, every conversation that the manager hands it.
func Worker(ctx context.Context, run func(context.Context, *http.Client) error) error {
	file := os.NewFile(3, "worker")
	if os.Getenv("DYNA_PROVIDER_SHARED") == "1" {
		conn, err := net.FileConn(file)
		file.Close()
		if err != nil {
			return err
		}
		orders, ok := conn.(*net.UnixConn)
		if !ok {
			conn.Close()
			return errors.New("shared worker requires the manager's socket")
		}
		return serveShared(ctx, orders, run)
	}
	listener, err := fileListener(file)
	if err != nil {
		return err
	}
	life := &lifecycle{
		listener: listener, resume: os.Getenv("DYNA_RESUME") == "1", home: os.Getenv("HOME"),
		adapter: contract.Harness(os.Getenv("DYNA_PROVIDER_ADAPTER")), proxy: os.Getenv("DYNA_PROVIDER_PROXY"),
	}
	return life.serve(ctx, run)
}

func fileListener(file *os.File) (*net.UnixListener, error) {
	listener, err := net.FileListener(file)
	file.Close()
	if err != nil {
		return nil, err
	}
	local, ok := listener.(*net.UnixListener)
	if !ok {
		listener.Close()
		return nil, errors.New("worker requires a private local listener")
	}
	return local, nil
}

type workerLink struct {
	*ClientConnection
	replaced chan struct{}
}

type transport struct {
	active atomic.Pointer[workerLink]
}

// CurrentLink binds a terminal request and its replacement signal to the
// same connection. A swap cannot move that request onto the next link.
func (t *transport) CurrentLink() (http.RoundTripper, <-chan struct{}) {
	link := t.active.Load()
	return link, link.replaced
}

// A disconnect after sending tells us nothing about admission. Only a
// draining engine's explicit refusal permits one send on a replacement.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(req.URL.Path, "/model/") {
		return t.active.Load().RoundTrip(req)
	}
	req, err := keepModelBody(req)
	if err != nil {
		return nil, err
	}
	// Bound only the wait for a replacement, not a healthy model stream.
	wait, cancel := context.WithTimeout(req.Context(), 2*time.Minute)
	defer cancel()
	link, err := t.modelLink(wait, nil)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	resp, err := link.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusServiceUnavailable || (req.Body != nil && req.GetBody == nil) {
		return resp, err
	}
	receipt := resp.Header.Values(contract.ModelNotAdmittedHeader)
	if len(receipt) != 1 || receipt[0] != "draining" {
		return resp, nil
	}
	resp.Body.Close()
	next, err := t.modelLink(wait, link)
	if err != nil {
		return nil, err
	}
	retry := req.Clone(req.Context()) // keep the original turn or handoff pin
	if req.GetBody != nil {
		retry.Body, err = req.GetBody()
		if err != nil {
			return nil, err
		}
	}
	return next.RoundTrip(retry)
}

func (t *transport) modelLink(ctx context.Context, after *workerLink) (*workerLink, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		link := t.active.Load()
		if link != after && link.Err() == nil {
			return link, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-link.replaced:
		}
	}
}

// ReverseProxy supplies a streaming body. Keep at most the engine's model
// limit plus one byte; larger uploads stream once for the engine's own 413.
func keepModelBody(req *http.Request) (*http.Request, error) {
	if req.Body == nil || req.GetBody != nil || req.ContentLength > contract.MaxModelRequestBytes {
		return req, nil
	}
	var body bytes.Buffer
	if req.ContentLength > 0 {
		body.Grow(int(req.ContentLength) + bytes.MinRead) // leave room for the EOF read
	}
	_, err := body.ReadFrom(io.LimitReader(req.Body, contract.MaxModelRequestBytes+1))
	if err != nil {
		req.Body.Close()
		return nil, err
	}
	out := req.Clone(req.Context())
	if body.Len() > contract.MaxModelRequestBytes {
		out.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(&body, req.Body), req.Body}
		return out, nil
	}
	req.Body.Close()
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body.Bytes())), nil }
	out.Body, _ = out.GetBody()
	return out, nil
}

// serve keeps one Runner alive across successive engine connections. A
// replacement link supersedes the previous one, not the conversation itself.
func (life *lifecycle) serve(ctx context.Context, run func(context.Context, *http.Client) error) error {
	listener := life.listener
	ctx = context.WithValue(ctx, workerKey{}, life)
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
	var disconnected time.Time
	for {
		// Only this loop accepts a new link. An eviction can never race a
		// message from a freshly reconnected engine.
		life.poll()
		conn, err := listener.Accept()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			active := t.active.Load()
			if active == nil {
				// The engine disappeared before the first connection.
				// No adapter ran; an existing park is still intact.
				if life.resume {
					return ErrParked
				}
				return nil
			}
			if active.Err() == nil {
				continue
			}
			if disconnected.IsZero() {
				disconnected = time.Now()
				continue
			}
			check := life.idle.Load()
			if check == nil || time.Since(disconnected) < check.after || !check.settled() {
				continue
			}
			cancel()
			select {
			case err := <-result:
				if err != nil {
					return err
				}
				return ErrParked
			case <-time.After(5 * time.Second):
				return errors.New("worker did not confirm idle shutdown")
			}
		}
		if err != nil {
			if ctx.Err() != nil && t.active.Load() != nil {
				return <-result
			}
			return err
		}
		session, err := ClientLink(ctx, conn)
		if err != nil {
			conn.Close()
			continue
		}
		disconnected = time.Time{}
		if old := t.active.Swap(&workerLink{session, make(chan struct{})}); old != nil {
			close(old.replaced)
			old.Close()
		} else {
			life.ended = make(chan struct{})
			go func() {
				defer close(life.ended)
				result <- run(ctx, &http.Client{Transport: &t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
				cancel()
			}()
		}
	}
}
