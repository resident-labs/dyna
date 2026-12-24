package podman

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/resident-labs/dyna/box"
)

// The engine's SSH master holds the rooms' data at a private path only. The path that the mount dials leads to a router, which
// carries downloads over an SSH connection of its own: on the master, one large file would hold up every command and box
// socket of the host. A download stays on the connection it started on, so the mount waits for the router, and its path leads
// to the master only when no router can run.

// resetShare makes way for a new master's forward and says whether a mount is there to use it. A router publishes itself
// under the same lock, and does not once its own sockets are gone.
const resetShare = `set -eu
mkdir -p -- "$1/.share"
chmod 0700 -- "$1" "$1/.share"
exec 9>>"$2.lock"
flock -w 1 -x 9
rm -f -- "$2" "$1/.share/"*
if systemctl --user -q is-active dyna-share.service; then echo mounted; fi`

// settleShare takes the mount's path $1 back from a router that ended, whose download socket was $3. The path then leads to
// the master's socket $2, or nowhere when $4 says that the next router is on its way. Without $2 a newer master has taken over,
// and the path is its own. Without $3 this end is already settled, and the path may belong to the next router: a slow host can
// run the script long after the engine stopped waiting for it.
const settleShare = `set -eu
exec 9>>"$1.lock"
flock -w 1 -x 9
[ -S "$2" ]
if [ -S "$3" ]; then rm -f -- "$1" "$3"; fi
if [ -z "$4" ] && [ ! -S "$1" ]; then ln -T -- "$2" "$1"; fi`

const (
	// shareRouteStart is how long the mount waits for a router before it gets the master.
	shareRouteStart = 30 * time.Second
	// shareRouteLasts is how long a router has to serve for the next one to follow it at once, and not at a heartbeat.
	shareRouteLasts = 10 * time.Second
)

type shareBinding struct {
	forward box.Forward
	master  string // the master's private socket
	ctx     context.Context
	cancel  context.CancelFunc
	routing sync.Mutex // held while a router runs, until its end is settled
	bulk    string     // the last router's download socket until its end is settled; routing guards it
	failing bool       // the log says that no router lasts; routing guards it
}

func newShareBinding(f box.Forward) *shareBinding {
	ctx, cancel := context.WithCancel(context.Background())
	return &shareBinding{forward: f, master: filepath.Join(filepath.Dir(f.HostPath), ".share", rand.Text()[:16]), ctx: ctx, cancel: cancel}
}

func (h *Host) stopShareRoute() {
	if s := h.share.Swap(nil); s != nil {
		s.cancel()
	}
}

// EnsureShareRoute starts the router of a host whose mount is up, unless it runs. It returns at once.
func (h *Host) EnsureShareRoute() {
	s := h.share.Load()
	if s == nil || !s.routing.TryLock() {
		return
	}
	go func() {
		defer s.routing.Unlock()
		for h.routeShare(s) {
		}
	}()
}

// routeShare runs one router to its end, and reports whether the next one is to follow at once.
func (h *Host) routeShare(s *shareBinding) bool {
	if s.bulk != "" && h.shareCommand(s, settleShare, s.forward.HostPath, s.master, s.bulk, "router") != nil {
		return false
	}
	bulk := filepath.Join(filepath.Dir(s.master), rand.Text()[:16])
	s.bulk = bulk
	served, err := h.runShareRouter(s, bulk)
	next := ""
	if served >= h.routeLasts {
		next = "router"
	}
	if h.shareCommand(s, settleShare, s.forward.HostPath, s.master, bulk, next) != nil {
		return false
	}
	s.bulk = ""
	if next == "" && !s.failing {
		log.Printf("host %s: downloads from the shared folder use the engine's own connection while no router lasts: %v", h.destination, err)
	}
	s.failing = next == ""
	return !s.failing
}

// runShareRouter returns when the router has ended, with how long it served the mount.
func (h *Host) runShareRouter(s *shareBinding, bulk string) (time.Duration, error) {
	runner, ok := h.runner.(StreamRunner)
	if !ok {
		return 0, errors.New("this connection carries no streams")
	}
	if _, err := h.CommandAdmission(s.ctx, ""); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	// A deploy's new binary can take minutes to arrive. The one before it serves as well.
	command := shellCommand(box.Layout{HostData: h.dataDir}.HostBinary(), "share", "route", "--listen", s.forward.HostPath, "--metadata", s.master, "--bulk", bulk)
	args := append(h.direct(), "-T", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes", "-R", bulk+":"+s.forward.EnginePath, h.destination, command)
	// The router ends with its input, which closes when the engine dies even if this SSH client outlives it.
	in, keep, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer in.Close()
	defer keep.Close()
	ready, out := io.Pipe()
	ended := make(chan error, 1)
	go func() {
		err := runner.RunStream(ctx, in, out, args...)
		out.Close()
		ended <- err
	}()
	late := time.AfterFunc(shareRouteStart, cancel)
	var reply [6]byte
	_, err = io.ReadFull(ready, reply[:])
	late.Stop()
	ready.Close()
	if err != nil {
		cancel()
		return 0, errors.Join(err, <-ended)
	}
	started := time.Now()
	err = <-ended
	return time.Since(started), err
}

// shareCommand runs a script over the master that holds s, and over no other: it starts none, and never follows a host's name
// to a new registration.
func (h *Host) shareCommand(s *shareBinding, script string, args ...string) error {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if _, err := h.CommandAdmission(ctx, ""); err != nil {
		return err
	}
	ssh, err := h.masterOnly()
	if err != nil {
		return err
	}
	socket, err := h.pinMaster(ssh)
	if err != nil {
		return err
	}
	defer os.Remove(socket)
	if h.share.Load() != s {
		return errUnproven
	}
	command := shellCommand(append([]string{"bash", "-c", script, "dyna-share"}, args...)...)
	_, err = h.runner.Run(ctx, nil, append(ssh, h.destination, command)...)
	return err
}
