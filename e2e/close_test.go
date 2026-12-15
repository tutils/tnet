package e2e

import (
	"io"
	"net"
	"testing"
	"time"
)

// closingServer 读到一些数据后立即关闭连接（模拟服务端提前结束请求）
func closingServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 1024)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte("bye"))
				c.Close()
			}(c)
		}
	}()
	return ln.Addr().String()
}

// TestServerCloseDuringUploadClosesLocalConn 验证服务端在本端仍在上传时关闭连接，本地连接也会关闭。
//
// 以前对端关闭流后不再回报窗口，本端写入方永久阻塞在发送窗口上，Pipe 不退出，
// 本地连接与 fd 一直泄漏，积累到 fd 上限后代理端口 accept 失败，而隧道本身仍然正常。
func TestServerCloseDuringUploadClosesLocalConn(t *testing.T) {
	for _, mode := range []tunnelMode{modeNormal, modeReverse} {
		t.Run(mode.String(), func(t *testing.T) {
			env := startEnvWithTarget(t, mode, retryFast, closingServer(t))
			time.Sleep(500 * time.Millisecond)

			c, err := net.Dial("tcp", env.proxyAddr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer c.Close()

			// 持续上传
			go func() {
				buf := make([]byte, 32<<10)
				for {
					if _, err := c.Write(buf); err != nil {
						return
					}
				}
			}()

			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			_, err = io.Copy(io.Discard, c)
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatalf("local conn was not closed after the server closed it")
			}
			t.Logf("local conn closed: %v", err)
		})
	}
}

// streamingServer 持续向客户端写数据，返回一个在服务端连接关闭时关闭的通道
func streamingServer(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	closed := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer close(closed)
		defer c.Close()
		go func() { _, _ = io.Copy(io.Discard, c) }()
		buf := make([]byte, 32<<10)
		for {
			_ = c.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, err := c.Write(buf); err != nil {
				return
			}
		}
	}()
	return ln.Addr().String(), closed
}

// TestClientCloseDuringDownloadClosesServerConn 是上一个测试的反方向：客户端放弃下载后，到服务端的连接也会关闭
func TestClientCloseDuringDownloadClosesServerConn(t *testing.T) {
	for _, mode := range []tunnelMode{modeNormal, modeReverse} {
		t.Run(mode.String(), func(t *testing.T) {
			addr, serverClosed := streamingServer(t)
			env := startEnvWithTarget(t, mode, retryFast, addr)
			time.Sleep(500 * time.Millisecond)

			c, err := net.Dial("tcp", env.proxyAddr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			// 只读一点就放弃下载
			buf := make([]byte, 64<<10)
			if _, err := io.ReadFull(c, buf); err != nil {
				t.Fatalf("read: %v", err)
			}
			c.Close()

			select {
			case <-serverClosed:
			case <-time.After(10 * time.Second):
				t.Fatalf("connection to the server was not closed after the client went away")
			}
		})
	}
}
