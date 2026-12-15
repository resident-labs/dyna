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
			if !sameSocket(listen, ours) {
				return nil
			}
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
	get := shareProxy(bulk, data, false)
	meta := shareProxy(metadata, master, false)
	// Go considers even a bodyless mutation replayable if it carries an
	// idempotency key. Only these requests need a fresh upstream connection.
	fresh := shareProxy(metadata, master, true)
	defer get.Transport.(*http.Transport).CloseIdleConnections()
	defer meta.Transport.(*http.Transport).CloseIdleConnections()
	server := &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case ctx.Err() != nil:
			// A keepalive can race rollback while the host holds the swap lock.
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusServiceUnavailable)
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
		go func() { done <- server.Serve(listener) }()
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

func shareProxy(path string, original os.FileInfo, fresh bool) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host = "http", "share"
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.Host = p.In.Host
		},
		Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: fresh, IdleConnTimeout: 90 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if !sameSocket(path, original) {
				return nil, errors.New("share socket replaced")
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}},
	}
}
