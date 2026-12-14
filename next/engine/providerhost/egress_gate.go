package providerhost

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box/egress"
)

// The private gate is SOCK_SEQPACKET. Each connection carries one host:port
// request and either '-' (refusal) or '+' with a connected TCP socket. Only the
// engine dials. Once handed off, the tunnel has no dependency on the gate.
func serveGate(ctx context.Context, l *net.UnixListener, dial egress.Dial) {
	ctx, cancel := context.WithCancel(ctx)
	var pending sync.WaitGroup
	defer l.Close()
	defer pending.Wait()
	defer cancel()
	defer context.AfterFunc(ctx, func() { l.Close() })()
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return
		}
		pending.Go(func() {
			defer c.Close()
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			defer context.AfterFunc(ctx, func() { c.Close() })()
			var request [512]byte // a DNS name plus port
			n, _, flags, _, err := c.ReadMsgUnix(request[:], nil)
			if err != nil {
				return
			}
			address := string(request[:n])
			host, port, err := net.SplitHostPort(address)
			if flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 || err != nil || host == "" || port != "443" {
				_, _ = c.Write([]byte{'-'})
				return
			}
			// The helper can reach its deadline while the engine is dialing.
			// Its close (or any second request) cancels that dial.
			pending.Go(func() {
				var extra [1]byte
				_, _ = c.Read(extra[:])
				cancel()
			})
			upstream, err := dial(ctx, "tcp", address)
			if err != nil {
				if errors.Is(err, egress.ErrRefused) {
					_, _ = c.Write([]byte{'-'})
				}
				return
			}
			defer upstream.Close()
			tcp, ok := upstream.(*net.TCPConn)
			if !ok || ctx.Err() != nil {
				return
			}
			file, err := tcp.File()
			if err != nil {
				return
			}
			defer file.Close()
			_, _, _ = c.WriteMsgUnix([]byte{'+'}, syscall.UnixRights(int(file.Fd())), nil)
		})
	}
}

// Wait for the next engine to bind during a restart. Once connected, a lost
// reply is ambiguous: never retry the request, including after a refusal.
func gateDial(path string) egress.Dial {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" {
			return nil, egress.ErrRefused
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var d net.Dialer
		for delay := 50 * time.Millisecond; ; delay = min(2*delay, time.Second) {
			c, err := d.DialContext(ctx, "unixpacket", path)
			if err == nil {
				defer c.Close()
				defer context.AfterFunc(ctx, func() { c.Close() })()
				if _, err := c.Write([]byte(address)); err != nil {
					return nil, err
				}
				return receiveGrant(ctx, c.(*net.UnixConn))
			}
			if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
	}
}

func receiveGrant(ctx context.Context, c *net.UnixConn) (net.Conn, error) {
	var reply [1]byte
	oob := make([]byte, syscall.CmsgSpace(4))
	n, size, flags, _, readErr := c.ReadMsgUnix(reply[:], oob)
	// The kernel can install descriptors even on a truncated or malformed
	// reply. Own them before checking status. FileConn duplicates its input.
	messages, err := syscall.ParseSocketControlMessage(oob[:size])
	if err != nil {
		return nil, err
	}
	var files []*os.File
	for _, msg := range messages {
		fds, err := syscall.ParseUnixRights(&msg)
		if err != nil {
			return nil, err
		}
		for _, fd := range fds {
			file := os.NewFile(uintptr(fd), "upstream")
			defer file.Close()
			files = append(files, file)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	if n != 1 || reply[0] != '+' || len(files) != 1 || flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 {
		return nil, egress.ErrRefused
	}
	conn, err := net.FileConn(files[0])
	if err != nil {
		return nil, err
	}
	if _, ok := conn.(*net.TCPConn); !ok || conn.RemoteAddr() == nil {
		conn.Close()
		return nil, egress.ErrRefused
	}
	return conn, nil
}
