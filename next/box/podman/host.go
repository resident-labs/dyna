// Package podman runs boxes on a host through an SSH control master.
package podman

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
)

// Runner is the local SSH process boundary.
type Runner interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}

// StreamRunner is a Runner that can also carry a command's input and output as streams, with no frame and no copy of either in memory
// or in a file on the host: what the agy seed needs, as the account folder it carries must rest nowhere but in its two folders.
type StreamRunner interface {
	RunStream(ctx context.Context, in io.Reader, out io.Writer, args ...string) error
}

type ExecRunner struct{}

// RunStream runs the command with in and out on its standard streams. Its standard error is dropped: a stream's failure is told as a
// fixed text, never from what the command printed.
func (ExecRunner) RunStream(ctx context.Context, in io.Reader, out io.Writer, args ...string) error {
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.WaitDelay = 2 * time.Second
	c.Stdin, c.Stdout = in, out
	return c.Run()
}

func (r ExecRunner) Run(ctx context.Context, in []byte, args ...string) ([]byte, error) {
	return r.RunProgress(ctx, in, nil, args...)
}

func (ExecRunner) RunProgress(ctx context.Context, in []byte, progress func(int), args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	// A killed SSH can leave descendants holding its output pipes. Bound the
	// copy goroutines too, not just the lifetime of the direct child.
	c.WaitDelay = 2 * time.Second
	c.Stdin = bytes.NewReader(in)
	if progress != nil {
		c.Stdin = &progressReader{Reader: bytes.NewReader(in), skip: len("DYNA-IN ") + 20 + 1, progress: progress}
	}
	out, err := c.Output()
	// ssh says why it failed only on stderr; without it an error reads "exit status 255".
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return out, err
}

// masterStart bounds a new SSH master.
const masterStart = 2 * time.Minute

type Host struct {
	hostAdmission       func(context.Context) (box.HostAdmission, error)
	forgotten           atomic.Bool
	uncertainty         atomic.Uint64
	registration        atomic.Pointer[hostRegistration]
	checkBoxAccess      func(context.Context, contract.BoxID) error
	runnerMu            sync.Mutex // serializes slot preparation and orphan cleanup
	pendingMu           sync.Mutex
	pendingCancels      map[string]struct{}
	buildGate           chan struct{}
	shortGate           chan struct{}
	stopGate            chan struct{}
	dialGate            chan struct{} // host runs opening their connections
	dialSetup           time.Duration
	gate                chan struct{}
	destination, socket string
	dataDir             string
	runner              Runner
	forwards            map[box.Forward]struct{} // every forward this host should have
	bound               map[box.Forward]struct{} // those the current master holds; a retry starts from here
	restored            bool
	masterReset         bool
	generation          atomic.Uint64
	share               atomic.Pointer[shareBinding]
	routeLasts          time.Duration
	hostKeys            []string                    // ssh options for a machine whose key nobody has yet
	services            func() []contract.ServiceID // the services whose state each heartbeat reads
}

// New returns one driver per host. runtime is Dyna v2's private runtime directory.
func New(destination, runtime, hostKey string, runner Runner, hostData string) (*Host, error) {
	if destination == "" || strings.HasPrefix(destination, "-") || hostKey == "" || filepath.Base(hostKey) != hostKey || !filepath.IsAbs(hostData) {
		return nil, errors.New("invalid SSH host")
	}
	if runner == nil {
		runner = ExecRunner{}
	}
	dir := filepath.Join(runtime, "dyna-next", "ssh")
	socket := filepath.Join(dir, hostKey)
	if len(socket) >= 100 {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("dyna-ssh-%d", os.Getuid()))
		socket = filepath.Join(dir, hostKey)
	}
	if len(socket) >= 100 {
		return nil, errors.New("SSH control socket path too long")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0700 || stat.Uid != uint32(os.Getuid()) {
		return nil, errors.New("insecure SSH control socket directory")
	}
	return &Host{dataDir: hostData, pendingCancels: make(map[string]struct{}), gate: make(chan struct{}, 1), buildGate: make(chan struct{}, 1), shortGate: make(chan struct{}, 5), stopGate: make(chan struct{}, 1), dialGate: make(chan struct{}, hostexecDialing), dialSetup: hostexecSetup, routeLasts: shareRouteLasts, destination: destination, socket: socket, runner: runner, forwards: make(map[box.Forward]struct{}), bound: make(map[box.Forward]struct{})}, nil
}

// Generation changes each time the SSH master and its forwards are restored.
func (h *Host) Generation() uint64 { return h.generation.Load() }

func (h *Host) lock(ctx context.Context) error {
	select {
	case h.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (h *Host) unlock() { <-h.gate }
func (h *Host) base() []string {
	return append([]string{"ssh", "-S", h.socket, "-o", "ControlMaster=no", "-o", "StreamLocalBindUnlink=yes"}, h.hostKeys...)
}

// direct is an SSH connection of its own, for a session command. Over the master it would hold one of sshd's MaxSessions,
// 10 by default, until it ended, and those belong to the engine's heartbeats and box operations. ControlPath=none
// keeps a ControlPath in the owner's ssh config from sharing a master anyway, and with no master's keepalive behind it,
// ServerAlive ends a command on a host that went away before its timeout does.
func (h *Host) direct() []string {
	return append([]string{"ssh", "-o", "ControlMaster=no", "-o", "ControlPath=none", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=3"}, h.hostKeys...)
}

// TrustNewKey is for a disposable machine. Its host key cannot be known before a script creates it, and its address may be one
// another machine had, so it takes the first key it meets into a list of its own, and the owner's known_hosts stays out of it.
func (h *Host) TrustNewKey() {
	h.hostKeys = []string{"-o", "StrictHostKeyChecking=accept-new", "-o", "UserKnownHostsFile=" + h.socket + ".known"}
}

// Close ends the master, and with it the forwards, for a host that is leaving.
func (h *Host) Close(ctx context.Context) {
	h.Forget()
	_ = h.control(ctx, "exit")
	_ = os.Remove(h.socket)
	_ = os.Remove(h.socket + ".known")
}

// TerminalArgv uses the same SSH transport as other host operations.
func (h *Host) TerminalArgv(id contract.BoxID) []string {
	args := append(h.base(), "-tt", h.destination)
	if id != "" {
		args = append(args, shellCommand("podman", "exec", "-it", "-e", "TERM=xterm-256color", string(id), "bash", "-l"))
	}
	return args
}

// ExecArgv runs argv in a box over an SSH connection of its own, as a session command does. It has no terminal, so its
// stdin and stdout carry bytes as they are, such as a computer's VNC stream.
func (h *Host) ExecArgv(id contract.BoxID, argv ...string) []string {
	command := append([]string{"podman", "exec", "-i", string(id)}, argv...)
	return append(h.direct(), "-T", h.destination, shellCommand(command...))
}

func (h *Host) control(ctx context.Context, op string, extra ...string) error {
	args := append(h.base(), "-O", op)
	args = append(args, extra...)
	args = append(args, h.destination)
	_, err := h.runner.Run(ctx, nil, args...)
	return err
}

// connect only establishes the SSH transport. It deliberately grants no
// compute authority, including permission to replay existing forwards.
func (h *Host) connect(ctx context.Context) error {
	if !h.masterReset {
		_ = h.control(ctx, "exit")
		if err := ctx.Err(); err != nil {
			return err
		}
		h.masterReset = true
	}
	if h.control(ctx, "check") != nil {
		// A check killed with its caller says nothing about the master, which may hold every forward.
		if err := ctx.Err(); err != nil {
			return err
		}
		h.restored = false
		h.stopShareRoute()
		clear(h.bound)
		// A master killed without cleanup leaves its socket. A new master keeps that socket and runs
		// without multiplexing, so every later check fails and starts one more master.
		if err := os.Remove(h.socket); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		args := append([]string{"ssh", "-M", "-N", "-f", "-S", h.socket, "-o", "ControlMaster=yes", "-o", "ControlPersist=10m", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=3", "-o", "StreamLocalBindUnlink=yes"}, h.hostKeys...)
		args = append(args, h.destination)
		// ssh has no limit of its own on a host that accepts and then stalls, and this holds the gate.
		startCtx, cancel := context.WithTimeout(ctx, masterStart)
		defer cancel()
		if _, err := h.runner.Run(startCtx, nil, args...); err != nil {
			return err
		}
	}
	return nil
}

func (h *Host) ensure(ctx context.Context, a box.HostAdmission) error {
	if err := h.connect(ctx); err != nil {
		return err
	}
	if h.restored {
		return nil
	}
	fs := make([]box.Forward, 0, len(h.forwards))
	for f := range h.forwards {
		if a.Holds(f.Box) {
			delete(h.forwards, f)
			continue
		}
		fs = append(fs, f)
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].HostPath < fs[j].HostPath })
	for _, f := range fs {
		if _, ok := h.bound[f]; ok {
			continue
		}
		// A heartbeat's short deadline can end this loop, and each forward kept here shortens the next try, so a host
		// with many boxes finishes however slow it is.
		if f.Box != "" && h.checkBoxAccess != nil {
			err := h.checkBoxAccess(ctx, f.Box)
			if errors.Is(err, box.ErrRetained) {
				delete(h.forwards, f)
				continue
			}
			if err != nil {
				return err
			}
		}
		if err := h.bind(ctx, f); err != nil {
			return err
		}
		h.bound[f] = struct{}{}
	}
	h.restored = true
	h.generation.Add(1)
	return nil
}

// SSH matches forwarded stream opens by their remote listen path. Give a
// standing cycle its own key on both ends, then rename the listening inode
// into the mounted directory. Neither a delayed open nor an old cancellation
// can address a later cycle. The temporary name is shorter than HostPath.
func listenPath(f box.Forward) string {
	if f.Standing {
		return filepath.Join(filepath.Dir(filepath.Dir(f.HostPath)), ".s"+filepath.Base(f.EnginePath))
	}
	return f.HostPath
}

// bind puts a forward on the master, replacing whatever an earlier try or master left. The master answers ok to a forward
// it holds without asking sshd again, so after a reply lost to a killed ssh, removing the socket alone would leave the
// forward with no socket. sshd keeps a socket from an earlier master, as after an engine restart, and then refuses the
// forward, because its StreamLocalBindUnlink defaults to no.
func (h *Host) bind(ctx context.Context, f box.Forward) error {
	// A heartbeat can rebind existing box sockets on a new master without
	// going through runtime.Restore or a new box launch.
	if h.hostAdmission != nil {
		if _, err := h.admit(ctx, f.Box); err != nil {
			return err
		}
	}
	path := listenPath(f)
	var share *shareBinding
	if f.HostPath == (box.Layout{HostData: h.dataDir}).HostShareSocket() {
		h.stopShareRoute()
		share = newShareBinding(f)
		path = share.master
	}
	spec := path + ":" + f.EnginePath
	// An absent forward is normal.
	_ = h.control(ctx, "cancel", "-R", spec)
	var out []byte
	var err error
	if f.Box != "" {
		_, err = h.execute(ctx, "bash", "-c", `mkdir -p -- "$1" && chmod 0700 -- "$1" && rm -f -- "$2"`, "dyna", filepath.Dir(f.HostPath), path)
	} else if f.Service != "" {
		_, err = h.execute(ctx, "bash", "-c", `mkdir -p -- "$2" && chmod 0700 -- "$1" && chmod 0755 -- "$2" && rm -f -- "$3"`, "dyna", filepath.Dir(filepath.Dir(f.HostPath)), filepath.Dir(f.HostPath), f.HostPath)
	} else if share != nil {
		out, err = h.execute(ctx, "bash", "-c", resetShare, "dyna", filepath.Dir(f.HostPath), f.HostPath)
	} else {
		_, err = h.execute(ctx, "bash", "-c", `mkdir -p -- "$1" && rm -f -- "$2"`, "dyna", filepath.Dir(f.HostPath), f.HostPath)
	}
	if err != nil {
		return err
	}
	err = h.control(ctx, "forward", "-R", spec)
	if f.Standing {
		if err == nil {
			_, err = h.execute(ctx, "bash", "-c", `[ -S "$1" ] && mv -fT -- "$1" "$2"`, "dyna", path, f.HostPath)
		}
		if err != nil {
			// A lost reply may still have installed the registration.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = h.control(cleanup, "cancel", "-R", spec)
		}
	}
	if err != nil {
		return err
	}
	if share != nil {
		h.share.Store(share)
		if strings.TrimSpace(string(out)) == "mounted" {
			h.EnsureShareRoute()
		} else if _, err := h.execute(ctx, "bash", "-c", settleShare, "dyna", f.HostPath, path, "", ""); err != nil {
			return err // a mount that starts now has to find the server
		}
	}
	if f.Service != "" {
		// Service containers run with UserNS=nomap (subordinate UIDs), so the forwarded socket created by sshd
		// (mode 0600, owned by the host user) needs world rw inside its per-service folder (under 0700 HostData).
		if _, err := h.execute(ctx, "chmod", "0666", "--", f.HostPath); err != nil {
			return err
		}
	}
	return nil
}
func validateForward(f box.Forward) error {
	if f.Standing && f.Box == "" {
		return errors.New("invalid standing socket path")
	}
	if strings.ContainsAny(f.HostPath+f.EnginePath, ":\n") || !filepath.IsAbs(f.HostPath) || !filepath.IsAbs(f.EnginePath) {
		return errors.New("invalid forward path")
	}
	if f.Box != "" && (filepath.Base(f.HostPath) != box.EngineSocket || filepath.Base(filepath.Dir(f.HostPath)) != string(f.Box)) {
		return errors.New("invalid box socket path")
	}
	if f.Service != "" && (filepath.Base(f.HostPath) != box.FeedSocket || filepath.Base(filepath.Dir(f.HostPath)) != string(f.Service)) {
		return errors.New("invalid service socket path")
	}
	return nil
}

// SetBoxAccess installs the durable veto before caching a host driver. Check
// both new box forwards and replay from an earlier SSH master.
func (h *Host) SetBoxAccess(check func(context.Context, contract.BoxID) error) {
	h.checkBoxAccess = check
}

func (h *Host) AddForward(ctx context.Context, f box.Forward) error {
	return h.addForward(ctx, f, false)
}

// RotateStandingForward is the only caller allowed to supersede a standing
// forward. A restore that captured the old path must not install it again.
func (h *Host) RotateStandingForward(ctx context.Context, f box.Forward) error {
	if !f.Standing {
		return errors.New("missing standing box listener")
	}
	return h.addForward(ctx, f, true)
}

func (h *Host) addForward(ctx context.Context, f box.Forward, rotate bool) error {
	if err := validateForward(f); err != nil {
		return err
	}
	if err := h.lock(ctx); err != nil {
		return err
	}
	defer h.unlock()
	if f.Box != "" && h.checkBoxAccess != nil {
		if err := h.checkBoxAccess(ctx, f.Box); err != nil {
			return err
		}
	}
	a, err := h.admit(ctx, f.Box)
	if err != nil {
		return err
	}
	if err := h.ensure(ctx, a); err != nil {
		return err
	}
	if _, ok := h.forwards[f]; ok {
		return nil
	}
	if f.Box != "" {
		for old := range h.forwards {
			if old.Box != f.Box || !old.Standing && !f.Standing {
				continue
			}
			if !rotate || !old.Standing {
				return errors.New("standing box forward changed")
			}
			if err := h.control(ctx, "cancel", "-R", listenPath(old)+":"+old.EnginePath); err != nil {
				return err
			}
			delete(h.forwards, old)
			delete(h.bound, old)
		}
	}
	if err := h.bind(ctx, f); err != nil {
		return err
	}
	h.forwards[f] = struct{}{}
	h.bound[f] = struct{}{}
	return nil
}
func (h *Host) RemoveForward(ctx context.Context, f box.Forward) error {
	if err := validateForward(f); err != nil {
		return err
	}
	if f.Box != "" {
		_, err := h.namespaceDelete(ctx, f.Box, "bash", "-c", `rm -f -- "$1" && { [ ! -d "$2" ] || rmdir -- "$2"; }`, "dyna", f.HostPath, filepath.Dir(f.HostPath))
		if err == nil {
			h.forgetBoxForwards(f.Box)
		}
		return err
	}
	if err := h.lock(ctx); err != nil {
		return err
	}
	defer h.unlock()
	a, err := h.admit(ctx, "")
	if err != nil {
		return err
	}
	if err := h.ensure(ctx, a); err != nil {
		return err
	}
	if _, ok := h.forwards[f]; ok {
		if err := h.control(ctx, "cancel", "-R", f.HostPath+":"+f.EnginePath); err != nil {
			return err
		}
		delete(h.forwards, f)
		delete(h.bound, f)
	}
	if f.Service != "" {
		_, err := h.execute(ctx, "bash", "-c", `rm -f -- "$1" && { [ ! -d "$2" ] || rmdir -- "$2"; }`, "dyna", f.HostPath, filepath.Dir(f.HostPath))
		return err
	}
	return nil
}

// A box deletion already unlinked the endpoint inside its host epoch fence.
// Do not cancel its SSH registration afterwards: sshd's delayed cancellation
// can unlink a replacement's endpoint. The next bind replaces that inert
// registration. This local bookkeeping cannot reinterpret a completed result.
func (h *Host) forgetBoxForwards(id contract.BoxID) {
	h.gate <- struct{}{}
	defer h.unlock()
	for f := range h.forwards {
		if f.Box == id {
			delete(h.forwards, f)
			delete(h.bound, f)
		}
	}
}

const frameScript = `set -u
tmp=$(mktemp -d) || exit 254
trap 'rm -rf "$tmp"' EXIT
IFS= read -r header || exit 254
case "$header" in "DYNA-IN "*) size=${header#DYNA-IN } ;; *) exit 254 ;; esac
case "$size" in *[!0-9]*|'') exit 254 ;; esac
[ "${#size}" = 20 ] || exit 254
size=$((10#$size))
head -c "$size" > "$tmp/in" || exit 254
[ "$(wc -c < "$tmp/in")" -eq "$size" ] || exit 254
"$@" < "$tmp/in" > "$tmp/out" 2> "$tmp/err"
status=$?
if [ "$status" -eq 0 ]; then cat "$tmp/err" >&2; else cat "$tmp/err" >> "$tmp/out"; fi
cat "$tmp/out"
n=$(wc -c < "$tmp/out")
printf 'DYNA-END %020d %03d\n' "$n" "$status"
`

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func parseReply(b []byte) ([]byte, int, error) {
	const n = 34
	if len(b) < n {
		return nil, 0, errors.New("SSH transport: missing reply trailer")
	}
	t := string(b[len(b)-n:])
	if !strings.HasPrefix(t, "DYNA-END ") || t[29] != ' ' || t[33] != '\n' {
		return nil, 0, errors.New("SSH transport: invalid reply trailer")
	}
	for _, c := range t[9:29] + t[30:33] {
		if c < '0' || c > '9' {
			return nil, 0, errors.New("SSH transport: invalid reply trailer")
		}
	}
	size, err := strconv.ParseInt(t[9:29], 10, 64)
	if err != nil || size != int64(len(b)-n) {
		return nil, 0, errors.New("SSH transport: invalid reply length")
	}
	status, _ := strconv.Atoi(t[30:33])
	if status > 255 {
		return nil, 0, errors.New("SSH transport: invalid reply status")
	}
	return b[:len(b)-n], status, nil
}

type remoteExit int

func (e remoteExit) Error() string { return fmt.Sprintf("host command exited with status %d", e) }

const (
	// failureLines and failureBytes bound what a failed command's error carries of its output. Podman ends its stderr with
	// its own error, so the last lines are the ones that say why.
	failureLines = 5
	failureBytes = 512
	// failureWindow is the end of the output that is read for those lines, so a command that printed a lot costs no more.
	failureWindow = 8 << 10
)

// commandFailed is a host command that exited nonzero, with the end of its output, which the frame puts after stdout when
// the command fails. It unwraps to the bare status, which is what callers compare.
type commandFailed struct {
	exit remoteExit
	tail string
}

func (e commandFailed) Error() string {
	if e.tail == "" {
		return e.exit.Error()
	}
	return e.exit.Error() + ": " + e.tail
}
func (e commandFailed) Unwrap() error { return e.exit }

// outputTail is the last few lines of a failed command's output on one line, masked like other command output and bounded.
func outputTail(out []byte) string {
	cut := len(out) > failureWindow
	if cut {
		out = out[len(out)-failureWindow:]
	}
	lines := strings.Split(strings.ToValidUTF8(string(out), ""), "\n")
	if cut {
		lines = lines[1:] // It starts partway through a line.
	}
	var kept []string
	for i := len(lines) - 1; i >= 0 && len(kept) < failureLines; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			kept = append([]string{line}, kept...)
		}
	}
	tail := harness.Mask(strings.Join(kept, "; "))
	if len(tail) > failureBytes {
		tail = "..." + strings.ToValidUTF8(tail[len(tail)-failureBytes:], "")
	}
	return tail
}

func (h *Host) run(ctx context.Context, argv ...string) ([]byte, error) {
	return h.runInput(ctx, nil, argv...)
}
func (h *Host) runInput(ctx context.Context, input []byte, argv ...string) ([]byte, error) {
	select {
	case h.shortGate <- struct{}{}:
		defer func() { <-h.shortGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return h.runUnbounded(ctx, input, argv...)
}
func (h *Host) runUnbounded(ctx context.Context, input []byte, argv ...string) ([]byte, error) {
	if err := h.lock(ctx); err != nil {
		return nil, err
	}
	a, err := h.admit(ctx, "")
	if err != nil {
		h.unlock()
		return nil, err
	}
	err = h.ensure(ctx, a)
	h.unlock()
	if err != nil {
		return nil, err
	}
	return h.executeOver(ctx, h.base(), input, argv...)
}
func (h *Host) execute(ctx context.Context, argv ...string) ([]byte, error) {
	return h.executeInput(ctx, nil, argv...)
}
func (h *Host) executeInput(ctx context.Context, input []byte, argv ...string) ([]byte, error) {
	return h.executeOver(ctx, h.base(), input, argv...)
}
func (h *Host) executeOver(ctx context.Context, ssh []string, input []byte, argv ...string) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A previous uncertain command must be cancelled before a later operation can claim cleanup succeeded.
	if err := h.joinPending(ctx); err != nil {
		return nil, err
	}
	return h.executeFrame(ctx, ssh, input, argv...)
}

// executeFrame carries one command without starting a master or recovering a previous command.
func (h *Host) executeFrame(ctx context.Context, ssh []string, input []byte, argv ...string) ([]byte, error) {
	// Do not retry a mutation after an uncertain reply; reconcile containers instead.
	parts := []string{"bash", "-c", frameScript, "dyna-frame"}
	var token string
	if bounded, _ := ctx.Value(remoteCancelKey{}).(bool); bounded {
		nonce := make([]byte, 16)
		if _, err := rand.Read(nonce); err != nil {
			return nil, err
		}
		token = hex.EncodeToString(nonce)
		parts = []string{"setsid", "--wait", "bash", "-c", cancellableFrameScript, "dyna-frame", token}
	}
	parts = append(parts, argv...)
	for i := range parts {
		parts[i] = quote(parts[i])
	}
	args := append(ssh, h.destination, strings.Join(parts, " "))
	frame := append([]byte(fmt.Sprintf("DYNA-IN %020d\n", len(input))), input...)
	var out []byte
	var sshErr error
	progress, _ := ctx.Value(byteProgressKey{}).(func(int))
	if streaming, ok := h.runner.(ProgressRunner); ok && progress != nil && len(input) > 0 {
		out, sshErr = streaming.RunProgress(ctx, frame, progress, args...)
	} else {
		out, sshErr = h.runner.Run(ctx, frame, args...)
	}
	body, status, replyErr := parseReply(out)
	// A complete frame is the operation's confirmed result, even if the
	// caller's context or SSH exit raced its trailer. Only a missing/invalid
	// trailer leaves a remote mutation to cancel and join.
	if token != "" && replyErr != nil {
		h.pendingMu.Lock()
		h.uncertainty.Add(1)
		h.pendingCancels[token] = struct{}{}
		h.pendingMu.Unlock()
		deadline := time.Now().Add(box.StartCleanupBudget)
		if limit, ok := ctx.Value(remoteCancelDeadlineKey{}).(time.Time); ok && limit.Before(deadline) {
			deadline = limit
		}
		cleanup, stop := context.WithDeadline(context.WithoutCancel(ctx), deadline)
		defer stop()
		if err := h.cancelRemote(cleanup, token); err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", replyErr, sshErr)
	}
	if replyErr != nil {
		return nil, fmt.Errorf("%w: %v", replyErr, sshErr)
	}
	if status != 0 {
		return body, commandFailed{exit: remoteExit(status), tail: outputTail(body)}
	}
	return body, nil
}

// A pre-upgrade agent still checks its mount on reconnect. Wait until the last
// one exits, then let the old daemon unmount its trees. A crash may have left
// disconnected FUSE mounts behind. Never walk them or touch workspace volumes.
const retireCatalogScript = `
legacy=$1/mcp
[ -d "$legacy" ] || exit 0
using=$(podman ps -q --filter volume=/run/dyna/mcpfs) || exit 1
[ -z "$using" ] || exit 0
state=$(systemctl --user show -p ActiveState --value dyna-mcpfs.service) || exit 1
case "$state" in
  inactive|failed) ;;
  *) systemctl --user stop dyna-mcpfs.service || exit 1 ;;
esac
shopt -s nullglob
for scope in "$legacy"/sockets/*; do
  [ -d "$scope" ] && [ ! -L "$scope" ] || continue
  fusermount3 -uz -- "$scope/tree" 2>/dev/null || :
  rmdir --ignore-fail-on-non-empty -- "$scope/tree" 2>/dev/null || :
  rm -f -- "$scope/mcpfs.sock"
  rmdir --ignore-fail-on-non-empty -- "$scope" || exit 1
done
rm -f -- "$legacy/control.sock"
rmdir --ignore-fail-on-non-empty -- "$legacy/sockets" "$legacy" 2>/dev/null || :
`

// Maintain removes dangling images and compacts caches without deleting borrowed objects.
func (h *Host) Maintain(ctx context.Context, layout box.Layout, wanted string) error {
	if _, err := h.runUnbounded(ctx, nil, "bash", "-c", retireCatalogScript, "dyna-retire-catalog", layout.HostData); err != nil {
		return err
	}
	_, err := h.runUnbounded(ctx, nil, "bash", "-c", `podman image prune -f >/dev/null || exit; for repo in "$1"/*/*.git; do [ -d "$repo" ] || continue; git -C "$repo" gc --no-prune >/dev/null || exit; done`, "dyna-maintain", layout.HostGitRoot())
	if err != nil {
		return err
	}
	return h.PruneBinaries(ctx, layout.HostBin(), wanted)
}

// RemoveRoom deletes a room's folder. It runs in the user namespace, since a box can leave read-only folders and files
// under a subordinate ID that the host user cannot remove. Its size has no bound, so it takes no short-command slot.
func (h *Host) RemoveRoom(ctx context.Context, dir string) error {
	_, err := h.runUnbounded(ctx, nil, "podman", "unshare", "rm", "-rf", "--", dir)
	return err
}

func sliceBoxID(name string) (contract.BoxID, error) {
	if filepath.Base(name) != name || !strings.HasPrefix(name, "dyna-") || !strings.HasSuffix(name, ".slice") || name == "dyna-.slice" {
		return "", errors.New("invalid slice name")
	}
	return contract.BoxID(strings.TrimSuffix(strings.TrimPrefix(name, "dyna-"), ".slice")), nil
}
func (h *Host) EnsureSlice(ctx context.Context, s box.Slice) error {
	id, err := sliceBoxID(s.Name)
	if err != nil {
		return err
	}
	script := `systemctl --user start "$1" || true
exec systemctl --user set-property --runtime "$@"`
	_, err = h.namespace(ctx, id, "use", "bash", "-c", script, "dyna-ensure-slice", s.Name,
		fmt.Sprintf("CPUQuota=%d%%", s.CPUs*100), fmt.Sprintf("MemoryHigh=%d", s.MemHigh), fmt.Sprintf("MemoryMax=%d", s.MemMax), fmt.Sprintf("TasksMax=%d", s.Pids))
	return err
}
func (h *Host) RemoveSlice(ctx context.Context, name string) error {
	id, err := sliceBoxID(name)
	if err != nil {
		return err
	}
	_, err = h.namespaceDelete(ctx, id, "bash", "-c", "set -eu\n"+removeSliceScript, "dyna-remove-slice", string(id), name)
	return err
}

// The engine host may also be registered for compute. Neither sessions nor
// hook runs get a provider installation, account or a parent of either.
func (h *Host) providerMount(m box.Mount) bool {
	layout := box.Layout{HostData: h.dataDir}
	src, dest := filepath.Clean(m.HostPath), filepath.Clean(m.BoxPath)
	return overlaps(src, filepath.Dir(layout.HostAgyBinary())) || overlaps(src, layout.HostVibe()) || overlaps(src, layout.ProviderScratch()) ||
		overlaps(dest, "/opt/agy") || overlaps(dest, contract.AgyStateDir) ||
		overlaps(dest, box.VibeDir) || overlaps(dest, filepath.Dir(provider.VibeEnv))
}

func overlaps(a, b string) bool {
	return a == b || a == "/" || b == "/" || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (h *Host) containerCommand(ctx context.Context, c box.ContainerSpec) ([]string, error) {
	if _, err := h.admit(ctx, c.Box); err != nil {
		return nil, err
	}
	for _, m := range c.Mounts {
		if h.providerMount(m) {
			return nil, errUnproven
		}
	}
	userns := []string{boxUserNS}
	if c.Pod != "" {
		// The pod sets the mapping, and Podman refuses --userns beside --pod.
		userns = []string{"--pod", c.Pod}
	}
	args := append([]string{"podman", "--cgroup-manager=systemd", "create", "--name", string(c.Box)}, userns...)
	args = append(args, "--user", "1000:1000", "--label", "dyna.box="+string(c.Box), "--cgroup-parent="+c.Slice, "--cgroupns=private", "--systemd=always", "--stop-signal", "SIGTERM", "--entrypoint", "/usr/bin/tini", "--tmpfs", "/run/dyna:mode=1777", "--env", "HOME=/box/home", "--env", "PI_CODING_AGENT_DIR=/box/pi", "--volume", "dyna-box-"+string(c.Box)+":/box")
	if c.CPUs > 0 {
		args = append(args, "--cpus="+strconv.Itoa(c.CPUs))
	}
	if c.MemBytes > 0 {
		args = append(args, "--memory="+strconv.FormatInt(c.MemBytes, 10))
	}
	var binaryRoot string
	for _, m := range c.Mounts {
		if m.BoxPath == "/opt/dyna/bin/current" {
			binaryRoot = filepath.Dir(m.HostPath)
		}
		if m.BoxPath == "/opt/dyna/bin" {
			binaryRoot = m.HostPath
		}
		if err := h.makeMountFolder(ctx, m); err != nil {
			return nil, err
		}
		v := m.HostPath + ":" + m.BoxPath
		if m.ReadOnly {
			v += ":ro"
		}
		args = append(args, "--volume", v)
	}
	for _, v := range c.Volumes {
		args = append(args, "--volume", stackVolumeFlag(c.Box, v))
	}
	for _, e := range c.Env {
		args = append(args, "--env", e.Name+"="+e.Value)
	}
	for _, l := range c.Labels {
		args = append(args, "--label", l.Key+"="+l.Value)
	}
	if c.GPUCard != nil {
		// Let Vulkan discover CDI's vendor ICDs instead of an image's forced software ICD.
		args = append(args, "--unsetenv=VK_ICD_FILENAMES", "--device", fmt.Sprintf("nvidia.com/gpu=%d", *c.GPUCard))
	}
	args = append(args, c.Image, "--", "/opt/dyna/bin/current/dyna", "box-agent")
	var checks string
	for _, need := range c.Needs {
		switch need {
		case box.NeedNestedContainers:
			checks += "test -c /dev/net/tun || { printf nested-containers; exit 254; }; "
			args = append(args[:len(args)-4], append([]string{"--device", "/dev/net/tun", "--security-opt", "unmask=/proc/sys"}, args[len(args)-4:]...)...)
		case box.NeedKVM:
			checks += "test -c /dev/kvm || { printf kvm; exit 254; }; "
			args = append(args[:len(args)-4], append([]string{"--device", "/dev/kvm", "--group-add", "keep-groups"}, args[len(args)-4:]...)...)
		}
	}
	if binaryRoot != "" {
		// The collector uses this lock too: a pin becomes a container reference before it can be pruned.
		args = append([]string{"bash", "-c", pinCreateScript, "dyna-pin-create", binaryRoot}, args...)
	}
	if checks != "" {
		args = append([]string{"bash", "-c", checks + `exec "$@"`, "dyna-devices"}, args...)
	}
	return args, nil
}

func (h *Host) CreateContainer(ctx context.Context, c box.ContainerSpec) error {
	args, err := h.containerCommand(ctx, c)
	if err != nil {
		return err
	}
	out, err := h.namespace(ctx, c.Box, "create", recoverCreateCommand(c.Box, args)...)
	return containerFailure(out, err)
}

func containerFailure(out []byte, err error) error {
	var exit remoteExit
	if errors.As(err, &exit) && exit == 254 {
		switch string(out) {
		case string(box.NeedNestedContainers):
			return box.MissingDevice{Need: box.NeedNestedContainers}
		case string(box.NeedKVM):
			return box.MissingDevice{Need: box.NeedKVM}
		}
	}
	return imageFailure(err)
}

// imageMarkers are lowercase podman messages that say the image could not be pulled, found or read: they say nothing about the host.
var imageMarkers = []string{"trying to pull", "registry", "short-name", "name unknown", "unauthorized", "auth token", "manifest", "pull access denied", "image not known", "invalid reference format"}

// imageFailure types the podman errors that say the image is missing or invalid. An error that matches no marker is
// treated as a host failure and counts toward quarantine, so a new image message must be added above.
func imageFailure(err error) error {
	if err == nil {
		return nil
	}
	message := strings.ToLower(err.Error())
	for _, marker := range imageMarkers {
		if strings.Contains(message, marker) {
			return box.ImageCreateError{Err: err}
		}
	}
	return err
}
func (h *Host) StartContainer(ctx context.Context, id contract.BoxID) error {
	// A warm start has no creation spec. If recovery removes an orphan, retain
	// this failure: the next reconciliation observes absence and recreates it
	// with the workspace and stack volumes intact.
	script := recoverRemoving + `id=$1; shift
status=0
"$@" || status=$?
if [ "$status" = 125 ]; then
 recover_removing "$id" || true
fi
exit "$status"`
	_, err := h.atEpoch(ctx, id, "launch", "bash", "-c", script, "dyna-recover-start", string(id), "podman", "--cgroup-manager=systemd", "start", string(id))
	return err
}
func (h *Host) StopContainer(ctx context.Context, id contract.BoxID) error {
	_, err := h.namespaceDelete(ctx, id, "podman", "--cgroup-manager=systemd", "stop", "--ignore", string(id))
	return err
}
func (h *Host) RemoveContainer(ctx context.Context, id contract.BoxID) error {
	return h.removeBoxNow(ctx, id, false)
}

// RemoveVolume removes the whole unused namespace, not just its workspace.
// All destructive paths use the same atomic container/pod/workspace/stack body.
func (h *Host) RemoveVolume(ctx context.Context, id contract.BoxID) error {
	return h.removeBoxNow(ctx, id, true)
}

// HoldsBox says whether this host has a box's container or its volume. Each exists command exits 1 for one that is missing.
func (h *Host) HoldsBox(ctx context.Context, id contract.BoxID) (bool, error) {
	_, err := h.run(ctx, "bash", "-c", `podman container exists "$1" && exit 0; status=$?; [ "$status" = 1 ] || exit "$status"; podman volume exists "$2"`, "dyna-holds", string(id), "dyna-box-"+string(id))
	var exit remoteExit
	if errors.As(err, &exit) && exit == 1 {
		return false, nil
	}
	return err == nil, err
}
func (h *Host) ListContainers(ctx context.Context) ([]box.ContainerStatus, error) {
	b, err := h.run(ctx, "podman", "--cgroup-manager=systemd", "ps", "--all", "--filter", "label=dyna.box", "--format", "json")
	if err != nil {
		return nil, err
	}
	var records []struct {
		Labels map[string]string `json:"Labels"`
		State  string            `json:"State"`
	}
	if err := json.Unmarshal(b, &records); err != nil {
		return nil, err
	}
	out := make([]box.ContainerStatus, 0, len(records))
	for _, r := range records {
		out = append(out, box.ContainerStatus{Box: contract.BoxID(r.Labels["dyna.box"]), Running: r.State == "running", StaleLayout: r.Labels["dyna.layout"] != box.ContainerLayout || r.State == "removing", Binary: r.Labels["dyna.binary"], Stack: r.Labels[StackHashLabel], Handoff: r.Labels[box.HandoffLabel]})
	}
	return out, nil
}

var _ box.HostDriver = (*Host)(nil)

// MachineID reads the host identity over the authenticated SSH transport.
func (h *Host) MachineID(ctx context.Context) (string, error) {
	b, only, err := h.execOnlyProbe(ctx, false)
	if err == nil && !only {
		b, err = h.run(ctx, "cat", "/etc/machine-id")
	}
	if err != nil {
		return "", err
	}
	return ParseMachineID(b)
}

// ParseMachineID validates local and remote machine IDs identically. systemd
// reserves the all-zero ID; it cannot establish either identity or difference.
func ParseMachineID(b []byte) (string, error) {
	value := strings.TrimSpace(string(b))
	if len(value) != 32 || value == "00000000000000000000000000000000" || strings.Trim(value, "0123456789abcdef") != "" {
		return "", errors.New("invalid host machine-id")
	}
	return value, nil
}

// SetServices sets which services each heartbeat reads the state of.
func (h *Host) SetServices(f func() []contract.ServiceID) { h.services = f }
