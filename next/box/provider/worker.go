package provider

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"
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
	proxy    string
	listener *net.UnixListener
	idle     atomic.Pointer[idleCheck]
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

// AgyProxy is the manager's container-local host:port, absent for PiG.
func AgyProxy(ctx context.Context) string {
	if life, ok := ctx.Value(workerKey{}).(*lifecycle); ok {
		return life.proxy
	}
	return ""
}

// Resuming requires the adapter to open this exact worker's settled state.
// Missing state must fail, not start a new conversation under the same key.
func Resuming(ctx context.Context) bool {
	life, ok := ctx.Value(workerKey{}).(*lifecycle)
	return ok && life.resume
}

// Worker keeps one Runner alive across successive engine connections. A
// replacement link supersedes the previous one, not the conversation itself.
func Worker(ctx context.Context, run func(context.Context, *http.Client) error) error {
	file := os.NewFile(3, "conversation-listener")
	listener, err := net.FileListener(file)
	file.Close()
	if err != nil {
		return err
	}
	local, ok := listener.(*net.UnixListener)
	if !ok {
		listener.Close()
		return errors.New("worker requires a private local listener")
	}
	return serveWorker(ctx, local, run)
}

type workerLink struct {
	*http.ClientConn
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

// RoundTrip sends exactly once. On disconnect the caller owns any recovery;
// only it can know whether a request is safe to issue again.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.active.Load().RoundTrip(req)
}

func serveWorker(ctx context.Context, listener *net.UnixListener, run func(context.Context, *http.Client) error) error {
	life := &lifecycle{listener: listener, resume: os.Getenv("DYNA_RESUME") == "1", proxy: os.Getenv("DYNA_PROVIDER_AGY_PROXY")}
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
				// The link process disappeared before the first connection.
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
			go func() {
				result <- run(ctx, &http.Client{Transport: &t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
				cancel()
			}()
		}
	}
}
