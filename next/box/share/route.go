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

// Route serves the mount at listen until ctx ends. Downloads go over bulk, a forward on an SSH connection of its own, and
// everything else over metadata, the forward on the engine's connection. A router that ends leaves listen empty, so that a
// download it cut waits for the next one instead of starting over on the engine's connection.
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
	defer os.Remove(staged)
	ours, err := os.Lstat(staged)
	if err != nil {
		return err
	}
	if err := os.Chmod(staged, 0600); err != nil {
		return err
	}

	// Under this lock the host removes bulk once it has given up on this router, and metadata once a new master takes over. An
	// SSH command that arrives late then finds them gone, and cannot displace its successor.
	locked := func(change func() error) error {
		lock, err := os.OpenFile(listen+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			return err
		}
		return change()
	}
	publish := func() error {
		if !sameSocket(metadata, master) || !sameSocket(bulk, data) {
			return errors.New("share forward changed")
		}
		if _, err := os.Lstat(listen); !errors.Is(err, os.ErrNotExist) && !sameSocket(listen, master) {
			return errors.New("another listener serves the mount")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return os.Rename(staged, listen)
	}
	withdraw := func() error {
		if !sameSocket(listen, ours) {
			return nil
		}
		return os.Remove(listen)
	}

	// A single mount connection can alternate GET, PROPFIND and writes. Select
	// the upstream per request, never from a client-supplied host or URL.
	ctx, retire := context.WithCancel(ctx)
	defer retire()
	retired := make(chan struct{})
	get := shareProxy(func(ctx context.Context) (net.Conn, error) { return dialPinned(ctx, bulk, data) }, false)
	// A failed dial sent no bytes. Make way for the next master's router and
	// give this request the same reconnect window as a mount dialing it.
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
	if err := locked(publish); err != nil {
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
	// Leave the path before closing our listener. A PUT already accepted on
	// it can still finish over the independent master.
	left := locked(withdraw)
	// The mount's rclone dialer already times out inactivity. A fixed drain
	// deadline would truncate large PUTs that are still making progress.
	return errors.Join(err, left, server.Shutdown(context.Background()))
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
