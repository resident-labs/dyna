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
	links  transport
	resume bool
	proxy  string
	idle   atomic.Pointer[func() bool]
}

// SetIdleCheck registers the adapter's settlement proof. No callback means no
// eviction: a closed link is not evidence of a quiet turn or a synced transcript.
func SetIdleCheck(ctx context.Context, check func() bool) {
	if life, ok := ctx.Value(workerKey{}).(*lifecycle); ok && check != nil {
		life.idle.Store(&check)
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

// LinkReplaced returns a signal closed when a new engine link replaces
// this one. A worker that detaches its reader after a terminal acknowledgement
// must not start its next turn on the link it just left.
func LinkReplaced(ctx context.Context) <-chan struct{} {
	if life, ok := ctx.Value(workerKey{}).(*lifecycle); ok {
		return life.links.active.Load().replaced
	}
	return nil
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
	return serveWorker(ctx, local, run, 10*time.Minute)
}

type workerLink struct {
	*http.ClientConn
	replaced chan struct{}
}

type transport struct {
	active atomic.Pointer[workerLink]
}

// RoundTrip sends exactly once. On disconnect the caller owns any recovery;
// only it can know whether a request is safe to issue again.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.active.Load().RoundTrip(req)
}

func serveWorker(ctx context.Context, listener *net.UnixListener, run func(context.Context, *http.Client) error, idle time.Duration) error {
	life := &lifecycle{resume: os.Getenv("DYNA_RESUME") == "1", proxy: os.Getenv("DYNA_PROVIDER_AGY_PROXY")}
	ctx = context.WithValue(ctx, workerKey{}, life)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	defer listener.Close()
	t := &life.links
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
		listener.SetDeadline(time.Now().Add(min(time.Minute, idle)))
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
			if time.Since(disconnected) < idle || check == nil || !(*check)() {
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
				result <- run(ctx, &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
				cancel()
			}()
		}
	}
}
