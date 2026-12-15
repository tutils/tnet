package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tutils/tnet/endpoint/agent"
	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/endpoint/proxy"
	"github.com/tutils/tnet/tun"
)

// TestBufferSizeMismatchKeepsData 验证两端 --tun-buffer-size 不一致、目标服务暂停读取
// 超过停滞超时时，数据既不丢也不乱。
//
// 曾经的问题：发送窗口取本端配置、接收缓冲取对端配置，proxy 配得比 agent 大时
// agent 侧缓冲会被塞满，推送超时后这一帧被直接丢弃但仍算作已收妥，目标服务收到的
// 字节流中间缺了 32KB，连接却不断。
//
// 这里刻意不去压目标连接的 SO_RCVBUF：把接收缓冲临时压到 4KB 后，较新的内核
// 不会在恢复缓冲时把 TCP 窗口同步放大，一条流只能按几 KB 一个往返地爬，CI 上
// 24MB 跑一分钟也传不完（实测只到了 5MB）。暂停 12s 已经超过停滞超时，足以把
// 反压一路传回 proxy，让数据停在发送端并压满 agent 侧的流缓冲。
func TestBufferSizeMismatchKeepsData(t *testing.T) {
	// 8MB 足以越过各段内核缓冲把反压传到发送端，又不会让 CI 等太久
	const total = 8 << 20

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	type result struct {
		n        int
		mismatch int
	}
	var received, mismatch int64 // 供超时时的报错使用
	mismatch = -1
	res := make(chan result, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		// 暂停读取超过停滞超时，让数据堆在 agent 侧
		time.Sleep(12 * time.Second)

		buf := make([]byte, 64<<10)
		off, bad := 0, -1
		for off < total {
			_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
			n, err := c.Read(buf)
			for i := 0; i < n && bad < 0; i++ {
				if buf[i] != pattern(off+i) {
					bad = off + i
				}
			}
			off += n
			atomic.StoreInt64(&received, int64(off))
			atomic.StoreInt64(&mismatch, int64(bad))
			if err != nil {
				break
			}
		}
		res <- result{off, bad}
	}()

	agentTun := freePortAddr(t)
	proxyAddr := freePortAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	a := agent.New(
		agent.WithTunServer(tun.NewServer(tun.WithListenAddress(fmt.Sprintf("ws://%s/stream", agentTun)))),
		agent.WithBufferSize(64<<10),
		agent.WithRetryPolicy(retryFast),
	)
	go func() { _ = a.Serve(ctx) }()
	time.Sleep(300 * time.Millisecond)

	p := proxy.New(
		proxy.WithTunClient(tun.NewClient(tun.WithConnectAddress("ws://"+agentTun+"/stream"))),
		proxy.WithListenAddress(proxyAddr),
		proxy.WithConnectAddress(ln.Addr().String()),
		proxy.WithBufferSize(8<<20),
		proxy.WithRetryPolicy(retryFast),
	)
	go func() { _ = p.Serve(ctx) }()
	// 不能用探测连接等待就绪：目标服务只接受一条连接
	time.Sleep(time.Second)

	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	go func() {
		buf := make([]byte, total)
		fillPattern(buf, 0)
		_, _ = c.Write(buf)
		_, _ = io.Copy(io.Discard, c)
	}()

	select {
	case r := <-res:
		if r.n != total || r.mismatch >= 0 {
			t.Fatalf("target received %d/%d bytes, first mismatch at %d", r.n, total, r.mismatch)
		}
	case <-time.After(90 * time.Second):
		t.Fatalf("transfer did not finish: target received %d/%d bytes, first mismatch at %d",
			atomic.LoadInt64(&received), total, atomic.LoadInt64(&mismatch))
	}
}

// mixedServer 是一个按首字节区分行为的目标服务：'B' 持续下发数据，'E' 回显
func mixedServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var mode [1]byte
				if _, err := io.ReadFull(c, mode[:]); err != nil {
					return
				}
				if mode[0] == 'E' {
					_, _ = io.Copy(c, c)
					return
				}
				buf := make([]byte, 32<<10)
				for {
					if _, err := c.Write(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// TestBulkDownloadDoesNotStarveOtherConnections 验证一条连接在慢链路上大量下载时，
// 同一隧道里的其他连接仍然能及时交互。
//
// 曾经的问题：所有流的帧按入队顺序排在同一个发送队列里，大下载能一次性排进
// 整个窗口（默认 4MB），其他连接的数据要排在这些数据后面，慢链路上要等好几秒。
func TestBulkDownloadDoesNotStarveOtherConnections(t *testing.T) {
	const rate = 1 << 20 // 1MB/s

	target := mixedServer(t)
	agentTun := freePortAddr(t)
	proxyAddr := freePortAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	r, err := newThrottledRelay(agentTun, rate)
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	t.Cleanup(r.Close)

	a := agent.New(
		agent.WithTunServer(tun.NewServer(tun.WithListenAddress(fmt.Sprintf("ws://%s/stream", agentTun)))),
		agent.WithBufferSize(common.DefaultBufferSize),
		agent.WithRetryPolicy(retryFast),
	)
	go func() { _ = a.Serve(ctx) }()

	p := proxy.New(
		proxy.WithTunClient(tun.NewClient(tun.WithConnectAddress("ws://"+r.Addr()+"/stream"))),
		proxy.WithListenAddress(proxyAddr),
		proxy.WithConnectAddress(target),
		proxy.WithBufferSize(common.DefaultBufferSize),
		proxy.WithRetryPolicy(retryFast),
	)
	go func() { _ = p.Serve(ctx) }()
	waitForListener(t, proxyAddr, 5*time.Second)

	bulk, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial bulk: %v", err)
	}
	defer bulk.Close()
	if _, err := bulk.Write([]byte{'B'}); err != nil {
		t.Fatalf("start bulk: %v", err)
	}
	go func() { _, _ = io.Copy(io.Discard, bulk) }()

	// 让大下载把链路占满
	time.Sleep(3 * time.Second)

	inter, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial interactive: %v", err)
	}
	defer inter.Close()
	if _, err := inter.Write([]byte{'E'}); err != nil {
		t.Fatalf("start interactive: %v", err)
	}

	var rtts []time.Duration
	msg := []byte("ping-0123456789")
	got := make([]byte, len(msg))
	for i := 0; i < 8; i++ {
		start := time.Now()
		_ = inter.SetDeadline(time.Now().Add(20 * time.Second))
		if _, err := inter.Write(msg); err != nil {
			t.Fatalf("write: %v", err)
		}
		if _, err := io.ReadFull(inter, got); err != nil {
			t.Fatalf("read: %v", err)
		}
		rtts = append(rtts, time.Since(start))
	}
	sort.Slice(rtts, func(i, j int) bool { return rtts[i] < rtts[j] })
	median := rtts[len(rtts)/2]
	t.Logf("interactive round trips under bulk download: %v", rtts)
	if median > 500*time.Millisecond {
		t.Fatalf("median round trip %v while another connection downloads, want < 500ms", median)
	}
}
