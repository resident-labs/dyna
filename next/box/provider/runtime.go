// Package provider runs inside one provider container. A short-lived link
// process bridges each host connection to a persistent conversation worker.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/harness"
	"golang.org/x/sys/unix"
)

const (
	TokenPath = "/run/dyna/account/antigravity-acp/antigravity-oauth-token"
	agySHA256 = "e3750a6a1ff2fe9270e1ba85fecb3299e425aea6c372b8cc3ae4781803c83d82" // 1.5.26
	Control   = "/tmp/dyna-provider.sock"                                          // the manager's socket in its container
)

// Run checks the actual mounts, not the host paths they came from, before
// opening the control socket. The CLI itself is never run by a readiness check.
func Run(ctx context.Context, adapter string, budget Budget, restore string) error {
	want := Standard
	switch adapter {
	case "agy":
		want = Agy
	case "pig":
		want = PiG
	case "smoke-worker":
		want = WorkerSmoke
		adapter = "smoke"
	}
	if budget != want {
		return errors.New("invalid provider budget")
	}
	const cgroup = "/sys/fs/cgroup"
	if err := checkLimits(cgroup, budget); err != nil {
		return err
	}
	switch adapter {
	case "pig", "smoke":
	case "agy", "vibe":
		// The socket itself appears only after the first verified attachment.
		if info, err := os.Lstat(EgressDir); err != nil || !info.IsDir() {
			return errors.New("missing provider egress mount")
		}
		if adapter == "vibe" {
			if err := checkVibe(box.VibeDir, filepath.Dir(VibeEnv)); err != nil {
				return err
			}
		} else if err := checkAgy(box.AgyBinary, TokenPath); err != nil {
			return err
		}
	default:
		return errors.New("unknown runtime adapter")
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	if err := checkScratch(); err != nil {
		return err
	}
	return supervise(ctx, Control, binary, adapter, cgroup, budget.scratch(), restore)
}

func checkAgy(binary, token string) error {
	info, err := os.Lstat(token)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 1<<20 {
		return errors.New("missing or invalid agy sign-in")
	}
	f, err := os.Open(binary)
	if err != nil {
		return errors.New("agy program unavailable")
	}
	defer f.Close()
	sum := sha256.New()
	if _, err = io.Copy(sum, f); err != nil || hex.EncodeToString(sum.Sum(nil)) != agySHA256 {
		return errors.New("unsupported agy program")
	}
	return nil
}

type request struct{ Operation, Key, Boot string }

// The manager's answers to an attachment, other than the path of the worker's
// socket. No answer means unknown, never permission to replay.
const (
	ConversationLost = "-"
	RuntimeLost      = "!"
	AtCapacity       = "~"
	// The reason is optional. Older engines still see a clean refusal.
	TaskPressure   = AtCapacity + "p"
	MemoryPressure = AtCapacity + "m"
	NoRoom         = "#" // only a new HOME is refused: a resume may still start
	Unconfirmed    = "?"
	Retired        = "retired" // the answer to a retirement
	LinkReady      = "+"       // only from the command that older engines run
)

type manager struct {
	ctx      context.Context
	binary   string
	adapter  string
	proxy    string
	cgroup   string
	meminfo  string // the host's, also inside a container
	scratch  scratch
	slots    chan struct{}
	mu       sync.Mutex
	shared   *sharedWorker      // runs every conversation of an adapter that shares; replaced once it has died
	scanning bool               // one fresh admission measures the tree at a time
	workers  map[string]*worker // nil is a tombstone; the key can never start again
}

type worker struct {
	home         string
	retiring     bool // manager.mu
	retryCleanup bool // manager.mu; retired and joined but HOME removal failed
	cancel       context.CancelFunc
	done         chan struct{}
	clean        bool      // published by done; includes the adapter joining its native children
	lost         bool      // published by done; clean terminal exit (ErrStateLost or retirement)
	parked       bool      // published by done; same HOME is safe to resume
	expires      time.Time // published by done; set only for a settled park
}

// The manager owns conversation lifetimes. Disconnecting a link does not tear
// down the worker or any operation it has already sent. A dead generation stays
// retired for the rest of this activation; it must never silently start over.
func supervise(ctx context.Context, socket, binary, adapter, cgroup string, storage scratch, restore string) (result error) {
	workers, err := storage.restore(restore)
	if err != nil {
		return err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	boot := rand.Text()
	m := manager{ctx: ctx, binary: binary, adapter: adapter, cgroup: cgroup, meminfo: "/proc/meminfo", scratch: storage, workers: workers}
	// Allow 256 MiB per native CLI. PiG conversations share one process without a slot cap.
	switch adapter {
	case "agy":
		m.slots = make(chan struct{}, 4*int(Agy))
	case "vibe", "smoke":
		m.slots = make(chan struct{}, 4*int(Standard))
	}
	var group sync.WaitGroup
	var relayErr error
	if adapter == "agy" || adapter == "vibe" {
		local, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			cancel()
			return err
		}
		m.proxy = local.Addr().String()
		group.Go(func() {
			relayErr = relay(ctx, local, filepath.Join(EgressDir, EgressSocket))
			cancel()
		})
	}
	group.Go(func() {
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				m.expire(now)
			}
		}
	})
	defer func() {
		cancel()
		group.Wait()
		if result == nil {
			result = relayErr
		}
		for _, w := range m.workers {
			if w != nil {
				<-w.done
			}
		}
		if m.shared != nil {
			m.shared.close()
		}
	}()
	for {
		c, err := listener.Accept()
		if ctx.Err() != nil && errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		group.Go(func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(15 * time.Second))
			var req request
			if json.NewDecoder(io.LimitReader(c, 512)).Decode(&req) != nil {
				return
			}
			if req.Operation == "probe" {
				json.NewEncoder(c).Encode(boot)
				return
			}
			if key, err := hex.DecodeString(req.Key); err != nil || len(key) != 32 {
				return
			}
			if req.Boot != boot {
				json.NewEncoder(c).Encode(RuntimeLost)
				return
			}
			switch req.Operation {
			case "attach", "resume", "reattach":
				if response := m.attach(req.Key, req.Operation != "attach", req.Operation == "reattach"); response != "" {
					json.NewEncoder(c).Encode(response)
				}
			case "retire":
				if m.retire(req.Key) {
					json.NewEncoder(c).Encode(Retired)
				}
			}
		})
	}
}

// A strict attach (resume) never creates a worker. A live-only one (reattach)
// also never restarts one: it answers AtCapacity where a resume would need a slot.
func (m *manager) attach(key string, strict, live bool) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var home string
	if w, seen := m.workers[key]; seen {
		if w == nil {
			return ConversationLost
		}
		if w.retiring {
			return ConversationLost
		}
		select {
		case <-w.done:
			// A worker that died keeps its conversation: restart the CLI on
			// the same HOME. Only a retired, cleanly lost, or removed HOME loses it.
			if w.lost || w.parked && !w.expires.IsZero() && !time.Now().Before(w.expires) {
				return ConversationLost
			}
			if info, err := os.Lstat(w.home); err != nil || !info.IsDir() {
				return ConversationLost
			}
			if live {
				return AtCapacity
			}
			if !m.scratch.admits(false) {
				return AtCapacity
			}
			killLeftovers(w.home)
			home = w.home
		default:
			return filepath.Join(w.home, "link")
		}
	} else if strict {
		// A reconnect cannot create an unproven worker, even if a delayed
		// initial attach reaches the manager after this request.
		m.workers[key] = nil
		return ConversationLost
	} else {
		// Don't hold a worker slot or block resumes and retirements while
		// walking a full disk tree. They may be what frees the space.
		if m.scanning {
			return AtCapacity
		}
		if refusal := m.capacityRefusal(); refusal != "" {
			return refusal
		}
		m.scanning = true
		m.mu.Unlock()
		room := m.scratch.admits(true)
		m.mu.Lock()
		m.scanning = false
		// Only a strict reconnect or retirement can have claimed this key.
		if _, retired := m.workers[key]; retired {
			return ConversationLost
		}
		if !room {
			return NoRoom
		}
	}
	if refusal := m.capacityRefusal(); refusal != "" {
		return refusal
	}
	w, err := m.startWorker(key, home)
	if err != nil {
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
			return AtCapacity
		}
		if errors.Is(err, syscall.EAGAIN) {
			return TaskPressure
		}
		log.Printf("provider worker did not start: adapter=%s key=%s %v", m.adapter, key[:min(12, len(key))], err)
		return ""
	}
	m.workers[key] = w
	if m.slots != nil {
		m.slots <- struct{}{}
		go func() {
			<-w.done
			<-m.slots
		}()
	}
	return filepath.Join(w.home, "link")
}

// RemoveScratch erases a HOME after worker exit or an activation tree
// after the host has confirmed its container is gone. Vibe seals
// populated plugin directories to 0500, so even their owner cannot unlink
// the contents.
func RemoveScratch(home string) error {
	if err := os.RemoveAll(home); !errors.Is(err, os.ErrPermission) {
		return err
	}
	if err := unlockWorkerDirs(unix.AT_FDCWD, home); err != nil {
		return err
	}
	return os.RemoveAll(home)
}

// Open one directory at a time relative to its parent. Never chmod a link
// target, a shared file inode, or anything outside the private tree.
func unlockWorkerDirs(parent int, name string) error {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	if err := dir.Chmod(0700); err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if err := unlockWorkerDirs(fd, entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}

// Parked HOMEs count against disk admission until their idle lifetime ends.
// Retry failed removal only after retirement or a clean terminal exit.
func (m *manager) expire(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, w := range m.workers {
		if w == nil || w.retiring && !w.retryCleanup {
			continue
		}
		select {
		case <-w.done:
			// While the old scratch still links the manifest, an interrupted
			// launch can return every imported HOME. Start their park clock only
			// after publication releases that link, even after a long outage.
			if !w.retryCleanup && w.parked && w.expires.IsZero() {
				if info, err := os.Lstat(filepath.Join(m.scratch.dir, Restored)); err == nil && info.Sys().(*syscall.Stat_t).Nlink == 1 {
					w.expires = now.Add(parkLifetime)
				}
				continue
			}
			if (w.retryCleanup || w.lost && !w.clean || w.parked && !now.Before(w.expires)) && RemoveScratch(w.home) == nil {
				m.workers[key] = nil
			}
		default:
		}
	}
}

func (m *manager) retire(key string) bool {
	m.mu.Lock()
	w := m.workers[key]
	if w == nil {
		m.workers[key] = nil
		m.mu.Unlock()
		return true
	}
	w.retiring = true
	m.mu.Unlock()
	// A second retire waits for the same exit. The engine fences every request
	// by generation, so leftovers of an unclean exit cannot act; kill them and
	// count the worker retired rather than holding the provider.
	w.cancel()
	<-w.done
	killLeftovers(w.home)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := RemoveScratch(w.home); err != nil {
		w.retryCleanup = true
		log.Print("provider worker home removal deferred")
		return true
	}
	m.workers[key] = nil
	return true
}

// killLeftovers ends native processes a dead worker left running on home.
func killLeftovers(home string) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	marker := []byte(home + "/")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || !bytes.Contains(cmdline, marker) {
			continue
		}
		if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
			syscall.Kill(-pid, syscall.SIGKILL)
		}
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// Each worker gets a private empty cwd and home, fresh native state and a
// listener passed by descriptor, so no other worker can race it for its port.
func (m *manager) startWorker(key, home string) (*worker, error) {
	resume := home != ""
	if !resume {
		dir, err := os.MkdirTemp(m.scratch.dir, "conversation-")
		if err != nil {
			return nil, err
		}
		home = dir
	}
	started := false
	defer func() {
		if !started && !resume {
			os.RemoveAll(home)
		}
	}()
	cwd := filepath.Join(home, "cwd")
	if !resume {
		if err := os.Mkdir(cwd, 0700); err != nil {
			return nil, err
		}
	}
	socket := filepath.Join(home, "link")
	if resume {
		_ = os.Remove(socket)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	defer func() {
		if !started {
			os.Remove(socket)
		}
	}()
	listener.SetUnlinkOnClose(false)
	defer listener.Close()
	file, err := listener.File()
	if err != nil {
		return nil, err
	}
	defer file.Close()
	ctx, cancel := context.WithCancel(m.ctx)
	shortKey := key[:min(12, len(key))]
	start := m.startProcess
	if m.shares() {
		start = func(ctx context.Context, home string, resume bool, file *os.File, _ string) (func() workerEnd, error) {
			return m.startShared(ctx, home, resume, file)
		}
	}
	wait, err := start(ctx, home, resume, file, shortKey)
	if err != nil {
		cancel()
		return nil, err
	}
	started = true
	w := &worker{home: home, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer cancel()
		end := wait()
		if end.code == ParkedExit && os.Remove(socket) == nil {
			w.expires = time.Now().Add(parkLifetime)
			w.parked, w.clean = true, true
			return
		}
		// The worker ends with zero only after joining its native children.
		w.clean = end.code == 0
		if w.clean {
			w.lost = true
			w.clean = RemoveScratch(home) == nil
			return
		}
		_ = os.Remove(socket)
		if m.ctx.Err() == nil {
			log.Printf("provider worker exited uncleanly: adapter=%s key=%s %s", m.adapter, shortKey, end.how)
		}
	}()
	return w, nil
}

// startProcess runs a conversation in a process of its own.
func (m *manager) startProcess(ctx context.Context, home string, resume bool, listener *os.File, key string) (func() workerEnd, error) {
	cmd := m.workerCommand(ctx, home, home)
	cmd.Dir = filepath.Join(home, "cwd")
	cmd.ExtraFiles = []*os.File{listener}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	if resume {
		cmd.Env = append(cmd.Env, "DYNA_RESUME=1")
	}
	if err := m.startCommand(cmd, key); err != nil {
		return nil, err
	}
	return func() workerEnd {
		// It can return ctx.Err even after a graceful exit.
		_ = cmd.Wait()
		return workerEnd{cmd.ProcessState.ExitCode(), formatExit(cmd.ProcessState)}
	}, nil
}

func (m *manager) workerCommand(ctx context.Context, home, temp string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, m.binary, "provider-worker")
	if m.adapter == "smoke" {
		cmd.Args = append(cmd.Args, "smoke")
	}
	cmd.Env = []string{"DYNA_PROVIDER_ADAPTER=" + m.adapter, "HOME=" + home, "TMPDIR=" + temp, "PI_CODING_AGENT_DIR=" + filepath.Join(home, "pi"), "PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"}
	if m.proxy != "" {
		cmd.Env = append(cmd.Env, "DYNA_PROVIDER_PROXY="+m.proxy)
	}
	return cmd
}

// startCommand starts a worker process and passes its stderr to the log.
func (m *manager) startCommand(cmd *exec.Cmd, key string) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer writer.Close()
	cmd.Stderr = writer
	if err := cmd.Start(); err != nil {
		reader.Close()
		return err
	}
	go func() {
		defer reader.Close()
		logWorkerStderr(reader, m.adapter, key)
	}()
	return nil
}

func formatExit(state *os.ProcessState) string {
	if state == nil {
		return "unknown"
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok {
		if ws.Signaled() {
			return fmt.Sprintf("signal=%s (%d)", ws.Signal(), ws.Signal())
		}
		if ws.Exited() {
			return fmt.Sprintf("exit=%d", ws.ExitStatus())
		}
	}
	return state.String()
}

func logWorkerStderr(r io.Reader, adapter, key string) {
	reader := bufio.NewReaderSize(r, 4096)
	for {
		line, isPrefix, err := reader.ReadLine()
		if len(line) > 0 {
			if text := strings.TrimSpace(harness.Mask(strings.ToValidUTF8(string(line), ""))); text != "" {
				log.Printf("provider worker %s %s: %s", adapter, key, text)
			}
		}
		for isPrefix && err == nil {
			_, isPrefix, err = reader.ReadLine()
		}
		if err != nil {
			return
		}
	}
}

// Link is how an older engine connects, through a podman exec process for each
// conversation. Its standard streams are the host-opened HTTP/2 connection. A
// runtime keeps the command so that it still works after an engine rollback.
func Link(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	var req request
	switch {
	case len(args) == 1 && args[0] == "probe":
		req.Operation = "probe"
	case len(args) == 3 && (args[0] == "retire" || args[0] == "attach" || args[0] == "resume" || args[0] == "reattach"):
		req = request{args[0], args[1], args[2]}
	default:
		return errors.New("invalid provider link request")
	}
	return link(ctx, Control, req, in, out)
}

func link(ctx context.Context, socket string, req request, in io.Reader, out io.Writer) error {
	dial := net.Dialer{Timeout: 5 * time.Second}
	deadline := time.Now().Add(15 * time.Second)
	var c net.Conn
	for {
		var err error
		c, err = dial.DialContext(ctx, "unix", socket)
		if err == nil {
			break
		}
		if req.Operation != "probe" || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer c.Close()
	c.SetDeadline(deadline)
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return err
	}
	var response string
	if err := json.NewDecoder(c).Decode(&response); err != nil {
		return err
	}
	switch req.Operation {
	case "probe":
		_, err := io.WriteString(out, response)
		return err
	case "retire":
		if response != Retired {
			return fmt.Errorf("provider %s refused", req.Operation)
		}
		return nil
	}
	switch response {
	case RuntimeLost, ConversationLost, AtCapacity, MemoryPressure, TaskPressure, NoRoom, Unconfirmed:
		_, err := io.WriteString(out, response)
		return err
	}
	conn, err := dial.DialContext(ctx, "unix", response)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := io.WriteString(out, LinkReady); err != nil {
		return err
	}
	result := make(chan error, 2)
	go func() { _, err := io.Copy(conn, in); result <- err }()
	go func() { _, err := io.Copy(out, conn); result <- err }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-result:
		return err
	}
}
