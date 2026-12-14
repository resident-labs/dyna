package api

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/resident-labs/dyna/contract"
)

// PeerUID reads credentials from an accepted owner-socket connection.
type PeerUID func(net.Conn) (uint32, error)

// UnixPeerUID uses Linux SO_PEERCRED.
func UnixPeerUID(conn net.Conn) (uint32, error) {
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, fmt.Errorf("not a Unix connection")
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var socketErr error
	err = raw.Control(func(fd uintptr) {
		cred, socketErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err != nil {
		return 0, err
	}
	if socketErr != nil {
		return 0, socketErr
	}
	return cred.Uid, nil
}

type checkedListener struct {
	net.Listener
	uid  uint32
	peer PeerUID
}

func (l *checkedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uid, err := l.peer(c)
		if err == nil && uid == l.uid {
			return c, nil
		}
		_ = c.Close()
	}
}

type socket struct {
	server   *http.Server
	listener net.Listener
	standing bool
	closed   atomic.Bool
}

// BoxSocketGeneration is an opaque process-local listener identity. Keeping the
// entry alive makes replacement distinguishable without a counter or stored epoch.
// An absent listener is a generation too: it cannot retire a later registration.
type BoxSocketGeneration struct{ entry *socket }

// Current can run inside a store write without taking the socket registry lock.
func (g BoxSocketGeneration) Current() bool {
	return g.entry != nil && !g.entry.closed.Load()
}

// Sockets owns listener lifetimes and revokes existing connections on removal.
type Sockets struct {
	mu       sync.Mutex
	api      *API
	runtime  string
	uid      uint32
	peer     PeerUID
	owner    *socket
	lock     *os.File
	boxes    map[contract.BoxID]*socket
	services map[contract.ServiceID]*socket
	requests map[contract.BoxID]int // in flight across all listener generations, or a negative fence
}

func NewSockets(api *API, runtime string, ownerUID uint32, peer PeerUID) *Sockets {
	if peer == nil {
		peer = UnixPeerUID
	}
	return &Sockets{api: api, runtime: runtime, uid: ownerUID, peer: peer, boxes: make(map[contract.BoxID]*socket), requests: make(map[contract.BoxID]int), services: make(map[contract.ServiceID]*socket)}
}

func (s *Sockets) OpenOwner() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner != nil {
		return fmt.Errorf("owner socket already open")
	}
	if err := s.acquire(); err != nil {
		return err
	}
	path := filepath.Join(s.runtime, "owner.sock")
	l, err := listen(path)
	if err != nil {
		return err
	}
	checked := &checkedListener{Listener: l, uid: s.uid, peer: s.peer}
	server := &http.Server{Handler: s.api.handler(Caller{Principal: contract.Principal{Kind: contract.PrincipalOwner}})}
	s.owner = &socket{server: server, listener: checked}
	go server.Serve(checked)
	return nil
}

const (
	boxFenced  = -1
	boxRetired = -2
)

// ErrBoxRetired tells startup restoration to skip a stale snapshot.
var ErrBoxRetired = errors.New("box socket permanently retired")

// AddBox binds a fresh box to its immutable session and room.
func (s *Sockets) AddBox(id contract.BoxID, session contract.SessionID, room contract.RoomID) error {
	return s.AddSessionBox(id, session, room, false)
}

// AddSessionBox gives a standing lead a new path even on engine restart. An
// old SSH master can still have a stream open queued for the previous path.
func (s *Sockets) AddSessionBox(id contract.BoxID, session contract.SessionID, room contract.RoomID, standing bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openBox(id, session, room, standing)
}

func (s *Sockets) openBox(id contract.BoxID, session contract.SessionID, room contract.RoomID, standing bool) error {
	if id == "" || session == "" || room == "" || string(id) == "." || string(id) == ".." || strings.ContainsAny(string(id), "/\\") {
		return fmt.Errorf("invalid box binding")
	}
	// A listener restored during a tentative stop is still fenced by
	// boxHandler. Rollback can release it; commit irrevocably retires it.
	if s.requests[id] == boxRetired {
		return ErrBoxRetired
	}
	if _, ok := s.boxes[id]; ok {
		return fmt.Errorf("box socket already open")
	}
	if err := s.acquire(); err != nil {
		return err
	}
	name := string(id) + ".sock"
	if standing {
		// Shorter than an ordinary box ID plus suffix (Unix sun_path is 108 bytes).
		name = "." + rand.Text()
	}
	path := filepath.Join(s.runtime, "boxes", name)
	l, err := listen(path)
	if err != nil {
		return err
	}
	caller := Caller{Principal: contract.Principal{Kind: contract.PrincipalSession, Session: session}, Box: id, Room: room, RoomName: s.api.roomName(room)}
	entry := &socket{listener: l, standing: standing}
	entry.server = &http.Server{Handler: s.boxHandler(id, entry, s.api.handler(caller))}
	s.boxes[id] = entry
	go entry.server.Serve(l)
	return nil
}

// StandingPath returns the unique destination of this standing listener.
func (s *Sockets) StandingPath(id contract.BoxID) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.boxes[id]; entry != nil && entry.standing {
		return entry.listener.Addr().String()
	}
	return ""
}

// RotateStandingBox revokes even accepted connections whose handlers have
// not yet started. The replacement stays fenced until its caller releases it.
func (s *Sockets) RotateStandingBox(id contract.BoxID, session contract.SessionID, room contract.RoomID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.boxes[id]
	if s.requests[id] != boxFenced || old == nil || !old.standing {
		return errors.New("standing box listener is missing or not fenced")
	}
	delete(s.boxes, id)
	if err := closeSocket(old); err != nil {
		return err
	}
	return s.openBox(id, session, room, true)
}

// Closing an HTTP server revokes connections but does not join its handlers.
// Count through handler return, including handlers of an already closed socket.
func (s *Sockets) boxHandler(id contract.BoxID, entry *socket, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		if s.boxes[id] != entry || s.requests[id] < 0 {
			s.mu.Unlock()
			http.Error(w, "box is retiring", http.StatusConflict)
			return
		}
		s.requests[id]++
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.requests[id]--
			if s.requests[id] == 0 {
				delete(s.requests, id)
			}
			s.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

// FenceBox refuses rather than racing an admitted RPC. Keep the old socket on
// rollback; on commit never let a stale restore reopen that ID.
func (s *Sockets) FenceBox(id contract.BoxID) (finish func(bool), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requests[id] != 0 {
		return nil, false
	}
	s.requests[id] = boxFenced
	return func(commit bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !commit {
			delete(s.requests, id)
			return
		}
		s.requests[id] = boxRetired
		if entry := s.boxes[id]; entry != nil {
			delete(s.boxes, id)
			_ = closeSocket(entry)
		}
	}, true
}

// AddRun binds a Run's box to its subscription. A Run is no session and holds no principal: its socket
// serves what runHandler lists and nothing else.
func (s *Sockets) AddRun(id contract.BoxID, sub contract.SubscriptionID, room contract.RoomID) error {
	if id == "" || sub == "" || string(id) == "." || string(id) == ".." || strings.ContainsAny(string(id), "/\\") {
		return fmt.Errorf("invalid run binding")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.boxes[id]; ok {
		return fmt.Errorf("run socket already open")
	}
	if err := s.acquire(); err != nil {
		return err
	}
	path := filepath.Join(s.runtime, "boxes", string(id)+".sock")
	l, err := listen(path)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: s.api.runHandler(sub, room)}
	s.boxes[id] = &socket{server: server, listener: l}
	go server.Serve(l)
	return nil
}

// ServiceSocketPath returns the engine-side Unix socket path for a feed service.
func (s *Sockets) ServiceSocketPath(id contract.ServiceID) string {
	return filepath.Join(s.runtime, "services", string(id)+".sock")
}

// AddService binds a feed service's Unix socket to its immutable service ID, room and name.
// It is idempotent if the service socket is already open.
func (s *Sockets) AddService(id contract.ServiceID, room contract.RoomID, name contract.ServiceName) error {
	if id == "" || room == "" || name == "" || string(id) == "." || string(id) == ".." || strings.ContainsAny(string(id), "/\\") {
		return fmt.Errorf("invalid service binding")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.services[id]; ok {
		return nil
	}
	if err := s.acquire(); err != nil {
		return err
	}
	path := s.ServiceSocketPath(id)
	l, err := listen(path)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: s.api.feedHandler(id, room, name)}
	s.services[id] = &socket{server: server, listener: l}
	go server.Serve(l)
	return nil
}

// RemoveService closes a feed service's Unix socket and unlinks it.
func (s *Sockets) RemoveService(id contract.ServiceID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.services[id]
	if !ok {
		return nil
	}
	delete(s.services, id)
	err := closeSocket(entry)
	_ = os.Remove(s.ServiceSocketPath(id))
	return err
}

// acquire serializes socket cleanup across engine processes. The lock file is
// never unlinked, so a second process cannot lock a replacement inode.
func (s *Sockets) acquire() error {
	if s.lock != nil {
		return nil
	}
	if err := os.MkdirAll(s.runtime, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.runtime, "sockets.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return fmt.Errorf("socket runtime is in use: %w", err)
	}
	s.lock = f
	return nil
}

func listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	// A crashed process can leave a socket inode. Never remove a live
	// listener or a non-socket file. The runtime lock excludes other engines.
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("socket path is not a socket: %s", path)
		}
		conn, dialErr := net.Dial("unix", path)
		if dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("socket is already in use: %s", path)
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
			return nil, dialErr
		}
		current, statErr := os.Lstat(path)
		if statErr == nil {
			if !os.SameFile(info, current) {
				return nil, fmt.Errorf("socket path changed: %s", path)
			}
			if err := os.Remove(path); err != nil {
				return nil, err
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, statErr
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

func closeSocket(s *socket) error {
	s.closed.Store(true)
	// Close the listener even if Serve has not started yet.
	err := s.listener.Close()
	serverErr := s.server.Close()
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	if errors.Is(serverErr, net.ErrClosed) {
		return nil
	}
	return serverErr
}

// BoxGeneration captures only the listener currently registered for this ID.
func (s *Sockets) BoxGeneration(id contract.BoxID) BoxSocketGeneration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return BoxSocketGeneration{entry: s.boxes[id]}
}

// RemoveBoxAtGeneration retires a discard caller's original listener, never a
// replacement registered while that caller waited for host I/O.
func (s *Sockets) RemoveBoxAtGeneration(id contract.BoxID, generation BoxSocketGeneration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.boxes[id]
	if !ok || entry != generation.entry {
		return nil
	}
	delete(s.boxes, id)
	return closeSocket(entry)
}

func (s *Sockets) RemoveBox(id contract.BoxID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.boxes[id]
	if !ok {
		return nil
	}
	delete(s.boxes, id)
	return closeSocket(entry)
}

func (s *Sockets) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first error
	if s.owner != nil {
		first = closeSocket(s.owner)
		s.owner = nil
	}
	for id, entry := range s.boxes {
		if err := closeSocket(entry); first == nil {
			first = err
		}
		delete(s.boxes, id)
	}
	for id, entry := range s.services {
		if err := closeSocket(entry); first == nil {
			first = err
		}
		_ = os.Remove(s.ServiceSocketPath(id))
		delete(s.services, id)
	}
	if s.lock != nil {
		if err := s.lock.Close(); first == nil {
			first = err
		}
		s.lock = nil
	}
	return first
}
