package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/tutils/tnet/crypt/xor"
	"github.com/tutils/tnet/endpoint/agent"
	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/endpoint/proxy"
	"github.com/tutils/tnet/tun"
)

// TestAgentServesMultipleProxies 验证一个 agent 同时被多个 proxy 连接时各自独立工作。
//
// 每个 proxy 有各自的会话 ID、各自的流编号与接收窗口，也各自带自己的
// --connect 目标地址；它们之间不能互相顶掉对方的隧道。
func TestAgentServesMultipleProxies(t *testing.T) {
	const proxies = 3

	agentAddr := freePortAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// agent 只启动一次
	a := agent.New(
		agent.WithTunServer(tun.NewServer(tun.WithListenAddress("ws://"+agentAddr+"/stream"))),
		agent.WithTunCrypt(xor.NewCrypt(testCryptKey)),
		agent.WithBufferSize(testBufferSize),
		agent.WithRetryPolicy(retryFast),
	)
	agentErr := make(chan error, 1)
	go func() { agentErr <- a.Serve(ctx) }()

	// 每个 proxy 使用各自的目标服务与本地监听
	targets := make([]string, proxies)
	listeners := make([]string, proxies)
	proxyErrs := make([]chan error, proxies)
	relays := make([]*relay, proxies)

	for i := 0; i < proxies; i++ {
		targets[i] = echoServer(t)
		listeners[i] = freePortAddr(t)

		// 每个 proxy 前面放一个可切断的中继，用于验证互不影响
		r, err := newRelay(agentAddr)
		if err != nil {
			t.Fatalf("new relay: %v", err)
		}
		relays[i] = r
		t.Cleanup(r.Close)

		p := proxy.New(
			proxy.WithTunClient(tun.NewClient(tun.WithConnectAddress("ws://"+r.Addr()+"/stream"))),
			proxy.WithListenAddress(listeners[i]),
			proxy.WithConnectAddress(targets[i]),
			proxy.WithTunCrypt(xor.NewCrypt(testCryptKey)),
			proxy.WithBufferSize(testBufferSize),
			proxy.WithRetryPolicy(retryFast),
		)
		proxyErrs[i] = make(chan error, 1)
		go func(i int, p *proxy.Proxy) { proxyErrs[i] <- p.Serve(ctx) }(i, p)
	}

	// 全部 proxy 都应可用
	for i := 0; i < proxies; i++ {
		waitForEcho(t, listeners[i], 20*time.Second)
	}

	// 并发跑数据，确认彼此不干扰
	var wg sync.WaitGroup
	errCh := make(chan error, proxies)
	for i := 0; i < proxies; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			conn, err := net.Dial("tcp", listeners[i])
			if err != nil {
				errCh <- err
				return
			}
			defer conn.Close()

			const total = 256 << 10
			const chunk = 8 << 10
			buf := make([]byte, chunk)
			want := make([]byte, chunk)
			for off := 0; off < total; off += chunk {
				n := chunk
				if total-off < n {
					n = total - off
				}
				fillPattern(buf[:n], off)
				if _, err := conn.Write(buf[:n]); err != nil {
					errCh <- err
					return
				}
				if _, err := io.ReadFull(conn, want[:n]); err != nil {
					errCh <- err
					return
				}
				if !bytes.Equal(buf[:n], want[:n]) {
					errCh <- io.ErrUnexpectedEOF
					return
				}
			}
			errCh <- nil
		}(i)
	}
	wg.Wait()
	for i := 0; i < proxies; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("proxy %d data transfer failed: %v", i, err)
		}
	}

	// 切断其中一个 proxy 的隧道：其他 proxy 不能受影响
	relays[0].Cut()
	for i := 1; i < proxies; i++ {
		waitForEcho(t, listeners[i], 20*time.Second)
	}
	// 被切断的那个自己也要恢复
	waitForEcho(t, listeners[0], 30*time.Second)

	// 所有 proxy 都必须仍在运行（没有被彼此顶掉）
	for i := 0; i < proxies; i++ {
		select {
		case err := <-proxyErrs[i]:
			t.Fatalf("proxy %d exited: %v", i, err)
		default:
		}
	}
	select {
	case err := <-agentErr:
		t.Fatalf("agent exited: %v", err)
	default:
	}
}

// TestAgentKeepsServingAfterPeerGivesUp 验证某个 proxy 连续重连失败而放弃后，
// agent 仍然继续服务（不会因为一个对端放弃就整体退出），且新对端还能接入。
func TestAgentKeepsServingAfterPeerGivesUp(t *testing.T) {
	agentAddr := freePortAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	strict := common.RetryPolicy{Retries: 2, Interval: 50 * time.Millisecond, MaxInterval: 100 * time.Millisecond}

	a := agent.New(
		agent.WithTunServer(tun.NewServer(tun.WithListenAddress("ws://"+agentAddr+"/stream"))),
		agent.WithTunCrypt(xor.NewCrypt(testCryptKey)),
		agent.WithBufferSize(testBufferSize),
		agent.WithRetryPolicy(strict),
	)
	agentErr := make(chan error, 1)
	go func() { agentErr <- a.Serve(ctx) }()

	target := echoServer(t)
	listen := freePortAddr(t)
	r, err := newRelay(agentAddr)
	if err != nil {
		t.Fatalf("new relay: %v", err)
	}
	defer r.Close()

	p := proxy.New(
		proxy.WithTunClient(tun.NewClient(tun.WithConnectAddress("ws://"+r.Addr()+"/stream"))),
		proxy.WithListenAddress(listen),
		proxy.WithConnectAddress(target),
		proxy.WithTunCrypt(xor.NewCrypt(testCryptKey)),
		proxy.WithBufferSize(testBufferSize),
		proxy.WithRetryPolicy(strict),
	)
	proxyErr := make(chan error, 1)
	go func() { proxyErr <- p.Serve(ctx) }()

	waitForEcho(t, listen, 20*time.Second)

	// 链路彻底断开，proxy 连续失败后放弃
	r.Down(true)
	r.Cut()

	select {
	case err := <-proxyErr:
		if !errors.Is(err, common.ErrRetriesExhausted) {
			t.Fatalf("proxy Serve returned %v, want ErrRetriesExhausted", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("proxy did not give up after retries exhausted")
	}

	// agent 必须继续运行（它还有可能服务其他对端）
	select {
	case err := <-agentErr:
		t.Fatalf("agent exited after one peer gave up: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	// 链路恢复后，新起的 proxy 仍能正常接入这个 agent
	r.Down(false)
	listen2 := freePortAddr(t)
	p2 := proxy.New(
		proxy.WithTunClient(tun.NewClient(tun.WithConnectAddress("ws://"+r.Addr()+"/stream"))),
		proxy.WithListenAddress(listen2),
		proxy.WithConnectAddress(target),
		proxy.WithTunCrypt(xor.NewCrypt(testCryptKey)),
		proxy.WithBufferSize(testBufferSize),
		proxy.WithRetryPolicy(retryFast),
	)
	go func() { _ = p2.Serve(ctx) }()

	waitForEcho(t, listen2, 25*time.Second)
}
