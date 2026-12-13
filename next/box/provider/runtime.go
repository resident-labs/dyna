// Package provider runs inside one provider container. A short-lived link
// process bridges each host connection to a persistent conversation worker.
package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box"
)

const (
	TokenPath = "/run/dyna/account/antigravity-acp/antigravity-oauth-token"
	agySHA256 = "e3750a6a1ff2fe9270e1ba85fecb3299e425aea6c372b8cc3ae4781803c83d82" // 1.5.26
	control   = "/tmp/dyna-provider.sock"
)

// Run checks the actual mounts, not the host paths they came from, before
// opening the control socket. The CLI itself is never run by a readiness check.
func Run(ctx context.Context, adapter string) error {
	switch adapter {
	case "pig":
	case "agy":
		if err := checkAgy(box.AgyBinary, TokenPath); err != nil {
			return err
		}
	default:
		return errors.New("unknown runtime adapter")
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	return supervise(ctx, control, binary)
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

type request struct{ Operation, Key string }

type worker struct {
	socket string
	cancel context.CancelFunc
	done   chan struct{}
	clean  bool // published by done; includes the adapter joining its native children
}

// The manager owns conversation lifetimes. Disconnecting a link does not tear
// down the worker or any operation it has already sent. A dead generation stays
// retired for the rest of this activation; it must never silently start over.
func supervise(ctx context.Context, socket, binary string) error {
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	workers := map[string]*worker{}
	var mu sync.Mutex
	var group sync.WaitGroup
	defer func() {
		cancel()
		group.Wait()
		for _, w := range workers {
			if w != nil {
				<-w.done
			}
		}
	}()
	for {
		c, err := listener.Accept()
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
				json.NewEncoder(c).Encode("ready")
				return
			}
			if key, err := hex.DecodeString(req.Key); err != nil || len(key) != 32 {
				return
			}
			mu.Lock()
			w, seen := workers[req.Key]
			switch req.Operation {
			case "attach":
				if !seen {
					w, err = startWorker(ctx, binary)
					if err != nil {
						mu.Unlock()
						return
					}
					workers[req.Key] = w
				}
				if w == nil || w.socket == "" {
					mu.Unlock()
					return
				}
				path := w.socket
				mu.Unlock()
				select {
				case <-w.done:
					return
				default:
					json.NewEncoder(c).Encode(path)
				}
			case "retire":
				// A second retire must wait for the same exit, not report
				// success while the original worker is still shutting down.
				if w != nil {
					w.socket = ""
				} else {
					workers[req.Key] = nil
				}
				mu.Unlock()
				if w != nil {
					w.cancel()
					<-w.done
					if !w.clean {
						// A killed worker may have left a CLI in a separate process
						// group. Only a verified container stop resolves that hold.
						return
					}
					mu.Lock()
					workers[req.Key] = nil
					mu.Unlock()
				}
				json.NewEncoder(c).Encode("retired")
			default:
				mu.Unlock()
			}
		})
	}
}

// Each worker gets a private empty cwd and home, fresh native state and a
// listener passed by descriptor, so no other worker can race it for its port.
func startWorker(ctx context.Context, binary string) (*worker, error) {
	home, err := os.MkdirTemp("", "conversation-")
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			os.RemoveAll(home)
		}
	}()
	cwd := filepath.Join(home, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		return nil, err
	}
	socket := filepath.Join(home, "link")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	listener.SetUnlinkOnClose(false)
	defer listener.Close()
	file, err := listener.File()
	if err != nil {
		return nil, err
	}
	defer file.Close()
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, binary, "provider-worker")
	cmd.ExtraFiles = []*os.File{file}
	cmd.Dir = cwd
	cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home, "PI_CODING_AGENT_DIR=" + filepath.Join(home, "pi"), "PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	started = true
	w := &worker{socket: socket, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer cancel()
		_ = cmd.Wait()
		// CommandContext can return ctx.Err even after a graceful exit.
		// The worker exits zero only after joining its native children.
		w.clean = cmd.ProcessState != nil && cmd.ProcessState.Success()
		if err := os.RemoveAll(home); err != nil {
			w.clean = false
		}
	}()
	return w, nil
}

// Link runs as a podman exec process. Its standard streams are the host-opened
// HTTP/2 connection. Neither a workspace nor an engine socket is mounted.
func Link(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	var req request
	switch {
	case len(args) == 1 && args[0] == "probe":
		req.Operation = "probe"
	case len(args) == 2 && (args[0] == "retire" || args[0] == "attach"):
		req = request{args[0], args[1]}
	default:
		return errors.New("invalid provider link request")
	}
	return link(ctx, control, req, in, out)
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
	if req.Operation != "attach" {
		if req.Operation == "probe" && response == "ready" || req.Operation == "retire" && response == "retired" {
			return nil
		}
		return fmt.Errorf("provider %s refused", req.Operation)
	}
	conn, err := dial.DialContext(ctx, "unix", response)
	if err != nil {
		return err
	}
	defer conn.Close()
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
