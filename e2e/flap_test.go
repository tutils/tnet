package e2e

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/tutils/tnet/endpoint/common"
)

// TestTunnelSurvivesRapidCuts 验证链路反复快速抖动时不会把重连次数耗尽。
//
// 线上出现过的坏情况：拨号方还没完全断开时监听方又收到新连接，
// 排队中的旧连接在握手阶段读超时，被当成一次失败计入重连次数，
// 两侧计数各自跑偏，最后同时放弃并反复重建会话。
func TestTunnelSurvivesRapidCuts(t *testing.T) {
	for _, mode := range []tunnelMode{modeNormal, modeReverse} {
		t.Run(mode.String(), func(t *testing.T) {
			// 只给 6 次重连预算：一旦抖动被误计成失败就会耗尽
			env := startEnv(t, mode, common.NewRetryPolicy(6, 50*time.Millisecond, 0))
			waitForEcho(t, env.proxyAddr, 15*time.Second)

			conn, err := net.Dial("tcp", env.proxyAddr)
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer conn.Close()

			// 每条连接先发一次心跳，确认可用
			ping := func() error {
				if _, err := conn.Write([]byte("ping")); err != nil {
					return err
				}
				got := make([]byte, 4)
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				_, err := io.ReadFull(conn, got)
				return err
			}
			if err := ping(); err != nil {
				t.Fatalf("initial ping: %v", err)
			}

			// 连续 5 次切断，间隔很短，模拟链路抖动
			for i := 0; i < 5; i++ {
				env.relay.Cut()
				time.Sleep(80 * time.Millisecond)
				env.relay.Cut()
				time.Sleep(120 * time.Millisecond)
			}

			// 抖动结束后连接必须仍然可用（同一条本地连接）
			deadline := time.Now().Add(30 * time.Second)
			for {
				err := ping()
				if err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("connection did not recover after rapid cuts: %v", err)
				}
				time.Sleep(100 * time.Millisecond)
			}

			// 且没有因为重连失败次数耗尽而重建会话（重建会丢弃全部流）
			select {
			case err := <-env.proxyErr:
				t.Fatalf("proxy gave up after rapid cuts: %v", err)
			default:
			}
			select {
			case err := <-env.agentErr:
				t.Fatalf("agent gave up after rapid cuts: %v", err)
			default:
			}
		})
	}
}
