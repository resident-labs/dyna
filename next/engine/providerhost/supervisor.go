// Package providerhost manages rootless provider containers on the engine host.
// It has no compute placement, room, box credentials or workspace mounts.
package providerhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/images"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"golang.org/x/net/http2"
)

// Supervisor is stateless across engine deploys. The account gate serializes
// activation changes; a fixed Podman name also excludes overlapping runtimes.
type Supervisor struct {
	Layout box.Layout
	Binary string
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

// lookup returns an immutable container ID. A name is never enough authority to
// attach to (or remove) a container; it can be reused while the engine is down.
func lookup(ctx context.Context, a private.Activation) (id string, running bool, err error) {
	if a.Provider == "" || a.Account == "" || a.Generation <= 0 {
		return "", false, errors.New("missing provider activation")
	}
	if err := exec.CommandContext(ctx, "podman", "container", "exists", name(a)).Run(); err != nil {
		var exit *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, errors.New("could not confirm provider container presence")
	}
	out, err := exec.CommandContext(ctx, "podman", "container", "inspect", "--format", `{{.Id}} {{.State.Running}} {{index .Config.Labels "`+activationLabel+`"}}`, name(a)).Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) != 3 || fields[2] != identity(a) || (fields[1] != "true" && fields[1] != "false") {
		return "", false, errors.New("could not verify provider container ownership")
	}
	if b, err := hex.DecodeString(fields[0]); err != nil || len(b) != 32 {
		return "", false, errors.New("invalid provider container ID")
	}
	return fields[0], fields[1] == "true", nil
}

// Start never adopts another activation or restarts a stopped runtime. A failed
// start leaves the provider held until Stop confirms cleanup. Only the CLI needs
// a local sign-in: PiG uses the activation-bound engine proxy over the link.
func (s *Supervisor) Start(ctx context.Context, a private.Activation) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	id, running, err := lookup(ctx, a)
	if err != nil {
		return err
	}
	if id == "" {
		if !filepath.IsAbs(s.Binary) || strings.Contains(s.Binary, ":") {
			return errors.New("invalid runtime binary mount")
		}
		args := []string{"run", "--detach", "--pull=never", "--name", name(a), "--label", activationLabel + "=" + identity(a),
			"--network=none", "--http-proxy=false", "--read-only", "--cap-drop=all", "--security-opt=no-new-privileges",
			"--userns=keep-id:uid=1000,gid=1000", "--user=1000:1000", "--workdir=/tmp", "--log-driver=none",
			"--volume", s.Binary + ":" + runtimeBinary + ":ro"}
		adapter := "pig"
		if a.Provider == contract.ProviderAgy {
			account := string(a.Account)
			if !filepath.IsAbs(s.Layout.HostData) || strings.Contains(s.Layout.HostData, ":") || !filepath.IsLocal(account) || filepath.Base(account) != account || account == "." || strings.Contains(account, ":") {
				return errors.New("invalid agy account mount")
			}
			token := s.Layout.HostAgyToken(account)
			info, err := os.Lstat(token)
			if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
				return errors.New("agy account token unavailable")
			}
			args = append(args, "--volume", s.Layout.HostAgyBinary()+":"+box.AgyBinary+":ro", "--volume", token+":"+provider.TokenPath+":ro")
			adapter = "agy"
		}
		args = append(args, "localhost/"+podman.BaseTag(images.BaseContainerfile), runtimeBinary, "provider-runtime", adapter)
		if err := exec.CommandContext(ctx, "podman", args...).Run(); err != nil {
			return errors.New("could not start provider container")
		}
		id, running, err = lookup(ctx, a)
		if err != nil {
			return err
		}
	}
	if !running || exec.CommandContext(ctx, "podman", "exec", id, runtimeBinary, "provider-link", "probe").Run() != nil {
		return errors.New("provider runtime not ready")
	}
	return nil
}

// Stop is idempotent, including after a crash between podman rm and publishing
// the next activation. A failed inspection is not evidence of absence.
func (s *Supervisor) Stop(ctx context.Context, a private.Activation) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	id, _, err := lookup(ctx, a)
	if err != nil || id == "" {
		return err
	}
	if exec.CommandContext(ctx, "podman", "rm", "--force", "--time=5", id).Run() != nil {
		return errors.New("could not remove provider container")
	}
	id, _, err = lookup(ctx, a)
	if err != nil {
		return err
	}
	if id != "" {
		return errors.New("provider container still present")
	}
	return nil
}

func link(ctx context.Context, a private.Activation, session contract.SessionID, generation, op string) (*exec.Cmd, error) {
	if session == "" || generation == "" {
		return nil, errors.New("missing runtime conversation binding")
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	id, running, err := lookup(check, a)
	if err != nil {
		return nil, err
	}
	if !running {
		return nil, errors.New("provider runtime not running")
	}
	key := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q:%q", session, generation)))
	return exec.CommandContext(ctx, "podman", "exec", "-i", id, runtimeBinary, "provider-link", op, key), nil
}

// Retire permanently ends one native conversation, never its compute or the
// other workers in this provider. A disconnected Serve alone does not retire it.
func (s *Supervisor) Retire(ctx context.Context, a private.Activation, session contract.SessionID, generation string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd, err := link(ctx, a, session, generation, "retire")
	if err != nil {
		return err
	}
	if cmd.Run() != nil {
		return errors.New("provider conversation retirement unconfirmed")
	}
	return nil
}

// Serve opens one session-bound stream from the engine. Only this handler can
// receive requests on it; the worker cannot name an engine principal or a box.
// No request is retried here, including one interrupted during an engine deploy.
func (s *Supervisor) Serve(ctx context.Context, a private.Activation, session contract.SessionID, generation string, handler http.Handler) error {
	if handler == nil {
		return errors.New("missing runtime handler")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := link(ctx, a, session, generation, "attach")
	if err != nil {
		return err
	}
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	local, remote := os.NewFile(uintptr(pair[0]), "runtime-server"), os.NewFile(uintptr(pair[1]), "runtime-link")
	conn, err := net.FileConn(local)
	local.Close()
	if err != nil {
		remote.Close()
		return err
	}
	defer conn.Close()
	cmd.Stdin, cmd.Stdout = remote, remote
	err = cmd.Start()
	remote.Close()
	if err != nil {
		return errors.New("could not open provider link")
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	new(http2.Server).ServeConn(conn, &http2.ServeConnOpts{Context: ctx, Handler: handler})
	err = ctx.Err()
	cancel()
	_ = cmd.Wait()
	if err != nil {
		return err
	}
	return errors.New("provider link disconnected")
}
