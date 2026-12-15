package share

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Route temporarily fronts an existing share forward. metadata is a private
// hard link to the master's socket, bulk a second SSH forward to the same DAV
// server. The host owns metadata for the life of the master and bulk for this launch.
func Route(ctx context.Context, listen, metadata, bulk string, ready io.Writer) error {
	listen, metadata, bulk = filepath.Clean(listen), filepath.Clean(metadata), filepath.Clean(bulk)
	if !filepath.IsAbs(listen) || !filepath.IsAbs(metadata) || !filepath.IsAbs(bulk) || listen == metadata || listen == bulk {
		return errors.New("expected absolute, distinct share socket paths")
	}
	master, err := privateSocket(metadata)
	if err != nil {
		return err
	}
	data, err := privateSocket(bulk)
	if err != nil {
		return err
	}
	if os.SameFile(master, data) {
		return errors.New("expected two distinct share sockets")
	}

	// Keep the temporary name no longer than share.sock (Unix path limit).
	staged := filepath.Join(filepath.Dir(listen), ".r"+rand.Text()[:8])
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: staged, Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	defer listener.Close()
	ours, err := os.Lstat(staged)
	if err != nil {
		return err
	}
	removeOurs := func(path string) {
		if sameSocket(path, ours) {
			os.Remove(path)
		}
	}
	defer removeOurs(staged)
	if err := os.Chmod(staged, 0600); err != nil {
		return err
	}

	// The host can still prove ownership and restore the master after SIGKILL.
	witness := bulk + ".route"
	if err := os.Link(staged, witness); err != nil {
		return err
	}
	defer func() {
		if !sameSocket(listen, ours) {
			removeOurs(witness)
		}
	}()

	// The host takes this same lock before removing a previous forward. An old
	// SSH command arriving or exiting late must never displace its successor.
	swap := func(install bool) error {
		lock, err := os.OpenFile(listen+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			return err
		}
		if !install && !sameSocket(listen, ours) {
			return nil
		}
		if !sameSocket(metadata, master) {
			return errors.New("share master changed")
		}
		if install {
			if !sameSocket(listen, master) || !sameSocket(staged, ours) || !sameSocket(bulk, data) || !sameSocket(witness, ours) {
				return errors.New("share forward changed")
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		} else {
			// Leave the private master link available to in-flight writes and a successor.
			if err := os.Link(metadata, staged); err != nil {
				return err
			}
			defer func() {
				if sameSocket(staged, master) {
					os.Remove(staged)
				}
			}()
		}
		return os.Rename(staged, listen)
	}

	// A single mount connection can alternate GET, PROPFIND and writes. Select
	// the upstream per request, never from a client-supplied host or URL.
	ctx, retire := context.WithCancel(ctx)
	defer retire()
	retired := make(chan struct{})
	get := shareProxy(func(ctx context.Context) (net.Conn, error) { return dialPinned(ctx, bulk, data) }, false)
	// A failed dial sent no bytes. Restore the ordinary forward and give
	// this request the same reconnect window as a mount dialing it directly.
	// Never replay a request after sending it, even if no response arrived.
	dialMaster := func(dialCtx context.Context) (net.Conn, error) {
		conn, err := dialPinned(dialCtx, metadata, master)
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
			return conn, err
		}
		retire()
		wait, cancel := context.WithTimeout(dialCtx, holdServer)
		defer cancel()
		select {
		case <-retired:
			return reach(wait, listen, ours)
		case <-wait.Done():
			return nil, wait.Err()
		}
	}
	meta := shareProxy(dialMaster, false)
	// Go considers even a bodyless mutation replayable if it carries an
	// idempotency key. Only these requests need a fresh upstream connection.
	fresh := shareProxy(dialMaster, true)
	defer get.Transport.(*http.Transport).CloseIdleConnections()
	defer meta.Transport.(*http.Transport).CloseIdleConnections()
	server := &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			// The secondary is going away. Don't wait for it during the write drain.
			request, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(ctx, cancel)
			defer stop()
			get.ServeHTTP(w, r.WithContext(request))
		case r.Header["Idempotency-Key"] != nil || r.Header["X-Idempotency-Key"] != nil:
			fresh.ServeHTTP(w, r)
		default:
			meta.ServeHTTP(w, r)
		}
	})}
	if err := swap(true); err != nil {
		return err
	}
	defer server.Close()
	if _, err = io.WriteString(ready, "ready\n"); err == nil {
		done := make(chan error, 1)
		go func() {
			// Serve returns after closing the listener, before Shutdown waits
			// for requests blocked on this notification.
			defer close(retired)
			done <- server.Serve(listener)
		}()
		select {
		case err = <-done:
		case <-ctx.Done():
		}
	}
	// Restore the public path before closing our listener. A PUT already
	// accepted on it can still finish over the independent master.
	rollback := swap(false)
	// The mount's rclone dialer already times out inactivity. A fixed drain
	// deadline would truncate large PUTs that are still making progress.
	return errors.Join(err, rollback, server.Shutdown(context.Background()))
}

func privateSocket(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, errors.New("expected a private SSH forward owned by this user")
	}
	return info, nil
}

func sameSocket(path string, expected os.FileInfo) bool {
	info, err := os.Lstat(path)
	return err == nil && os.SameFile(info, expected)
}

func dialPinned(ctx context.Context, path string, original os.FileInfo) (net.Conn, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, original) {
		return nil, errors.New("share socket replaced")
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}

func shareProxy(dial func(context.Context) (net.Conn, error), fresh bool) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host = "http", "share"
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.Host = p.In.Host
		},
		Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: fresh, IdleConnTimeout: 90 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		}},
	}
}
