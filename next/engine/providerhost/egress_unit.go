package providerhost

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box/egress"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract/private"
)

// The mounted socket is part of the runtime's existing activation. The
// manager unit and engine gate also identify the installation, so a new
// engine can revoke the exact exit even before its first worker reattaches.
type egressUnit struct {
	name, socket, gate string
}

func (s *Supervisor) egressUnit(a private.Activation) (egressUnit, error) {
	dir, err := egressDir(a)
	if err != nil {
		return egressUnit{}, err
	}
	digest := sha256.Sum256([]byte(filepath.Clean(s.Layout.Data) + "\x00" + identity(a)))
	name := fmt.Sprintf("dyna-egress-%x", digest[:16])
	return egressUnit{name: name, socket: filepath.Join(dir, provider.EgressSocket), gate: filepath.Join(filepath.Dir(dir), name+".gate")}, nil
}

// Never replace a live listener or a non-socket. The first upgrade can
// find an engine-owned CONNECT socket left over after an unclean shutdown.
func clearStaleSocket(network, path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return errors.New("provider socket path occupied")
	}
	conn, err := net.DialTimeout(network, path, time.Second)
	if err == nil {
		conn.Close()
		return errors.New("provider socket already served")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return err
	}
	return os.Remove(path)
}

func (u egressUnit) start(ctx context.Context, binary string) error {
	info, err := os.Lstat(filepath.Dir(u.socket))
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("missing private provider socket directory")
	}
	if exec.CommandContext(ctx, "systemctl", "--user", "is-active", "--quiet", u.name+".socket").Run() == nil {
		if socket, err := os.Lstat(u.socket); err != nil || socket.Mode()&os.ModeSocket == 0 {
			return errors.New("provider egress socket is missing")
		}
		return nil
	}
	if err := clearStaleSocket("unix", u.socket); err != nil {
		return err
	}
	// Socket activation keeps even the next CONNECT queued through a helper
	// crash. No worker can reach the gate through the read-only mount. env -i
	// clears the user manager's environment as well as the engine's.
	args := []string{"--user", "--quiet", "--collect", "--unit=" + u.name,
		"--socket-property=ListenStream=" + u.socket, "--socket-property=SocketMode=0600", "--socket-property=RemoveOnStop=yes",
		"--property=TimeoutStopSec=5s", "--property=NoNewPrivileges=yes", "--property=RestrictAddressFamilies=AF_UNIX"}
	if strings.ContainsAny(binary+u.gate, "$%") {
		args = append(args, "--expand-environment=no")
	}
	// CLI package initialization must not look up a home, create rclone
	// configuration or discover an engine socket in the user manager.
	args = append(args, "--", "/usr/bin/env", "-i", "HOME=/dev/null", "RCLONE_CONFIG=/dev/null", "DYNA_SOCKET=/dev/null", binary, "provider-egress", u.gate)
	if err := exec.CommandContext(ctx, "systemd-run", args...).Run(); err != nil {
		return fmt.Errorf("start provider egress socket: %w", err)
	}
	return nil
}

func (u egressUnit) stop(ctx context.Context) error {
	// Stop the socket too, or another CONNECT could start a new helper.
	err := exec.CommandContext(ctx, "systemctl", "--user", "stop", u.name+".socket", u.name+".service").Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 5 {
		// A never-triggered service may already have been collected with
		// its socket. Confirm neither unit is still running.
		out, check := exec.CommandContext(ctx, "systemctl", "--user", "show", "--property=ActiveState", "--value", u.name+".socket", u.name+".service").Output()
		if check == nil && strings.Join(strings.Fields(string(out)), " ") == "inactive inactive" {
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("stop provider egress: %w", err)
	}
	return nil
}

// ServeEgress runs in the user manager's socket-activated helper. It holds
// the two stream endpoints, never a store handle, account or dial policy.
func ServeEgress(ctx context.Context, gate string) error {
	file := os.NewFile(3, "provider-egress")
	listener, err := net.FileListener(file)
	file.Close()
	if err != nil {
		return err
	}
	return egress.Serve(ctx, []net.Listener{listener}, gateDial(gate))
}
