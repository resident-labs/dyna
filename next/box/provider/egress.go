package provider

import (
	"context"
	"io"
	"net"
	"sync"
	"time"
)

// EgressDir is the activation's only network mount. The engine can disappear
// and rebind the socket without changing the mounted directory.
const EgressDir = "/run/dyna/provider-egress"
const EgressSocket = "connect"

// One loopback port for the whole container. The CLI speaks HTTP CONNECT;
// this relay never interprets its traffic or chooses a destination.
func relay(ctx context.Context, listener net.Listener, socket string) error {
	ctx, cancel := context.WithCancel(ctx)
	var group sync.WaitGroup
	defer group.Wait()
	defer cancel()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	for {
		client, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		group.Go(func() {
			dial := net.Dialer{Timeout: 5 * time.Second}
			upstream, err := dial.DialContext(ctx, "unix", socket)
			if err != nil {
				client.Close()
				return
			}
			stop := context.AfterFunc(ctx, func() { client.Close(); upstream.Close() })
			defer stop()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = io.Copy(upstream, client)
				_ = upstream.(*net.UnixConn).CloseWrite()
			}()
			_, _ = io.Copy(client, upstream)
			client.Close()
			upstream.Close()
			<-done
		})
	}
}
