package e2e

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/tutils/tnet/endpoint/common"
)

// TestTunnelRecoversFromStuckStream 验证某条流的下行缓冲被堵满（本地客户端不读数据）时，
// 隧道断开后仍然能恢复服务，而不是永久卡死。
//
// 这类场景是实际故障的复现：隧道方向的数据堆积在某条流的缓冲里，
// 如果处理帧的协程因此阻塞，就再也读不到隧道数据、发不出确认，
// 也就无法发现连接已断并重连。
func TestTunnelRecoversFromStuckStream(t *testing.T) {
	for _, mode := range []tunnelMode{modeNormal, modeReverse} {
		t.Run(mode.String(), func(t *testing.T) {
			env := startEnv(t, mode, retryFast)
			waitForEcho(t, env.proxyAddr, 15*time.Second)

			// 客户端只写不读：回显数据会塞满 proxy 侧该流的下行缓冲
			stuck, err := net.Dial("tcp", env.proxyAddr)
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer stuck.Close()

			// 写入远超缓冲上限的数据，让回程堆积
			go func() {
				buf := make([]byte, 32<<10)
				deadline := time.Now().Add(20 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := stuck.Write(buf); err != nil {
						return
					}
				}
			}()

			// 等下行缓冲堆满
			time.Sleep(3 * time.Second)

			// 此时切断隧道
			env.relay.Cut()

			// 必须能在有限时间内恢复：新连接仍可正常回显
			waitForEcho(t, env.proxyAddr, 40*time.Second)
		})
	}
}

// blackHoleServer 接受连接但从不读取，让隧道在该流的下行堆积到窗口上限。
// 返回地址与已接受连接数的查询函数。
func blackHoleServer(t *testing.T) (string, func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var (
		mu    sync.Mutex
		count int
		held  []net.Conn
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			count++
			held = append(held, c) // 攥着不放，也不读
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		mu.Unlock()
	})
	return ln.Addr().String(), func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

// TestTunnelRecoversWhenListenerStreamIsStuck 验证卡住的是监听端（agent 侧）时同样能恢复。
//
// 目标服务不读数据，agent 把隧道方向的数据往本地连接搬时会被堵住；
// 如果这会把 agent 的隧道读协程卡死，它就再也无法接受新连接，线上表现为
// 「拨号方一直 bad handshake / i/o timeout，而监听方没有任何日志」。
func TestTunnelRecoversWhenListenerStreamIsStuck(t *testing.T) {
	for _, mode := range []tunnelMode{modeNormal, modeReverse} {
		t.Run(mode.String(), func(t *testing.T) {
			target, accepted := blackHoleServer(t)
			env := startEnvWithTarget(t, mode, common.NewRetryPolicy(20, 50*time.Millisecond, 0), target)

			waitForListener(t, env.proxyAddr, 15*time.Second)

			// 客户端持续写入，让 agent 侧该流的下行缓冲涨到窗口上限
			stuck, err := net.Dial("tcp", env.proxyAddr)
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer stuck.Close()
			go func() {
				buf := make([]byte, 32<<10)
				deadline := time.Now().Add(20 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := stuck.Write(buf); err != nil {
						return
					}
				}
			}()

			time.Sleep(3 * time.Second)
			env.relay.Cut()

			// 隧道必须重新建立：开一条新的本地连接，黑洞服务应该再收到一次连接
			// （说明会话恢复了，agent 又能收到并处理 CmdConnect）。
			deadline := time.Now().Add(40 * time.Second)
			for {
				before := accepted()
				if c, err := net.DialTimeout("tcp", env.proxyAddr, time.Second); err == nil {
					_ = c.Close()
					waitUntil := time.Now().Add(3 * time.Second)
					for time.Now().Before(waitUntil) {
						if accepted() > before {
							return
						}
						time.Sleep(50 * time.Millisecond)
					}
				}
				if time.Now().After(deadline) {
					t.Fatalf("tunnel did not recover when the listener stream was stuck")
				}
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
}
