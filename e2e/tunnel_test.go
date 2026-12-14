package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/tutils/tnet/crypt/xor"
	"github.com/tutils/tnet/endpoint/agent"
	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/endpoint/proxy"
	"github.com/tutils/tnet/tun"
)

const testCryptKey = 816559

// 每个流单方向只缓冲 256KB，方便用少量数据就压到反压路径
const testBufferSize = 256 << 10

// retryFast 是测试用的快速重连策略
var retryFast = common.NewRetryPolicy(20, 50*time.Millisecond, 0)

// 隧道方向：正常模式由 proxy 拨号，反向模式由 agent 拨号
type tunnelMode int

const (
	modeNormal  tunnelMode = iota // proxy --dial--> agent
	modeReverse                   // agent --dial--> proxy
)

func (m tunnelMode) String() string {
	if m == modeReverse {
		return "reverse"
	}
	return "normal"
}

type tunnelEnv struct {
	mode tunnelMode

	proxyCtx    context.Context
	proxyCancel context.CancelFunc
	agentCtx    context.Context
	agentCancel context.CancelFunc

	relay *relay

	proxyAddr string
	proxyTun  string
	agentTun  string
	echoAddr  string

	retry    common.RetryPolicy
	proxyErr chan error
	agentErr chan error
}

func startEnv(t *testing.T, mode tunnelMode, retry common.RetryPolicy) *tunnelEnv {
	t.Helper()
	return startEnvWithTarget(t, mode, retry, echoServer(t))
}

// startEnvWithTarget 与 startEnv 相同，但可以指定被代理的目标服务
func startEnvWithTarget(t *testing.T, mode tunnelMode, retry common.RetryPolicy, target string) *tunnelEnv {
	t.Helper()

	env := &tunnelEnv{
		mode:      mode,
		echoAddr:  target,
		proxyAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		proxyTun:  fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		agentTun:  fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		retry:     retry,
		proxyErr:  make(chan error, 1),
		agentErr:  make(chan error, 1),
	}
	env.proxyCtx, env.proxyCancel = context.WithCancel(context.Background())
	env.agentCtx, env.agentCancel = context.WithCancel(context.Background())

	// 中继始终位于隧道拨号方与监听方之间
	relayTarget := env.agentTun
	if mode == modeReverse {
		relayTarget = env.proxyTun
	}
	r, err := newRelay(relayTarget)
	if err != nil {
		t.Fatalf("new relay: %v", err)
	}
	env.relay = r

	startAgent(t, env)

	var tunOpt proxy.Option
	if mode == modeReverse {
		tunOpt = proxy.WithTunServer(tun.NewServer(
			tun.WithListenAddress(fmt.Sprintf("ws://%s/stream", env.proxyTun)),
		))
	} else {
		tunOpt = proxy.WithTunClient(tun.NewClient(
			tun.WithConnectAddress("ws://" + r.Addr() + "/stream"),
		))
	}

	p := proxy.New(
		tunOpt,
		proxy.WithListenAddress(env.proxyAddr),
		proxy.WithConnectAddress(env.echoAddr),
		proxy.WithTunCrypt(xor.NewCrypt(testCryptKey)),
		proxy.WithBufferSize(testBufferSize),
		proxy.WithRetryPolicy(retry),
	)
	go func() { env.proxyErr <- p.Serve(env.proxyCtx) }()

	t.Cleanup(func() {
		env.proxyCancel()
		env.agentCancel()
		env.relay.Close()
	})
	return env
}

func startAgent(t *testing.T, env *tunnelEnv) {
	t.Helper()

	var tunOpt agent.Option
	if env.mode == modeReverse {
		tunOpt = agent.WithTunClient(tun.NewClient(
			tun.WithConnectAddress("ws://" + env.relay.Addr() + "/stream"),
		))
	} else {
		tunOpt = agent.WithTunServer(tun.NewServer(
			tun.WithListenAddress(fmt.Sprintf("ws://%s/stream", env.agentTun)),
		))
	}

	a := agent.New(
		tunOpt,
		agent.WithTunCrypt(xor.NewCrypt(testCryptKey)),
		agent.WithBufferSize(testBufferSize),
		agent.WithRetryPolicy(env.retry),
	)
	ctx := env.agentCtx
	go func() { env.agentErr <- a.Serve(ctx) }()
}

// TestTunnelResumeKeepsStream 验证隧道断线重连后本地连接不中断、数据不丢不重
func TestTunnelResumeKeepsStream(t *testing.T) {
	for _, mode := range []tunnelMode{modeNormal, modeReverse} {
		t.Run(mode.String(), func(t *testing.T) {
			env := startEnv(t, mode, common.NewRetryPolicy(20, 50*time.Millisecond, 0))
			waitForEcho(t, env.proxyAddr, 15*time.Second)

			conn, err := net.Dial("tcp", env.proxyAddr)
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer conn.Close()

			const total = 2 << 20
			const chunk = 16 << 10

			readErr := make(chan error, 1)
			go func() {
				buf := make([]byte, chunk)
				want := make([]byte, chunk)
				for off := 0; off < total; off += chunk {
					n := chunk
					if total-off < n {
						n = total - off
					}
					if _, err := io.ReadFull(conn, buf[:n]); err != nil {
						readErr <- fmt.Errorf("read from proxy at %d: %w", off, err)
						return
					}
					fillPattern(want[:n], off)
					if !bytes.Equal(buf[:n], want[:n]) {
						readErr <- fmt.Errorf("data mismatch at offset %d", off)
						return
					}
				}
				readErr <- nil
			}()

			buf := make([]byte, chunk)
			var cut1, cut2 bool
			for off := 0; off < total; off += chunk {
				n := chunk
				if total-off < n {
					n = total - off
				}
				fillPattern(buf[:n], off)
				if _, err := conn.Write(buf[:n]); err != nil {
					t.Fatalf("write to proxy at %d: %v", off, err)
				}
				// 在传输过程中切断隧道，验证断线期间的数据被缓冲并在重连后补齐
				if !cut1 && off >= total/4 {
					cut1 = true
					env.relay.Cut()
				}
				if !cut2 && off >= total*3/4 {
					cut2 = true
					env.relay.Cut()
				}
			}

			if err := <-readErr; err != nil {
				t.Fatal(err)
			}

			// 同一条本地连接必须仍然可用
			if _, err := conn.Write([]byte("ping")); err != nil {
				t.Fatalf("write after resume: %v", err)
			}
			got := make([]byte, 4)
			if _, err := io.ReadFull(conn, got); err != nil {
				t.Fatalf("read after resume: %v", err)
			}
			if string(got) != "ping" {
				t.Fatalf("unexpected echo after resume: %q", got)
			}
		})
	}
}

// TestTunnelRetriesExhaustedClosesLocalConn 验证连续重连失败超限后两侧连接被断开
func TestTunnelRetriesExhaustedClosesLocalConn(t *testing.T) {
	env := startEnv(t, modeNormal, common.RetryPolicy{
		Retries:     2,
		Interval:    50 * time.Millisecond,
		MaxInterval: 100 * time.Millisecond,
	})
	waitForEcho(t, env.proxyAddr, 15*time.Second)

	conn, err := net.Dial("tcp", env.proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read: %v", err)
	}

	// 链路不可达，重连必然失败
	env.relay.Down(true)
	env.relay.Cut()

	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	buf := make([]byte, 64)
	for {
		if _, err := conn.Read(buf); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatalf("local connection was not closed after retries exhausted")
			}
			break
		}
	}

	select {
	case err := <-env.proxyErr:
		if !errors.Is(err, common.ErrRetriesExhausted) {
			t.Fatalf("proxy Serve returned %v, want ErrRetriesExhausted", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("proxy did not give up after retries exhausted")
	}

	// 监听方不再因为某一个对端放弃而整体退出：它还要服务其他对端
	select {
	case err := <-env.agentErr:
		t.Fatalf("agent exited after a peer gave up: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
}

// TestTunnelPeerRestartDiscardsStreams 验证 agent 重启后 proxy 丢弃旧流并恢复服务
func TestTunnelPeerRestartDiscardsStreams(t *testing.T) {
	env := startEnv(t, modeNormal, common.NewRetryPolicy(20, 50*time.Millisecond, 0))
	waitForEcho(t, env.proxyAddr, 15*time.Second)

	conn, err := net.Dial("tcp", env.proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read: %v", err)
	}

	// 重启 agent：会话 ID 变化，proxy 侧的旧流应被丢弃
	env.agentCancel()
	if err := <-env.agentErr; err == nil {
		t.Fatalf("agent Serve returned nil, want context error")
	}

	env.agentCtx, env.agentCancel = context.WithCancel(context.Background())
	startAgent(t, env)

	// 旧连接应被关闭
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	buf := make([]byte, 64)
	for {
		if _, err := conn.Read(buf); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatalf("old local connection was not closed after peer restart")
			}
			break
		}
	}

	// 新连接应能正常使用
	waitForEcho(t, env.proxyAddr, 20*time.Second)
}
