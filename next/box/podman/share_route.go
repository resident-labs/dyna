package podman

import (
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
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
flock -x 9
rm -f -- "$2"
if [ -d "$1/.share" ] && [ ! -L "$1/.share" ]; then
  for old in "$1/.share/"*; do
    if [ -S "$old" ] && [ ! -L "$old" ]; then rm -f -- "$old"; fi
  done
fi`

// Keep the metadata alias for this master's whole lifetime. A retiring
// router can finish an upload on it while the next one is already serving.
const pinShare = `set -eu
exec 9>>"$1.lock"
flock -x 9
[ -S "$1" ] && [ ! -L "$1" ] || exit 1
dir=${2%/*}
mkdir -p -m 0700 -- "$dir"
[ ! -L "$dir" ] && [ -O "$dir" ] || exit 1
chmod 0700 -- "$dir"
ln -T -- "$1" "$2"`

// SSH can die without the helper getting to run its defers. Recover even
// after SIGKILL, but only over the exact listener this attempt published.
const releaseShare = `set -eu
exec 9>>"$1.lock"
flock -x 9
if [ -S "$2" ] && [ ! -L "$2" ] && [ ! -L "$1" ] && [ ! -L "$3.route" ] && [ "$1" -ef "$3.route" ]; then
  ln -fT -- "$2" "$3.restore"
  mv -fT -- "$3.restore" "$1"
fi
rm -f -- "$3" "$3.route" "$3.restore"`

type shareBinding struct {
	forward  box.Forward
	metadata string
	ctx      context.Context
	cancel   context.CancelFunc
	busy     atomic.Bool // one activation, including its cleanup, per master
	bulk     string      // retained until cleanup succeeds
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
	ctx, cancel := context.WithCancel(context.Background())
	s := &shareBinding{forward: f, metadata: filepath.Join(filepath.Dir(f.HostPath), ".share", rand.Text()[:16]), ctx: ctx, cancel: cancel}
	s.busy.Store(true)
	h.share.Store(s)
	go func() {
		if !h.shareCommand(s, pinShare) {
			h.share.CompareAndSwap(s, nil)
			cancel()
			return
		}
		s.busy.Store(false)
	}()
}

// Auxiliary commands must never fall back to a new connection or follow a
// re-added host's control socket. They do not acquire or recover the master.
func (h *Host) shareCommand(s *shareBinding, script string) bool {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if _, err := h.CommandAdmission(ctx, ""); err != nil {
		return false
	}
	ssh, err := h.masterOnly()
	if err != nil {
		return false
	}
	socket, err := h.pinMaster(ssh)
	if err != nil {
		return false
	}
	defer os.Remove(socket)
	if h.share.Load() != s {
		return false
	}
	command := shellCommand("bash", "-c", script, "dyna-share", s.forward.HostPath, s.metadata, s.bulk)
	_, err = h.runner.Run(ctx, nil, append(ssh, h.destination, command)...)
	return err == nil && h.sameMaster(socket)
}

// EnsureShareRoute lets a healthy heartbeat try one independent GET transport.
// An older binary or a host refusing a second session keeps using the master.
func (h *Host) EnsureShareRoute(ctx context.Context, f box.Forward, binary string) {
	s := h.share.Load()
	if s == nil || s.forward != f || ctx.Err() != nil || !s.busy.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.busy.Store(false)
		if s.bulk != "" && !h.shareCommand(s, releaseShare) {
			return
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
		if h.shareCommand(s, releaseShare) {
			s.bulk = ""
		}
	}()
}
