package tun

import (
	"bytes"
	"io"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// readTimeout is the read deadline refreshed by data and pong
	readTimeout = time.Second * 15
	// pingPeriod is the ping interval
	pingPeriod = time.Second * 10
	// writeTimeout is the deadline of control frames
	writeTimeout = time.Second * 5
	// dataWriteTimeout bounds a blocked data write so that a dead link
	// cannot hold the session writer forever
	dataWriteTimeout = time.Second * 30
)

var eofReader = bytes.NewReader(nil)

// wsConn wraps a websocket connection as tun.Conn.
// It keeps the ping/pong and read deadline logic of the tunnel.
type wsConn struct {
	conn *websocket.Conn
	r    io.Reader
	done chan struct{}
	once sync.Once
}

var _ Conn = &wsConn{}

func newWsConn(conn *websocket.Conn) *wsConn {
	c := &wsConn{
		conn: conn,
		r:    eofReader,
		done: make(chan struct{}),
	}
	go c.pingLoop()
	return c
}

func (c *wsConn) Read(p []byte) (n int, err error) {
	defer func() {
		if n > 0 {
			c.updateReadDeadline()
		}
	}()
	n, err = c.r.Read(p)
	if err == io.EOF {
		for {
			var typ int
			typ, c.r, err = c.conn.NextReader()
			if err != nil {
				return 0, err
			}
			if typ == websocket.BinaryMessage {
				return c.r.Read(p)
			}
			if _, err := io.Copy(io.Discard, c.r); err != nil {
				return 0, err
			}
		}
	}
	return n, err
}

func (c *wsConn) Write(p []byte) (n int, err error) {
	c.conn.SetWriteDeadline(time.Now().Add(dataWriteTimeout))
	if err := c.conn.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
	return nil
}

func (c *wsConn) updateReadDeadline() {
	_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout))
}

func (c *wsConn) pingLoop() {
	c.updateReadDeadline()
	c.conn.SetPongHandler(func(string) error {
		c.updateReadDeadline()
		return nil
	})

	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_ = c.conn.WriteControl(websocket.PingMessage, []byte{}, time.Now().Add(writeTimeout))
		case <-c.done:
			return
		}
	}
}
