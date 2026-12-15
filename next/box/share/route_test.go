package share

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/resident-labs/dyna/harness/testutil"
)

// Keep paths short even with long subtest names in TMPDIR.
func shareSockets(t *testing.T, handler http.Handler) (listen, metadata, bulk string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "dav-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	listen, metadata, bulk = filepath.Join(dir, "share.sock"), filepath.Join(dir, "meta"), filepath.Join(dir, "bulk")
	for _, path := range []string{listen, bulk} {
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		l.SetUnlinkOnClose(false)
		type connKey struct{}
		server := &http.Server{ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, fmt.Sprintf("%p", c))
		}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Forward", filepath.Base(path))
			w.Header().Set("Upstream", r.Context().Value(connKey{}).(string))
			handler.ServeHTTP(w, r)
		})}
		go server.Serve(l)
		t.Cleanup(func() { server.Close() })
	}
	if err := os.Chmod(listen, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bulk, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(listen, metadata); err != nil {
		t.Fatal(err)
	}
	return
}

func startRoute(t *testing.T, listen, metadata, bulk string) func() error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	go func() { err := Route(ctx, listen, metadata, bulk, writer); writer.CloseWithError(err); done <- err }()
	if line, err := bufio.NewReader(reader).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("ready %q: %v", line, err)
	}
	return func() error { cancel(); return <-done }
}

func TestShareRouteKeepAlive(t *testing.T) {
	const target = "/room/shared/a%2Fb%20c%23d?x=1;y=2&z=%2B"
	const destination = "http://localhost/room/shared/other%20name"
	listen, meta, bulk := shareSockets(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.RequestURI != target || r.Host != "localhost:123" || r.Header.Get("Destination") != destination || r.Header.Get("Range") != "bytes=4-9" || r.Header.Get("Depth") != "1" || r.Header.Get("If-Match") != "tag" || r.Header.Get("Accept-Encoding") != "" || string(body) != "dav" {
			t.Errorf("changed request: %+v body=%q err=%v", r, body, err)
		}
		w.Header().Set("ETag", "tag")
		w.WriteHeader(http.StatusPreconditionFailed)
		fmt.Fprint(w, r.Method)
	}))
	old, _ := os.Lstat(listen)
	stop := startRoute(t, listen, meta, bulk)
	if info, err := os.Lstat(listen); err != nil || info.Mode().Perm() != 0600 || !sameSocket(bulk+".route", info) {
		t.Fatalf("listener %v %v", info, err)
	}
	c, err := net.Dial("unix", listen)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(c)
	connections := map[string]string{}
	for _, method := range []string{"PROPFIND", "GET", "MOVE", "PUT", "HEAD", "GET", "DELETE", "COPY", "MKCOL", "PROPPATCH", "LOCK", "UNLOCK", "OPTIONS"} {
		req, err := http.NewRequest(method, "http://localhost:123"+target, strings.NewReader("dav"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Destination", destination)
		req.Header.Set("Range", "bytes=4-9")
		req.Header.Set("Depth", "1")
		req.Header.Set("If-Match", "tag")
		if err := req.Write(c); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(reader, req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		want := "share.sock"
		if method == "GET" {
			want = "bulk"
		}
		if conn := res.Header.Get("Upstream"); conn == "" || connections[want] != "" && connections[want] != conn {
			t.Fatalf("did not pool %s on %s", method, want)
		} else {
			connections[want] = conn
		}
		if err != nil || res.StatusCode != 412 || res.Header.Get("Forward") != want || res.Header.Get("ETag") != "tag" || method != "HEAD" && string(body) != method {
			t.Fatalf("%s: %s %+v %q %v", method, res.Status, res.Header, body, err)
		}
	}
	if err := stop(); err != nil || !sameSocket(listen, old) {
		t.Fatalf("rollback: %v", err)
	}
	if _, err := os.Lstat(bulk + ".route"); !os.IsNotExist(err) {
		t.Fatal("left witness")
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("keepalive survived shutdown: %v", err)
	}
}

func routeClient(t *testing.T, listen string) *http.Client {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", listen)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func TestShareRouteFailure(t *testing.T) {
	var mutations atomic.Int32
	listen, meta, bulk := shareSockets(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			mutations.Add(1)
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(204)
	}))
	stop := startRoute(t, listen, meta, bulk)
	client := routeClient(t, listen)
	check := func(method string, status int) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://localhost/", nil)
		if method == "DELETE" {
			req.Header.Set("Idempotency-Key", "key")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s: %s", method, res.Status)
		}
	}
	check("PROPFIND", 204)
	check("DELETE", 502)
	if mutations.Load() != 1 {
		t.Fatal("lost or replayed DELETE")
	}
	if err := os.Remove(bulk); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(meta, bulk); err != nil {
		t.Fatal(err)
	}
	check("GET", 502)
	check("PROPFIND", 204)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestShareRoutePublication(t *testing.T) {
	for _, mode := range []string{"before", "after", "alias", "ready failure"} {
		t.Run(mode, func(t *testing.T) {
			listen, meta, bulk := shareSockets(t, http.NotFoundHandler())
			original, _ := os.Lstat(listen)
			if mode == "ready failure" {
				r, w := io.Pipe()
				r.Close()
				defer w.Close()
				if err := Route(t.Context(), listen, meta, bulk, w); !errors.Is(err, io.ErrClosedPipe) || !sameSocket(listen, original) {
					t.Fatalf("lost master on failure: %v", err)
				}
				return
			}
			var stop func() error
			if mode == "after" {
				stop = startRoute(t, listen, meta, bulk)
			}
			if err := os.Remove(listen); err != nil {
				t.Fatal(err)
			}
			other := serveEcho(t, listen)
			defer other.Close()
			replacement, _ := os.Lstat(listen)
			if mode == "alias" {
				bulk = listen
			}
			if stop != nil {
				stop()
			} else if err := Route(t.Context(), listen, meta, bulk, io.Discard); err == nil {
				t.Fatal("published over successor")
			}
			if !sameSocket(listen, replacement) {
				t.Fatal("displaced another registration")
			}
		})
	}
}

func TestShareRouteStreamsAndCancels(t *testing.T) {
	ended := make(chan struct{})
	listen, meta, bulk := shareSockets(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(207)
			return
		}
		defer close(ended)
		w.Header().Set("Content-Length", "1048576")
		io.WriteString(w, strings.Repeat("b", 65536))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	stop := startRoute(t, listen, meta, bulk)
	client := routeClient(t, listen)
	get, err := client.Get("http://localhost/file")
	if err != nil {
		t.Fatal(err)
	}
	defer get.Body.Close()
	if _, err := io.ReadFull(get.Body, make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("PROPFIND", "http://localhost/", nil)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 207 || res.Header.Get("Forward") != "share.sock" {
		t.Fatal(res)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream GET survived shutdown")
	}
}

func TestShareRouteRejectsUnsafePrivateSocket(t *testing.T) {
	listen, meta, bulk := shareSockets(t, http.NotFoundHandler())
	original, _ := os.Lstat(listen)
	if err := os.Chmod(bulk, 0640); err != nil {
		t.Fatal(err)
	}
	if err := Route(t.Context(), listen, meta, bulk, io.Discard); err == nil {
		t.Fatal("accepted readable socket")
	}
	if err := os.Chmod(bulk, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(listen, meta); err != nil {
		t.Fatal(err)
	}
	if err := Route(t.Context(), listen, meta, bulk, io.Discard); err == nil {
		t.Fatal("accepted link")
	}
	if !sameSocket(listen, original) {
		t.Fatal("lost original listener")
	}
}

func TestShareRouteDrainsPutAfterRollback(t *testing.T) {
	started := make(chan struct{})
	listen, meta, bulk := shareSockets(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 5)
		if _, err := io.ReadFull(r.Body, b); err != nil || string(b) != "first" {
			t.Errorf("first chunk: %s, %v", b, err)
			return
		}
		close(started)
		rest, err := io.ReadAll(r.Body)
		if err != nil || string(rest) != "second" {
			t.Errorf("interrupted upload: %q %v", rest, err)
			return
		}
		w.WriteHeader(201)
	}))
	original, _ := os.Lstat(listen)
	stop := startRoute(t, listen, meta, bulk)
	c, err := net.Dial("unix", listen)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, "PUT /file HTTP/1.1\r\nHost: localhost\r\nContent-Length: 11\r\n\r\nfirst")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("buffered PUT")
	}
	done := make(chan error, 1)
	go func() { done <- stop() }()
	testutil.Eventually(t, 3*time.Second, "public path restored during PUT", func() bool { return sameSocket(listen, original) })
	if !sameSocket(meta, original) {
		t.Fatal("lost metadata anchor")
	}
	fmt.Fprint(c, "second")
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("PUT failed: %s", res.Status)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestShareRouteWaitsForMasterBeforeSendingPut(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%t", missing), func(t *testing.T) {
			listen, meta, bulk := shareSockets(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("sent to old or bulk forward") }))
			// Stand in for a master lost after its metadata link was published.
			for _, name := range []string{listen, meta} {
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			}
			master, err := net.ListenUnix("unix", &net.UnixAddr{Name: listen, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			master.SetUnlinkOnClose(false)
			defer master.Close()
			if err := os.Chmod(listen, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(listen, meta); err != nil {
				t.Fatal(err)
			}
			stop := startRoute(t, listen, meta, bulk)
			c, err := net.Dial("unix", listen)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(5 * time.Second))
			master.Close()
			if missing {
				if err := os.Remove(meta); err != nil {
					t.Fatal(err)
				}
			}
			fmt.Fprint(c, "PUT /room/shared/a HTTP/1.1\r\nHost: localhost\r\nContent-Length: 6\r\n\r\nupload")
			testutil.Eventually(t, 2*time.Second, "retired router", func() bool {
				probe, err := net.Dial("unix", listen)
				if err != nil {
					return errors.Is(err, syscall.ECONNREFUSED)
				}
				probe.Close()
				return false
			})
			// Even EOF on the secondary may not cancel this accepted upload.
			done := make(chan error, 1)
			go func() { done <- stop() }()
			if err := os.Remove(listen); err != nil {
				t.Fatal(err)
			}
			var writes atomic.Int32
			replacement, err := net.Listen("unix", listen)
			if err != nil {
				t.Fatal(err)
			}
			defer replacement.Close()
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "PUT" || r.URL.Path != "/room/shared/a" || string(body) != "upload" {
					t.Errorf("changed request: %s %s %q %v", r.Method, r.URL.Path, body, err)
				}
				writes.Add(1)
				w.WriteHeader(201)
			})}
			defer server.Close()
			go server.Serve(replacement)
			res, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 201 || writes.Load() != 1 {
				t.Fatalf("response %d, writes %d", res.StatusCode, writes.Load())
			}
			if err := <-done; err != nil && !missing {
				t.Fatal(err)
			}
		})
	}
}

func TestShareRouteRefusesReplacedMetadata(t *testing.T) {
	listen, meta, bulk := shareSockets(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("redirected mutation") }))
	stop := startRoute(t, listen, meta, bulk)
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(bulk, meta); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("PUT", "http://localhost/a", strings.NewReader("data"))
	res, err := routeClient(t, listen).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 502 {
		t.Fatalf("status %d", res.StatusCode)
	}
	if err := stop(); err == nil {
		t.Fatal("restored a different metadata inode")
	}
}

func TestReachNeverCallsOwnListener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "self")
	serveEcho(t, path)
	self, _ := os.Lstat(path)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := reach(ctx, path, self); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("self dial: %v", err)
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := reach(canceled, path, self); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
