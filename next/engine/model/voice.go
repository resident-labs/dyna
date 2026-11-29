package model

import (
	"context"
	"github.com/coder/websocket"
	"github.com/resident-labs/dyna/engine/voice"
	"time"
)

func (p *Proxy) DialRealtime(ctx context.Context, eligibleIDs []string, zone *time.Location) (*websocket.Conn, error) {
	return voice.DialProxy(ctx, p.Socket, p.clientKey, eligibleIDs, zone)
}
