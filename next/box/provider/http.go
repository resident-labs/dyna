package provider

import (
	"context"
	"net"
	"net/http"
	"sync"
)

// Both ends speak only HTTP/2 on the host-opened stream. No dial to an
// address named by a request, proxy, fallback, redirect or connection pool.
func protocols() *http.Protocols {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	return p
}

type ClientConnection struct{ *http.ClientConn }

func ClientLink(ctx context.Context, conn net.Conn) (*ClientConnection, error) {
	t := http.Transport{Protocols: protocols(), DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil }}
	c, err := t.NewClientConn(ctx, "http", "dyna:80")
	if err != nil {
		return nil, err
	}
	return &ClientConnection{c}, nil
}

// ServeLink serves this one connection until the link closes. The HTTP server
// needs a Listener, not a network address or a second accepted connection.
func ServeLink(ctx context.Context, conn net.Conn, handler http.Handler) {
	l := &linkListener{Conn: conn, closed: make(chan struct{})}
	receipts := &modelReceipts{next: handler, pending: make(map[string]func())}
	defer receipts.close()
	s := http.Server{Handler: receipts, Protocols: protocols(), BaseContext: func(net.Listener) context.Context { return ctx }}
	_ = s.Serve(l)
}

type linkListener struct {
	net.Conn
	accepted bool
	closed   chan struct{}
	once     sync.Once
}

func (l *linkListener) Addr() net.Addr { return l.LocalAddr() }
func (l *linkListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}
func (l *linkListener) Close() error {
	var err error
	l.once.Do(func() { err = l.Conn.Close(); close(l.closed) })
	return err
}
