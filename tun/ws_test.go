package tun

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gorilla/websocket"
)

// wsPair 建立一对 websocket 连接，send 在服务端依次发送消息后关闭连接
func wsPair(t *testing.T, send func(c *websocket.Conn)) *wsConn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		send(c)
		_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		_ = c.Close()
	}))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c := newWsConn(conn)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestWsConnReadEdgeCases 验证读取跳过空消息与非二进制消息，且出错后反复读取不会 panic
func TestWsConnReadEdgeCases(t *testing.T) {
	c := wsPair(t, func(s *websocket.Conn) {
		_ = s.WriteMessage(websocket.BinaryMessage, nil) // 空消息不是连接结束
		_ = s.WriteMessage(websocket.TextMessage, []byte("ignored"))
		_ = s.WriteMessage(websocket.BinaryMessage, []byte("hello"))
	})

	got, err := io.ReadAll(io.LimitReader(c, 5))
	if err != nil || string(got) != "hello" {
		t.Fatalf("read = %q, %v; want \"hello\"", got, err)
	}

	buf := make([]byte, 16)
	_, err1 := c.Read(buf)
	if err1 == nil {
		t.Fatalf("read after close returned nil error")
	}
	// 以前失败后内部 reader 被置为 nil，再读一次就 panic
	_, err2 := c.Read(buf)
	if err2 == nil {
		t.Fatalf("second read after close returned nil error")
	}
}

// TestWsConnReadKeepsDataWithEOF 验证与 EOF 一起返回的数据不会被丢弃
func TestWsConnReadKeepsDataWithEOF(t *testing.T) {
	c := wsPair(t, func(s *websocket.Conn) {
		_ = s.WriteMessage(websocket.BinaryMessage, []byte("def"))
	})
	// 模拟一个在最后一次读取时同时返回数据与 EOF 的消息
	c.r = iotest.DataErrReader(strings.NewReader("abc"))

	got, err := io.ReadAll(io.LimitReader(c, 6))
	if err != nil || string(got) != "abcdef" {
		t.Fatalf("read = %q, %v; want \"abcdef\"", got, err)
	}
}

// TestWsServerDropsSilentConns 验证连上隧道端口却不发请求的连接会被服务端关闭
func TestWsServerDropsSilentConns(t *testing.T) {
	old := wsReadHeaderTimeout
	wsReadHeaderTimeout = 200 * time.Millisecond
	defer func() { wsReadHeaderTimeout = old }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := NewServer(WithListenAddress("ws://" + addr + "/stream"))
	go func() { _ = srv.ListenAndServe(ctx, HandlerFunc(func(context.Context, Conn) {})) }()

	var c net.Conn
	for i := 0; i < 50; i++ {
		if c, err = net.Dial("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err = c.Read(make([]byte, 1))
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("silent connection was not closed by the server")
	}
}
