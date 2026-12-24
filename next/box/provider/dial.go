package provider

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// Dial connects the engine to a socket in a runtime's container. root is that container's file system as the host sees it, the
// root of its first process. A symlink in there could lead to another conversation's socket, so none is followed.
func Dial(ctx context.Context, root, path string) (net.Conn, error) {
	dir, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	socket, err := unix.Openat2(dir, path, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil, err
	}
	defer unix.Close(socket)
	return new(net.Dialer).DialContext(ctx, "unix", "/proc/self/fd/"+strconv.Itoa(socket))
}

// Ask sends the manager one request and closes the connection. The answer is a boot ID, Retired, one of the refusals or the path
// of the worker's socket. After an error the manager may still have acted on the request.
func Ask(ctx context.Context, manager net.Conn, operation, key, boot string) (answer string, err error) {
	defer manager.Close()
	stop := context.AfterFunc(ctx, func() { manager.Close() })
	defer stop()
	manager.SetDeadline(time.Now().Add(30 * time.Second))
	if err := json.NewEncoder(manager).Encode(request{operation, key, boot}); err != nil {
		return "", err
	}
	// Workers can replace the manager's socket, so what answers may never stop.
	err = json.NewDecoder(io.LimitReader(manager, 4<<10)).Decode(&answer)
	return answer, err
}

// Probe returns the boot ID of the runtime at root. It waits for one that is still starting, but not for one that has exited.
func Probe(ctx context.Context, root string) (boot string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		manager, err := Dial(ctx, root, Control)
		if err == nil {
			return Ask(ctx, manager, "probe", "", "")
		}
		if _, gone := os.Stat(root); gone != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(50 * time.Millisecond):
		}
	}
}
