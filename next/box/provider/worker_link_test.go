package provider

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func TestCurrentLinkWakesReaderOnlyOnNewTransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	socket := filepath.Join(t.TempDir(), "w")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	opened := make(chan int, 2)
	go func() {
		done <- (&lifecycle{listener: listener}).serve(ctx, func(ctx context.Context, client *http.Client) error {
			for want := range 2 {
				link, next := client.Transport.(*transport).CurrentLink()
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://dyna/channel", nil)
				resp, err := link.RoundTrip(req)
				if err != nil {
					return err
				}
				resp.Body.Close()
				if resp.StatusCode != 200+want {
					return errors.New("reader opened on wrong link")
				}
				opened <- want
				if want == 0 {
					select {
					case <-next:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			return nil
		})
	}()
	for n := range 2 {
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		go ServeLink(ctx, conn, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200 + n) }))
		select {
		case <-opened:
		case err := <-done:
			if err != nil || n == 0 {
				t.Fatal(err)
			}
			return
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		conn.Close()
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
