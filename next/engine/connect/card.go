// Package connect implements the machine side of the Connect relay protocol.
package connect

import (
	"net"
	"net/http"
	"time"
)

// CardListener reserves the separate loopback origin required by the relay.
// It never serves app content.
func CardListener() (net.Listener, *http.Server, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	return listener, &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: 10 * time.Second}, nil
}
