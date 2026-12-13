package tun

import (
	"context"
	"time"

	"github.com/gorilla/websocket"
)

var _ Client = &wsClient{}

type wsClient struct {
	opts ClientOptions
}

// dialTimeout 限制单次拨号的耗时，避免重连流程被卡死
const dialTimeout = 10 * time.Second

func (c *wsClient) Dial(ctx context.Context) (Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	conn, _, err := websocket.DefaultDialer.DialContext(dialCtx, c.opts.addr, nil)
	if err != nil {
		return nil, err
	}
	return newWsConn(conn), nil
}

func newWsClient(opts ...ClientOption) Client {
	opt := newClientOptions(opts...)

	c := &wsClient{
		opts: *opt,
	}
	return c
}
