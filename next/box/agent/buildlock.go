package agent

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed buildlock.sh
var buildShim string

// buildTools are the commands the build lock covers.
var buildTools = []string{"cargo", "go", "npm", "npx", "pnpm", "yarn", "bun", "make", "ninja", "cmake", "gradle", "mvn", "bazel"}

// buildLockHold is how long a command may keep others waiting. A server started with npm run dev looks like a build, and a
// job outlives its agent, so without this one forgotten job would hold every build for good.
const buildLockHold = time.Hour

// buildLock lets one build run in a box at a time: exec() takes it in-process and the shims take it over a local connection.
type buildLock struct {
	slot     chan struct{}
	listener net.Listener
	hold     time.Duration
}

// newBuildLock listens for the shims and writes one for each tool the box has, into folder.
func newBuildLock(folder string, hold time.Duration) (*buildLock, error) {
	if err := os.MkdirAll(folder, 0700); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	script := strings.ReplaceAll(buildShim, "__DYNA_BUILD_LOCK_PORT__", port)
	for _, tool := range buildTools {
		if _, err := exec.LookPath(tool); err != nil {
			continue
		}
		if err := os.WriteFile(filepath.Join(folder, tool), []byte(script), 0700); err != nil {
			_ = listener.Close()
			return nil, err
		}
	}
	lock := &buildLock{slot: make(chan struct{}, 1), listener: listener, hold: hold}
	go lock.serve()
	return lock, nil
}

func (l *buildLock) serve() {
	for {
		conn, err := l.listener.Accept()
		if err != nil {
			return
		}
		go l.answer(conn)
	}
}

// answer tells one shim "wait" if the lock is taken, and "go" once it has it. The lock is the shim's until it hangs up.
func (l *buildLock) answer(conn net.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		cancel()
	}()
	release, err := l.acquire(ctx, func() { fmt.Fprintln(conn, "wait") })
	if err != nil {
		return
	}
	defer release()
	fmt.Fprintln(conn, "go")
	select {
	case <-ctx.Done():
	case <-time.After(l.hold):
	}
}

func (l *buildLock) acquire(ctx context.Context, queued func()) (func(), error) {
	release := func() { <-l.slot }
	select {
	case l.slot <- struct{}{}:
		return release, nil
	default:
	}
	if queued != nil {
		queued()
	}
	select {
	case l.slot <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
