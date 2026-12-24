// Package providerhost manages rootless provider containers on the engine host.
// It has no compute placement, room, box credentials or workspace mounts.
package providerhost

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/egress"
	"github.com/resident-labs/dyna/box/images"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

var (
	errLookup                = errors.New("could not inspect provider container")
	errInvalidLookup         = fmt.Errorf("%w: malformed container state", errLookup)
	errRemove                = errors.New("could not remove provider container")
	ErrLinkNotStarted        = errors.New("provider link did not start")
	ErrDisconnected          = errors.New("provider link disconnected")
	ErrRuntimeLost           = errors.New("provider runtime identity lost")
	ErrConversationLost      = errors.New("provider conversation lost: reconcile before a fresh generation")
	ErrRetirementUnconfirmed = errors.New("provider conversation retirement unconfirmed")
	ErrCapacity              = errors.New("provider runtime capacity exhausted")
	// Only a new conversation's HOME was refused. A resume needs no new
	// room, so it may still start. Every check for ErrCapacity matches it.
	ErrNoRoom         = fmt.Errorf("%w: no room for a new conversation", ErrCapacity)
	ErrMemoryPressure = fmt.Errorf("%w: memory pressure", ErrCapacity)
	ErrTaskPressure   = fmt.Errorf("%w: thread pressure", ErrCapacity)
)

type linkReadyKey struct{}

// WithLinkReady has Serve, Resume or Reattach call ready once the provider
// accepts the link, before anything reaches the worker: a slot is now held
// or was never needed. Every other outcome returns instead.
func WithLinkReady(ctx context.Context, ready func()) context.Context {
	return context.WithValue(ctx, linkReadyKey{}, ready)
}

// LinkReady is how a runtime host reports that acceptance.
func LinkReady(ctx context.Context) {
	if ready, ok := ctx.Value(linkReadyKey{}).(func()); ok {
		ready()
	}
}

// Serialize launches across providers in this engine.
var startLock sync.Mutex

// Supervisor records one immutable boot receipt per activation. The account
// gate serializes changes and a fixed name excludes overlapping runtimes.
type Supervisor struct {
	Layout           box.Layout
	Binary           string
	ActivationServes func(context.Context, private.Activation) (bool, error)
	mu               sync.Mutex
	exits            map[contract.AccountProvider]*exit
	revoked          map[contract.AccountProvider]int64

	linksMu  sync.Mutex
	links    map[net.Conn]struct{}
	shutdown bool
}

const (
	runtimeBinary   = "/opt/dyna/runtime"
	activationLabel = "dyna.provider.activation"
)

func name(a private.Activation) string {
	return fmt.Sprintf("dyna-provider-%x", sha256.Sum256([]byte(a.Provider)))
}

func identity(a private.Activation) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q:%q:%d", a.Provider, a.Account, a.Generation)))
}

func validBoot(boot string) bool {
	return len(boot) >= 16 && len(boot) <= 80 && !strings.ContainsAny(boot, " \t\r\n\x00")
}

// An interrupted start may not have published a receipt. A damaged receipt
// is different: we cannot establish which immutable container must be gone.
func (s *Supervisor) receipt(a private.Activation) (id, boot string, err error) {
	if !filepath.IsAbs(s.Layout.Data) {
		return "", "", errors.New("missing provider boot directory")
	}
	record, err := os.ReadFile(s.Layout.ProviderBoot(identity(a)))
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	body := string(record)
	if rest, versioned := strings.CutPrefix(body, "agy2 "); versioned {
		var digest string
		digest, body, _ = strings.Cut(rest, " ")
		if b, err := hex.DecodeString(digest); a.Provider != contract.ProviderAgy || err != nil || len(b) != sha256.Size {
			return "", "", ErrRuntimeLost
		}
	}
	id, boot, ok := strings.Cut(body, " ")
	if b, decodeErr := hex.DecodeString(id); err != nil || !ok || decodeErr != nil || len(b) != 32 || !validBoot(boot) {
		return "", "", ErrRuntimeLost
	}
	return id, boot, nil
}

// A timed-out Podman process may leave a descendant holding the output pipe.
// Bound the drain as well as the command while the switch owns the lock.
func podmanOutput(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "podman", args...)
	cmd.WaitDelay = 2 * time.Second
	return cmd.Output()
}

func exists(ctx context.Context, ref string) (bool, error) {
	if err := exec.CommandContext(ctx, "podman", "container", "exists", ref).Run(); err != nil {
		var exit *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1 {
			return false, nil
		}
		return false, errLookup
	}
	return true, nil
}

// lookup returns an immutable container ID and the host PID of the container's
// init, 0 once that is gone. A name is never enough authority to attach to
// (or remove) a container; it can be reused while the engine is down.
func lookup(ctx context.Context, a private.Activation) (id string, pid int, err error) {
	if a.Provider == "" || a.Account == "" || a.Generation <= 0 {
		return "", 0, errors.New("missing provider activation")
	}
	if present, err := exists(ctx, name(a)); err != nil || !present {
		return "", 0, err
	}
	out, err := podmanOutput(ctx, "container", "inspect", "--format", `{{.ID}} {{.State.Running}} {{index .Config.Labels "`+activationLabel+`"}} {{.State.Pid}}`, name(a))
	if err != nil {
		return "", 0, errLookup
	}
	fields := strings.Fields(string(out))
	if len(fields) < 3 {
		return "", 0, errInvalidLookup
	}
	if fields[2] != identity(a) {
		return "", 0, ErrRuntimeLost
	}
	if b, err := hex.DecodeString(fields[0]); err != nil || len(b) != 32 {
		return "", 0, ErrRuntimeLost
	}
	if len(fields) != 4 {
		return "", 0, errInvalidLookup
	}
	if fields[1] == "false" {
		return fields[0], 0, nil
	}
	n, err := strconv.ParseInt(fields[3], 10, 32)
	if fields[1] != "true" || err != nil || n <= 0 {
		return "", 0, errInvalidLookup
	}
	// If conmon died first, even Podman sync can report running forever.
	// Check the host PID of the container's init, never the monitor. Only
	// ESRCH proves it gone. A live PID still needs the usual boot handshake.
	if syscall.Kill(int(n), 0) == syscall.ESRCH {
		return fields[0], 0, nil
	}
	return fields[0], int(n), nil
}

var procDir = "/proc" // tests have their own

// containerRoot is a container's file system as the host sees it. The engine
// and the runtimes run as the same host user, so the engine may use the
// sockets in there without a Podman process for each conversation.
func containerRoot(pid int) string {
	return filepath.Join(procDir, strconv.Itoa(pid), "root")
}

// A boot receipt proves the launcher finished. Without one, exclude any
// surviving launcher before looking up the container: it could otherwise
// appear after Stop confirmed absence. The same lock protects the memory
// budget across fresh starts in the engine and standalone smoke runs.
func (s *Supervisor) fenceLaunch(a private.Activation) (id, boot string, lock *os.File, err error) {
	id, boot, err = s.receipt(a)
	if err != nil || id != "" {
		return id, boot, nil, err
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(runtimeDir) {
		return "", "", nil, errors.New("missing rootless runtime directory")
	}
	lock, err = os.OpenFile(filepath.Join(runtimeDir, "dyna-provider-start.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", "", nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return "", "", nil, errors.New("another provider start is in progress")
	}
	// A launch could have published its receipt before we took the lock.
	id, boot, err = s.receipt(a)
	if err != nil {
		lock.Close()
		return "", "", nil, err
	}
	return id, boot, lock, nil
}

// ProbePublished is the read-only side of Start. A missing receipt must
// never turn a deployment check into permission to launch a runtime.
func (s *Supervisor) ProbePublished(ctx context.Context, a private.Activation) error {
	_, err := s.probePublished(ctx, a)
	return err
}

func (s *Supervisor) probePublished(ctx context.Context, a private.Activation) (root string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	original, boot, err := s.receipt(a)
	if err != nil {
		return "", err
	}
	if original == "" {
		return "", ErrRuntimeLost
	}
	id, pid, err := lookup(ctx, a)
	if err != nil {
		return "", err
	}
	if id != original || pid == 0 {
		return "", ErrRuntimeLost
	}
	root = containerRoot(pid)
	observed, err := provider.Probe(ctx, root)
	if err != nil {
		return "", ErrDisconnected
	}
	if observed != boot {
		return "", ErrRuntimeLost
	}
	return root, nil
}

// A local image operation can occupy Podman for longer than one inspection.
// Give each observation a fresh deadline, within a single limit while the
// switch is locked. Never replay a launch or treat an identity failure as
// contention. Removal must re-establish ownership on every attempt.
const switchRuntimeTimeout = 3 * time.Minute

func retryPodman(ctx context.Context, a private.Activation, stage string, run func(context.Context) error) error {
	backoff := [...]time.Duration{250 * time.Millisecond, time.Second}
	for attempt := 1; ; attempt++ {
		check, cancel := context.WithTimeout(ctx, time.Minute)
		err := run(check)
		cancel()
		if err != errLookup && err != errRemove {
			return err
		}
		if attempt > len(backoff) || ctx.Err() != nil {
			return fmt.Errorf("%s failed after %d Podman attempts: %w", stage, attempt, err)
		}
		slog.Warn("retrying provider runtime operation", "provider", a.Provider, "generation", a.Generation, "stage", stage, "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", stage, ctx.Err())
		case <-time.After(backoff[attempt-1]):
		}
	}
}

func switchLookup(ctx context.Context, a private.Activation, stage string) (id string, pid int, err error) {
	err = retryPodman(ctx, a, stage, func(check context.Context) error {
		id, pid, err = lookup(check, a)
		return err
	})
	return id, pid, err
}

// Start never adopts another activation or restarts a stopped runtime. A failed
// start leaves the provider held until Stop confirms cleanup. Only the CLI needs
// a local sign-in: PiG uses the activation-bound engine proxy over the link.
func (s *Supervisor) Start(ctx context.Context, a private.Activation) error {
	return s.start(ctx, a, noSmoke, nil)
}

func (s *Supervisor) start(ctx context.Context, a private.Activation, smoke smokeMode, restore *refresh) error {
	ctx, cancel := context.WithTimeout(ctx, switchRuntimeTimeout)
	defer cancel()
	if restore != nil && !sameAccount(restore.source, a) {
		return ErrRefreshUnsafe
	}
	startLock.Lock()
	defer startLock.Unlock()
	original, previous, lock, err := s.fenceLaunch(a)
	if err != nil {
		return err
	}
	if lock != nil {
		defer lock.Close()
	}
	fresh := original == ""
	id, pid, err := switchLookup(ctx, a, "inspecting the provider before launch")
	if err != nil {
		return err
	}
	if original != id || (smoke == proofSmoke || restore != nil) && !fresh {
		return smoke.loss("preflight-identity")
	}
	var expected podman.ProviderSpec
	if fresh {
		expected, err = s.launch(ctx, a, smoke, lock, restore)
		if err != nil {
			return err
		}
		id, pid, err = switchLookup(ctx, a, "inspecting the newly launched provider")
		if err != nil {
			if err == ErrRuntimeLost {
				return smoke.loss("launch-ownership")
			}
			return err
		}
		if id != expected.ID {
			return smoke.loss("launch-id")
		}
	}
	if pid == 0 {
		if restore != nil && id != "" {
			// The freshly launched ID and label matched. A startup failure
			// before readiness can roll back and retry the same transfer.
			return errors.New("replacement runtime exited before readiness")
		}
		return smoke.loss("launch-stopped")
	}
	// Retry only the missing sample. Keep the first proof across the probe
	// and every later check so a changed process can never become the baseline.
	capture := func(stage string) (sample podman.ProviderProof, err error) {
		err = retryPodman(ctx, a, stage, func(check context.Context) error {
			sample, err = podman.CaptureProvider(check, expected)
			if errors.Is(err, podman.ErrProviderQuery) {
				return errLookup
			}
			if err != nil {
				return smoke.loss(stage + ": " + err.Error())
			}
			return nil
		})
		return sample, err
	}
	var proof podman.ProviderProof
	// Check both CLI runtimes at launch. Reattach by immutable ID and boot.
	verify := smoke == proofSmoke || fresh && (a.Provider == contract.ProviderAgy || a.Provider == contract.ProviderVibe)
	if verify {
		proof, err = capture("before-probe")
		if err != nil {
			return err
		}
	}
	boot, err := provider.Probe(ctx, containerRoot(pid))
	if err != nil || !validBoot(boot) {
		if smoke == proofSmoke {
			if err != nil {
				return errors.New("provider proof: probe")
			}
			return errors.New("provider proof: probe-receipt")
		}
		return errors.New("provider runtime not ready")
	}
	if !fresh {
		if previous != boot {
			return ErrRuntimeLost
		}
		return nil
	}
	if verify {
		after, err := capture("after-probe")
		if err != nil {
			return err
		}
		if after != proof {
			return smoke.loss("observation-changed")
		}
	}
	record := id + " " + boot
	return s.recordBoot(a, record)
}

// launch returns exactly the identity and mounts used for this activation.
// Never rediscover expected paths from a later binary or from Podman inspect.
func (s *Supervisor) launch(ctx context.Context, a private.Activation, smoke smokeMode, lock *os.File, restore *refresh) (podman.ProviderSpec, error) {
	if !filepath.IsAbs(s.Binary) || strings.Contains(s.Binary, ":") {
		return podman.ProviderSpec{}, errors.New("invalid runtime binary mount")
	}
	spec := podman.ProviderSpec{Name: name(a), ActivationLabel: identity(a), ReadOnlyBinds: map[string]string{runtimeBinary: s.Binary}}
	// Launching takes no memory worth waiting for. Workers wait for it as they start.
	budget := provider.PiG
	if smoke == workerSmoke {
		budget = provider.WorkerSmoke
	} else if smoke == proofSmoke || a.Provider == contract.ProviderVibe {
		budget = provider.Standard
	} else if a.Provider == contract.ProviderAgy {
		budget = provider.Agy
	}
	gb := strconv.Itoa(int(budget))
	tmpfs := podman.ProviderTmpfsOptions
	switch budget {
	case provider.PiG:
		tmpfs = podman.PiGTmpfsOptions
	case provider.WorkerSmoke:
		tmpfs = podman.WorkerSmokeTmpfsOptions
	}
	args := []string{"run", "--detach", "--pull=never", "--name", spec.Name, "--label", activationLabel + "=" + spec.ActivationLabel,
		"--cgroupns=private", "--cpus=" + strconv.Itoa(budget.CPUs()), "--memory=" + gb + "g", "--memory-swap=" + gb + "g",
		"--pids-limit=" + strconv.Itoa(budget.PIDs()), "--tmpfs=/tmp:" + tmpfs,
		"--network=none", "--http-proxy=false", "--read-only", "--cap-drop=all", "--security-opt=no-new-privileges",
		"--userns=keep-id:uid=1000,gid=1000", "--user=1000:1000", "--workdir=/tmp", "--log-driver=k8s-file", "--log-opt=max-size=1m"}
	adapter := "pig"
	if smoke == workerSmoke {
		adapter = "smoke-worker"
	} else if smoke == proofSmoke {
		adapter = "smoke"
		if err := s.addProofFixtures(spec.ReadOnlyBinds); err != nil {
			return podman.ProviderSpec{}, err
		}
	} else if a.Provider == contract.ProviderAgy || a.Provider == contract.ProviderVibe {
		account := string(a.Account)
		if !filepath.IsAbs(s.Layout.HostData) || strings.Contains(s.Layout.HostData, ":") || !filepath.IsLocal(account) || filepath.Base(account) != account || account == "." || strings.Contains(account, ":") {
			return podman.ProviderSpec{}, errors.New("invalid provider account mount")
		}
		if a.Provider == contract.ProviderVibe {
			signIn := s.Layout.HostVibeToken(account)
			release := s.Layout.HostVibeRelease()
			if resolved, err := filepath.EvalSymlinks(release); err != nil || resolved != release {
				return podman.ProviderSpec{}, errors.New("missing or indirect Vibe release")
			}
			if err := provider.CheckVibeSignIn(signIn); err != nil {
				return podman.ProviderSpec{}, err
			}
			spec.ReadOnlyBinds[box.VibeDir] = release
			for _, file := range []string{provider.VibeEnv, provider.VibeAuth} {
				spec.ReadOnlyBinds[file] = filepath.Join(signIn, filepath.Base(file))
			}
			adapter = "vibe"
		} else {
			token := s.Layout.HostAgyToken(account)
			info, err := os.Lstat(token)
			if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
				return podman.ProviderSpec{}, errors.New("agy account token unavailable")
			}
			spec.ReadOnlyBinds[box.AgyBinary] = s.Layout.HostAgyBinary()
			spec.ReadOnlyBinds[provider.TokenPath] = token
			adapter = "agy"
		}
		dir, err := egressDir(a)
		if err != nil {
			return podman.ProviderSpec{}, err
		}
		if err := os.Mkdir(dir, 0700); err != nil {
			return podman.ProviderSpec{}, err
		}
		spec.ReadOnlyBinds[provider.EgressDir] = dir
	}
	scratch, err := s.scratch(a, true)
	if err != nil {
		return podman.ProviderSpec{}, err
	}
	spec.Scratch = scratch
	args = append(args, "--volume", scratch+":"+provider.ScratchDir+":rw,nosuid,nodev,rprivate")
	for _, target := range slices.Sorted(maps.Keys(spec.ReadOnlyBinds)) {
		args = append(args, "--volume", spec.ReadOnlyBinds[target]+":"+target+":ro")
	}
	// The base image's tini would be PID 1 instead of our pinned executable.
	args = append(args, "--init=false", "--entrypoint="+runtimeBinary, "localhost/"+podman.BaseTag(images.BaseContainerfile), "provider-runtime", adapter, gb)
	if restore != nil {
		digest, err := s.transfer(restore, scratch)
		if err != nil {
			return podman.ProviderSpec{}, err
		}
		args = append(args, digest)
	}
	// Podman moves the container into its own cgroup but can leave conmon
	// in the launcher's. A separate user scope keeps the monitor and its log
	// pipes alive across engine restarts. Unlike a transient service, --scope
	// runs podman synchronously and returns its stdout and exit status.
	scope := []string{"--user", "--scope", "--quiet", "--collect", "--description=Dyna provider monitor"}
	// Only systemd 254+ supports this flag. Keep ordinary mounts compatible
	// with older hosts, and never let systemd expand a literal path.
	if slices.ContainsFunc(args, func(arg string) bool { return strings.ContainsAny(arg, "$%") }) {
		scope = append(scope, "--expand-environment=no")
	}
	scope = append(scope, "--", "podman")
	// Inherit the locked open file description through scope setup and Podman
	// even if the engine dies before the container exists. A detached run
	// doesn't consume stdin and conmon redirects it to /dev/null. Never
	// explicitly unlock it: the last close must release the fence.
	cmd := exec.CommandContext(ctx, "systemd-run", append(scope, args...)...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = lock
	launched, err := cmd.Output()
	if err != nil {
		return podman.ProviderSpec{}, errors.New("could not start provider container")
	}
	spec.ID = strings.TrimSpace(string(launched))
	return spec, nil
}

func (s *Supervisor) recordBoot(a private.Activation, record string) error {
	claim := s.Layout.ProviderBoot(identity(a))
	if err := os.MkdirAll(filepath.Dir(claim), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(claim), ".boot-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := io.WriteString(file, record); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := os.Link(file.Name(), claim); err != nil { // never overwrite another launch
		return err
	}
	dir, err := os.Open(filepath.Dir(claim))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Stop is idempotent, including after a crash between podman rm and publishing
// the next activation. A failed inspection is not evidence of absence.
func (s *Supervisor) Stop(ctx context.Context, a private.Activation) error {
	return s.stop(ctx, a, stopOptions{})
}

// StopPublished is recovery after a successful launch. Unlike an interrupted
// start, a published generation must have a receipt, even on a retry after
// removal. Never remove a different container that inherited its name.
func (s *Supervisor) StopPublished(ctx context.Context, a private.Activation) error {
	return s.stop(ctx, a, stopOptions{published: true})
}

type stopOptions struct {
	published, preserve bool
	workers             []private.RefreshWorker
}

func (s *Supervisor) stop(ctx context.Context, a private.Activation, opts stopOptions) error {
	if err := s.Revoke(a); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, switchRuntimeTimeout)
	defer cancel()
	original, _, lock, err := s.fenceLaunch(a)
	if err != nil {
		return err
	}
	if lock != nil {
		defer lock.Close()
	}
	if opts.published && original == "" {
		return ErrRuntimeLost
	}
	// Pin the first verified ID even for an interrupted, unreceipted launch.
	// If rm lost its reply, a fresh lookup can prove the effect or authorize
	// another rm of that same container. Never chase a reused name.
	err = retryPodman(ctx, a, "stopping the provider", func(ctx context.Context) error {
		id, pid, err := lookup(ctx, a)
		if err != nil || id == "" {
			return err
		}
		if original != "" && original != id {
			return ErrRuntimeLost
		}
		original = id
		if opts.published && opts.preserve && pid != 0 {
			present, err := s.CheckRefresh(ctx, a, opts.workers)
			if err != nil {
				return err
			}
			if len(present) != len(opts.workers) {
				return ErrRefreshUnsafe
			}
			if err := exec.CommandContext(ctx, "podman", "kill", "--signal=KILL", id).Run(); err != nil {
				return errors.New("could not stop idle provider runtime for refresh")
			}
			pid = 0
		}
		grace := "--time=5"
		if pid == 0 {
			grace = "--time=0" // no init left to shut down gracefully
		}
		if exec.CommandContext(ctx, "podman", "rm", "--force", grace, id).Run() != nil {
			return errRemove
		}
		return nil
	})
	if err != nil && !errors.Is(err, errRemove) {
		return err
	}
	removeErr := err
	scratch, err := s.scratch(a, false)
	if err != nil {
		return err
	}
	// Even a successful rm needs independent confirmation. Keep this phase
	// read-only so a failed confirmation never replays a successful stop.
	err = retryPodman(ctx, a, "confirming provider removal", func(check context.Context) error {
		if original != "" {
			if present, err := exists(check, name(a)); err != nil {
				return err
			} else if present {
				return errors.New("provider container name not confirmed absent")
			}
			// A rename frees the name without stopping the old account.
			if present, err := exists(check, original); err != nil {
				return err
			} else if present {
				return errors.New("provider container ID not confirmed absent")
			}
		} else if scratch != "" {
			// A launcher may have died before publishing a receipt. A renamed
			// container could still be using this activation's scratch.
			ids, err := podmanOutput(check, "ps", "--all", "--filter", "label="+activationLabel+"="+identity(a), "--quiet")
			if err != nil {
				return errLookup
			}
			if len(ids) != 0 {
				return errors.New("provider activation not confirmed absent")
			}
		}
		return nil
	})
	if err != nil {
		return errors.Join(removeErr, err)
	}
	if scratch != "" && !opts.preserve && provider.RemoveScratch(scratch) != nil {
		return errors.New("could not remove provider scratch")
	}
	if a.Provider == contract.ProviderAgy || a.Provider == contract.ProviderVibe {
		dir, err := egressDir(a)
		if err != nil {
			return err
		}
		return os.RemoveAll(dir)
	}
	return nil
}

// ask sends the runtime's manager one request about a conversation. An error
// with ErrLinkNotStarted proves the manager never had it. After any other
// error it may have acted on it.
func (s *Supervisor) ask(ctx context.Context, a private.Activation, session contract.SessionID, generation, operation string) (root, answer string, err error) {
	unsent := func(err error) (string, string, error) {
		return "", "", fmt.Errorf("%w: %w", ErrLinkNotStarted, err)
	}
	if session == "" || generation == "" {
		return unsent(errors.New("missing runtime conversation binding"))
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	id, pid, err := lookup(check, a)
	if err != nil {
		// Failed observation denies this link, not the activation.
		if errors.Is(err, errLookup) {
			return unsent(ErrDisconnected)
		}
		if err == ErrRuntimeLost {
			s.Revoke(a)
		}
		return unsent(err)
	}
	original, boot, err := s.receipt(a)
	if pid == 0 || err != nil || original != id {
		s.Revoke(a)
		return unsent(ErrRuntimeLost)
	}
	root = containerRoot(pid)
	manager, err := provider.Dial(check, root, provider.Control)
	if err != nil {
		slog.Warn("provider runtime unreachable", "provider", a.Provider, "activation", a.Generation, "session", session, "operation", operation, "error", err)
		return unsent(ErrDisconnected)
	}
	answer, err = provider.Ask(ctx, manager, operation, provider.WorkerKey(session, generation), boot)
	if err != nil {
		return "", "", cmp.Or(ctx.Err(), ErrDisconnected)
	}
	return root, answer, nil
}

// Retire permanently ends one native conversation, never its compute or the
// other workers in this provider. ErrLinkNotStarted means the manager never
// had the request. Once it did, only its confirmation is success.
func (s *Supervisor) Retire(ctx context.Context, a private.Activation, session contract.SessionID, generation string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, answer, err := s.ask(ctx, a, session, generation, "retire")
	if errors.Is(err, ErrLinkNotStarted) {
		return err
	}
	if answer != provider.Retired {
		slog.Error("provider worker retirement not acknowledged", "provider", a.Provider, "activation", a.Generation, "session", session, "answer", answer, "error", err)
		return ErrRetirementUnconfirmed
	}
	return nil
}

// CloseLinks shuts down all engine transports after the model drain, before
// the store closes. Canceling their parent alone only schedules socket closes.
// A link whose handshake is still pending must not start serving afterwards.
func (s *Supervisor) CloseLinks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.linksMu.Lock()
	defer s.linksMu.Unlock()
	s.shutdown = true // written under both locks, readable under either
	for _, current := range s.exits {
		s.closeGate(current)
	}
	for conn := range s.links {
		conn.Close()
	}
}

// Serve opens one session-bound stream from the engine. Only this handler can
// receive requests on it; the worker cannot name an engine principal or a box.
// No request is retried here, including one interrupted during an engine deploy.
func (s *Supervisor) Serve(ctx context.Context, a private.Activation, session contract.SessionID, generation string, handler http.Handler) error {
	return s.serve(ctx, a, session, generation, handler, "attach")
}

// Resume attaches only to a known live or cleanly parked worker. Use it for
// reconnects and after engine restart whenever first creation isn't certain.
func (s *Supervisor) Resume(ctx context.Context, a private.Activation, session contract.SessionID, generation string, handler http.Handler) error {
	return s.serve(ctx, a, session, generation, handler, "resume")
}

// Reattach is Resume for a worker that is still live. Where Resume would
// restart a parked worker in a free slot, it returns ErrCapacity.
func (s *Supervisor) Reattach(ctx context.Context, a private.Activation, session contract.SessionID, generation string, handler http.Handler) error {
	return s.serve(ctx, a, session, generation, handler, "reattach")
}

func (s *Supervisor) serve(ctx context.Context, a private.Activation, session contract.SessionID, generation string, handler http.Handler, op string) error {
	if handler == nil {
		return fmt.Errorf("%w: missing runtime handler", ErrLinkNotStarted)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	root, answer, err := s.ask(ctx, a, session, generation, op)
	if err != nil {
		return err
	}
	switch answer {
	case provider.ConversationLost:
		return ErrConversationLost
	case provider.RuntimeLost:
		s.Revoke(a)
		return ErrRuntimeLost
	case provider.AtCapacity:
		return ErrCapacity
	case provider.MemoryPressure:
		return ErrMemoryPressure
	case provider.TaskPressure:
		return ErrTaskPressure
	case provider.NoRoom:
		return ErrNoRoom
	case provider.Unconfirmed:
		slog.Error("provider worker shutdown unconfirmed on link", "provider", a.Provider, "activation", a.Generation, "session", session, "operation", op)
		return ErrRetirementUnconfirmed
	}
	conn, err := provider.Dial(ctx, root, answer)
	if err != nil {
		return cmp.Or(ctx.Err(), ErrDisconnected)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	LinkReady(ctx)
	if a.Provider == contract.ProviderAgy || a.Provider == contract.ProviderVibe {
		release, err := s.acquireEgress(ctx, a, egress.PublicDial())
		if err != nil {
			return err
		}
		defer release()
	}
	s.linksMu.Lock()
	if s.shutdown {
		s.linksMu.Unlock()
		return context.Canceled
	}
	if s.links == nil {
		s.links = make(map[net.Conn]struct{})
	}
	s.links[conn] = struct{}{}
	s.linksMu.Unlock()
	// Cancellation closes the socket via AfterFunc above. Let net/http cancel
	// the requests when that happens, never before: an open socket could still
	// deliver a shutdown-induced 503 as a terminal refusal to the worker.
	provider.ServeLink(context.WithoutCancel(ctx), conn, handler)
	s.linksMu.Lock()
	delete(s.links, conn)
	s.linksMu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrDisconnected
}
