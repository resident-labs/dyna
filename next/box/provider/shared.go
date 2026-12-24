package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/contract"
	"golang.org/x/sys/unix"
)

// All PiG conversations of a runtime run in one worker process. The manager still owns their HOMEs and lifetimes. It hands the
// process one listener per conversation over a private socket and hears back how each one ended. If the process dies, every
// conversation in it ended uncleanly, and each resumes from its own HOME like any crashed worker.

// stopGrace is how long a conversation gets to stop before the manager goes on without it.
const stopGrace = 5 * time.Second

// closeLimit is how long the shared process waits for a conversation to close before it gives up its HOME. A conversation that
// parks on a stalled host still has all its state, so it gets far longer than any real close takes.
const closeLimit = time.Minute

// sharedOrder starts the conversation of a HOME, with its listener attached, or stops it.
type sharedOrder struct {
	Home   string
	Resume bool
	Stop   bool
}

// sharedEnd says how a conversation ended, in the exit codes of a worker process.
type sharedEnd struct {
	Home string
	Exit int
}

// workerEnd is how a conversation's worker ended. A code of -1 proves nothing about its state.
type workerEnd struct {
	code int
	how  string
}

type sharedWorker struct {
	conn    *net.UnixConn
	kill    func()
	gone    chan struct{} // closed once the process has exited and running is settled
	mu      sync.Mutex
	running map[string]chan workerEnd // by HOME; nil once the process has exited
}

// shares reports whether the adapter's conversations run in one process. The smoke check does so too, to cover this path.
func (m *manager) shares() bool { return m.adapter == "pig" || m.adapter == "smoke" }

// startShared runs a conversation in the shared process, and starts that first if none is running. The caller holds manager.mu.
func (m *manager) startShared(ctx context.Context, home string, resume bool, listener *os.File) (func() workerEnd, error) {
	for {
		s, fresh := m.shared, false
		if s != nil {
			select {
			case <-s.gone:
				s = nil
			default:
			}
		}
		if s == nil {
			var err error
			if s, err = m.launchShared(); err != nil {
				return nil, err
			}
			m.shared, fresh = s, true
		}
		wait, err := s.start(ctx, home, resume, listener)
		if err == nil || fresh {
			return wait, err
		}
		// It died or stopped reading since the last order. Nothing of this conversation has started.
		s.kill()
		<-s.gone
	}
}

func (m *manager) launchShared() (*sharedWorker, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	ours, theirs := os.NewFile(uintptr(fds[0]), "shared-worker"), os.NewFile(uintptr(fds[1]), "shared-worker")
	defer theirs.Close()
	conn, err := net.FileConn(ours)
	ours.Close()
	if err != nil {
		return nil, err
	}
	// No conversation may depend on this HOME. It is outside the scratch tree, where a refresh accepts only conversations. PiG's
	// unnamed spill files belong on that disk, not in the memory behind /tmp.
	home, err := os.MkdirTemp("", "shared-worker-")
	if err != nil {
		conn.Close()
		return nil, err
	}
	cmd := m.workerCommand(context.Background(), home, m.scratch.dir) // it ends after its conversations, not with them
	cmd.Dir = home
	cmd.Env = append(cmd.Env, "DYNA_PROVIDER_SHARED=1")
	cmd.ExtraFiles = []*os.File{theirs}
	if err := m.startCommand(cmd, "shared"); err != nil {
		conn.Close()
		os.RemoveAll(home)
		return nil, err
	}
	s := &sharedWorker{conn: conn.(*net.UnixConn), kill: func() { _ = cmd.Process.Kill() }, gone: make(chan struct{}), running: make(map[string]chan workerEnd)}
	go func() {
		defer close(s.gone)
		defer os.RemoveAll(home)
		s.read()
		// It closes the socket only as it exits.
		late := time.AfterFunc(stopGrace, s.kill)
		_ = cmd.Wait()
		late.Stop()
		s.conn.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		if n := len(s.running); n > 0 {
			log.Printf("provider worker process exited with %d conversations: adapter=%s %s", n, m.adapter, formatExit(cmd.ProcessState))
		}
		for _, ended := range s.running {
			ended <- workerEnd{-1, "shared process " + formatExit(cmd.ProcessState)}
		}
		s.running = nil
	}()
	return s, nil
}

// read passes on the ends that the process reports, until it closes its socket.
func (s *sharedWorker) read() {
	buf := make([]byte, 4096)
	for {
		n, err := s.conn.Read(buf)
		if err != nil || n == 0 {
			return
		}
		var end sharedEnd
		if json.Unmarshal(buf[:n], &end) != nil {
			return
		}
		s.mu.Lock()
		if ended := s.running[end.Home]; ended != nil {
			ended <- workerEnd{end.Exit, "conversation failed"}
			delete(s.running, end.Home)
		}
		s.mu.Unlock()
	}
}

func (s *sharedWorker) send(order sharedOrder, listener *os.File) error {
	data, err := json.Marshal(order)
	if err != nil {
		return err
	}
	var rights []byte
	if listener != nil {
		rights = unix.UnixRights(int(listener.Fd()))
	}
	s.conn.SetWriteDeadline(time.Now().Add(stopGrace))
	_, _, err = s.conn.WriteMsgUnix(data, rights, nil)
	return err
}

// start returns a function that waits for the conversation's end. Once ctx ends, a conversation that does not stop within the
// grace is left behind: its HOME is never used again, the engine accepts nothing more from it, and the others keep running.
func (s *sharedWorker) start(ctx context.Context, home string, resume bool, listener *os.File) (func() workerEnd, error) {
	ended := make(chan workerEnd, 1)
	s.mu.Lock()
	if s.running == nil {
		s.mu.Unlock()
		return nil, net.ErrClosed
	}
	s.running[home] = ended
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running, home)
	}
	if err := s.send(sharedOrder{Home: home, Resume: resume}, listener); err != nil {
		forget()
		return nil, err
	}
	return func() workerEnd {
		select {
		case end := <-ended:
			return end
		case <-ctx.Done():
		}
		_ = s.send(sharedOrder{Home: home, Stop: true}, nil)
		select {
		case end := <-ended:
			return end
		case <-time.After(stopGrace):
			forget()
			return workerEnd{-1, "conversation did not stop"}
		}
	}, nil
}

// close ends the process after its last conversation.
func (s *sharedWorker) close() {
	_ = s.conn.CloseWrite()
	select {
	case <-s.gone:
	case <-time.After(stopGrace):
		s.kill()
		<-s.gone
	}
}

// serveShared is the shared process. It runs conversations until the manager closes the socket or dies.
func serveShared(ctx context.Context, conn *net.UnixConn, run func(context.Context, *http.Client) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer conn.Close()
	var group sync.WaitGroup
	defer group.Wait()
	defer cancel()
	var mu sync.Mutex
	stops := make(map[string]context.CancelFunc)
	report := func(home string, code int) {
		if data, err := json.Marshal(sharedEnd{home, code}); err == nil {
			_, _ = conn.Write(data)
		}
	}
	buf, rights := make([]byte, 4096), make([]byte, unix.CmsgSpace(4))
	for {
		n, oob, _, _, err := conn.ReadMsgUnix(buf, rights)
		if errors.Is(err, io.EOF) || err == nil && n == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		var order sharedOrder
		if err := json.Unmarshal(buf[:n], &order); err != nil {
			return err
		}
		if order.Stop {
			mu.Lock()
			if stop := stops[order.Home]; stop != nil {
				stop()
			}
			mu.Unlock()
			continue
		}
		listener, err := receivedListener(rights[:oob])
		if err != nil {
			// Out of descriptors, for example. The others keep running.
			log.Printf("conversation in %s: %v", filepath.Base(order.Home), err)
			report(order.Home, 1)
			continue
		}
		life := &lifecycle{
			listener: listener, resume: order.Resume, home: order.Home,
			adapter: contract.Harness(os.Getenv("DYNA_PROVIDER_ADAPTER")), proxy: os.Getenv("DYNA_PROVIDER_PROXY"),
		}
		conversation, stop := context.WithCancel(ctx)
		mu.Lock()
		stops[order.Home] = stop
		mu.Unlock()
		group.Go(func() {
			defer stop()
			err := life.serve(conversation, run)
			// Its end lets the manager reuse or remove the HOME, so nothing may still run there.
			if !life.joined(closeLimit) {
				err = ErrStateLost
				log.Printf("conversation in %s did not stop and is given up", filepath.Base(order.Home))
			}
			code := WorkerExit(err)
			if code == 1 {
				log.Printf("conversation in %s: %v", filepath.Base(order.Home), err)
			}
			mu.Lock()
			defer mu.Unlock()
			delete(stops, order.Home)
			report(order.Home, code)
		})
	}
}

func receivedListener(rights []byte) (*net.UnixListener, error) {
	messages, err := unix.ParseSocketControlMessage(rights)
	if err != nil || len(messages) != 1 {
		return nil, errors.New("conversation came without its listener")
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil || len(fds) != 1 {
		return nil, errors.New("conversation came without its listener")
	}
	syscall.CloseOnExec(fds[0])
	return fileListener(os.NewFile(uintptr(fds[0]), "conversation-listener"))
}

// WorkerExit is a conversation's end as a process exit code. Zero proves a clean terminal loss.
func WorkerExit(err error) int {
	switch err {
	case nil, ErrStateLost:
		return 0
	case ErrParked:
		return ParkedExit
	}
	return 1
}
