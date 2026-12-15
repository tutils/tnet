package tcp

import (
	"net"
	"testing"
	"time"
)

// TestAbortPendingReadIsSticky 验证 AbortPendingRead 之后的读取都会立刻返回。
//
// 以前只有恰好阻塞在 Read 里才会被打断；调用时若正处在两次读取之间
// （例如 Pipe 正把上一段数据写进隧道），下一次 Read 仍会一直阻塞，
// 只要本地客户端不发数据也不断开，这条连接就永远不会关闭。
func TestAbortPendingReadIsSticky(t *testing.T) {
	cases := []struct {
		name string
		// abortDuringRead 为 true 时在 Read 阻塞期间调用，否则在 Read 之前调用
		abortDuringRead bool
	}{
		{"before read", false},
		{"during read", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			local, peer := net.Pipe()
			defer local.Close()
			defer peer.Close()

			c := &conn{rwc: local, cancelCtx: func() {}}
			c.r = &connReader{conn: c}
			c.r.setInfiniteReadLimit()

			if !tc.abortDuringRead {
				c.AbortPendingRead()
			}
			done := make(chan error, 1)
			go func() {
				_, err := c.r.Read(make([]byte, 16))
				done <- err
			}()
			if tc.abortDuringRead {
				time.Sleep(50 * time.Millisecond)
				c.AbortPendingRead()
			}

			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("read returned nil error after abort")
				}
			case <-time.After(time.Second):
				t.Fatalf("read still blocked after AbortPendingRead")
			}

			// 之后的读取同样不再阻塞
			go func() {
				_, err := c.r.Read(make([]byte, 16))
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("read after abort returned nil error")
				}
			case <-time.After(time.Second):
				t.Fatalf("read after abort blocked")
			}
		})
	}
}
