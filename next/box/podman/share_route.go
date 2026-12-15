package podman

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box"
)

// The master always binds the original path. Only the directory of private
// socket aliases belongs to the optional router. Serialize unlink with a
// retiring helper's compare-and-rename, not with its SSH session or HTTP work.
const resetShare = `set -eu
mkdir -p -- "$1"
chmod 0700 -- "$1"
exec 9>>"$2.lock"
flock -w 1 -x 9
rm -f -- "$2"
if [ -d "$1/.share" ] && [ ! -L "$1/.share" ]; then
  for old in "$1/.share/"*; do
    if [ -S "$old" ] && [ ! -L "$old" ]; then rm -f -- "$old" || :; fi
  done
fi`

// Keep the metadata alias for this master's whole lifetime. A retiring
// router can finish an upload on it while the next one is already serving.
const pinShare = `set -eu
exec 9>>"$1.lock"
flock -w 1 -x 9
[ -S "$1" ] && [ ! -L "$1" ] || exit 1
dir=${2%/*}
mkdir -p -m 0700 -- "$dir"
[ ! -L "$dir" ] && [ -O "$dir" ] || exit 1
chmod 0700 -- "$dir"
ln -T -- "$1" "$2"
stat -c %d:%i -- "$2"`

// SSH can die without the helper getting to run its defers. Recover even
// after SIGKILL, but only over the exact listener this attempt published.
const releaseShare = `set -eu
exec 9>>"$1.lock"
flock -w 1 -x 9
if [ -S "$2" ] && [ ! -L "$2" ] && [ ! -L "$1" ] && [ ! -L "$3.route" ] && [ "$1" -ef "$3.route" ]; then
  [ "$(stat -c %d:%i -- "$2")" = "$4" ] || exit 1
  ln -fT -- "$2" "$3.restore"
  mv -fT -- "$3.restore" "$1"
fi
rm -f -- "$3" "$3.route" "$3.restore"`

type shareBinding struct {
	forward  box.Forward
	metadata string
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex // one activation, including its cleanup, per master
	masterID string
	bulk     string // retained until cleanup succeeds
}

func (h *Host) stopShareRoute() {
	if s := h.share.Swap(nil); s != nil {
		s.cancel()
	}
}

// Pin immediately after sshd has bound the master listener. Never wrap a
// socket found later at heartbeat time. Neither the host gate nor recovery
// waits for this extra command. A failed pin leaves the old forward alone.
func (h *Host) pinShareRoute(f box.Forward) {
	if _, ok := h.runner.(StreamRunner); !ok || h.Registration() == 0 {
		return
	}
	metadata := filepath.Join(filepath.Dir(f.HostPath), ".share", rand.Text()[:16])
	if len(metadata) >= len(syscall.RawSockaddrUnix{}.Path) {
		log.Printf("host %s: shared downloads stay on SSH master: private socket path too long", h.destination)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &shareBinding{forward: f, metadata: metadata, ctx: ctx, cancel: cancel}
	s.mu.Lock()
	h.share.Store(s)
	go func() {
		defer s.mu.Unlock()
		var err error
		s.masterID, err = h.shareCommand(s, pinShare)
		if err == nil && s.masterID == "" {
			err = errors.New("missing master socket identity")
		}
		if err != nil {
			if h.share.CompareAndSwap(s, nil) {
				log.Printf("host %s: shared downloads stay on SSH master: %v", h.destination, err)
			}
			cancel()
		}
	}()
}

// Auxiliary commands must never fall back to a new connection or follow a
// re-added host's control socket. They do not acquire or recover the master.
func (h *Host) shareCommand(s *shareBinding, script string) (string, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if _, err := h.CommandAdmission(ctx, ""); err != nil {
		return "", errUnproven
	}
	ssh, err := h.masterOnly()
	if err != nil {
		return "", err
	}
	socket, err := h.pinMaster(ssh)
	if err != nil {
		return "", errors.New("cannot pin the SSH control socket")
	}
	defer os.Remove(socket)
	if h.share.Load() != s {
		return "", errUnproven
	}
	command := shellCommand("bash", "-c", script, "dyna-share", s.forward.HostPath, s.metadata, s.bulk, s.masterID)
	out, err := h.runner.Run(ctx, nil, append(ssh, h.destination, command)...)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("could not link the remote share socket")
	}
	if !h.sameMaster(socket) {
		return "", errors.New("SSH master changed")
	}
	return strings.TrimSpace(string(out)), nil
}

// EnsureShareRoute lets a healthy heartbeat try one independent GET transport.
// An older binary or a host refusing a second session keeps using the master.
func (h *Host) EnsureShareRoute(ctx context.Context, f box.Forward, binary string) {
	s := h.share.Load()
	if s == nil || s.forward != f || ctx.Err() != nil || !s.mu.TryLock() {
		return
	}
	go func() {
		defer s.mu.Unlock()
		if s.bulk != "" {
			if _, err := h.shareCommand(s, releaseShare); err != nil {
				return
			}
		}
		run, cancel := context.WithCancel(s.ctx)
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		if _, err := h.CommandAdmission(run, ""); err != nil || run.Err() != nil || ctx.Err() != nil {
			return
		}
		s.bulk = filepath.Join(filepath.Dir(s.metadata), rand.Text()[:16])
		command := shellCommand(binary, "share", "route", "--listen", f.HostPath, "--metadata", s.metadata, "--bulk", s.bulk)
		args := append(h.direct(), "-T", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes", "-R", s.bulk+":"+f.EnginePath, h.destination, command)
		// Keep stdin open for the helper's lifetime. In particular, engine
		// death closes the pipe even when its SSH client outlives it.
		in, keep, err := os.Pipe()
		if err != nil {
			return
		}
		defer in.Close()
		defer keep.Close()
		ready, out := io.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer out.Close()
			_ = h.runner.(StreamRunner).RunStream(run, in, out, args...)
		}()
		timer := time.AfterFunc(30*time.Second, cancel)
		var reply [6]byte
		_, err = io.ReadFull(ready, reply[:])
		timer.Stop()
		ready.Close()
		if err != nil || string(reply[:]) != "ready\n" {
			cancel()
		}
		<-done
		if _, err := h.shareCommand(s, releaseShare); err == nil {
			s.bulk = ""
		}
	}()
}
