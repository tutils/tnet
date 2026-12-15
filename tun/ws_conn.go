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
	rerr error // 第一次读取失败的错误，之后的读取都返回它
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
	if len(p) == 0 {
		return 0, nil
	}
	if c.rerr != nil {
		return 0, c.rerr
	}
	for {
		n, err = c.r.Read(p)
		if err == io.EOF {
			// 当前消息读完，和 EOF 一起返回的数据照常交给调用方
			if n > 0 {
				return n, nil
			}
			if err = c.nextMessage(); err != nil {
				// 记住错误：NextReader 失败后不能再调用，c.r 也已不可用
				c.rerr = err
				return 0, err
			}
			continue
		}
		if n == 0 && err == nil {
			// 空读不代表连接结束，继续读
			continue
		}
		return n, err
	}
}

// nextMessage 切换到下一条二进制消息，跳过其他类型的消息
func (c *wsConn) nextMessage() error {
	for {
		typ, r, err := c.conn.NextReader()
		if err != nil {
			return err
		}
		if typ == websocket.BinaryMessage {
			c.r = r
			return nil
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			return err
		}
	}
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
