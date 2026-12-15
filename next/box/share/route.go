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
	"time"

	"golang.org/x/sys/unix"
)

// Route temporarily fronts an existing share forward. metadata is a private
// hard link to the master's socket, bulk a second SSH forward to the same DAV
// server. Both names belong to this registration and must never be reused.
func Route(ctx context.Context, listen, metadata, bulk string, ready io.Writer) (result error) {
	if !filepath.IsAbs(listen) || !filepath.IsAbs(metadata) || !filepath.IsAbs(bulk) || filepath.Clean(listen) == filepath.Clean(metadata) {
		return errors.New("expected absolute, distinct share socket paths")
	}
	master, err := os.Lstat(metadata)
	if err != nil {
		return err
	}
	data, err := os.Lstat(bulk)
	if err != nil {
		return err
	}
	if master.Mode()&os.ModeSocket == 0 || data.Mode()&os.ModeSocket == 0 || os.SameFile(master, data) {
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
		if info, err := os.Lstat(path); err == nil && os.SameFile(info, ours) {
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
	defer removeOurs(witness)

	// The host takes this same lock before removing a previous forward. An old
	// SSH command arriving or exiting late must never displace its successor.
	swap := func(from string, source, current os.FileInfo) error {
		lock, err := os.OpenFile(listen+".lock", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
			return err
		}
		expected := map[string]os.FileInfo{listen: current, from: source, metadata: master}
		if from == staged {
			expected[bulk], expected[witness] = data, ours
		}
		for path, expected := range expected {
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			if !os.SameFile(info, expected) {
				return errors.New("share forward changed")
			}
		}
		if from == staged && ctx.Err() != nil {
			return ctx.Err()
		}
		return os.Rename(from, listen)
	}
	if err := swap(staged, ours, master); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, swap(metadata, master, ours)) }()

	// A single mount connection can alternate GET, PROPFIND and writes. Select
	// the upstream per request, never from a client-supplied host or URL.
	get := shareProxy(bulk, data, false)
	meta := shareProxy(metadata, master, false)
	// A fresh connection prevents net/http from replaying mutations, even
	// bodyless ones carrying an Idempotency-Key, on a stale idle connection.
	write := shareProxy(metadata, master, true)
	defer get.Transport.(*http.Transport).CloseIdleConnections()
	defer meta.Transport.(*http.Transport).CloseIdleConnections()
	server := &http.Server{ReadHeaderTimeout: 30 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			get.ServeHTTP(w, r)
		case http.MethodHead, http.MethodOptions, "PROPFIND":
			meta.ServeHTTP(w, r)
		default:
			write.ServeHTTP(w, r)
		}
	})}
	if _, err := io.WriteString(ready, "ready\n"); err != nil {
		return err
	}
	defer server.Close()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	err = server.Serve(listener)
	if ctx.Err() != nil && errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func shareProxy(path string, original os.FileInfo, fresh bool) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host = "http", "share"
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.Host = p.In.Host
		},
		Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: fresh, IdleConnTimeout: 90 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			info, err := os.Lstat(path)
			if err != nil {
				return nil, err
			}
			if !os.SameFile(info, original) {
				return nil, errors.New("share socket replaced")
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}},
	}
}
