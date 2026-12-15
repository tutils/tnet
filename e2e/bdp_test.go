package e2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tutils/tnet/endpoint/agent"
	"github.com/tutils/tnet/endpoint/proxy"
	"github.com/tutils/tnet/tun"
)

// TestBDPWindowThroughput 测量不同链路时延、带宽下，每流窗口（--tun-buffer-size）对单连接下载速度的影响。
// 这是一个测量用例，耗时较长，设置 TNET_BDP_BENCH=1 才运行。
func TestBDPWindowThroughput(t *testing.T) {
	if os.Getenv("TNET_BDP_BENCH") == "" {
		t.Skip("set TNET_BDP_BENCH=1 to run")
	}
	cases := []struct {
		rtt  time.Duration
		rate int
	}{
		{40 * time.Millisecond, 10 << 20},
		{40 * time.Millisecond, 40 << 20},
		{100 * time.Millisecond, 10 << 20},
		{100 * time.Millisecond, 40 << 20},
		{200 * time.Millisecond, 10 << 20},
		{200 * time.Millisecond, 40 << 20},
	}
	buffers := []int{4 << 20, 16 << 20}

	for _, c := range cases {
		for _, buf := range buffers {
			name := fmt.Sprintf("rtt=%v/rate=%dMB/buf=%dMB", c.rtt, c.rate>>20, buf>>20)
			t.Run(name, func(t *testing.T) {
				got := measureDownload(t, c.rtt, c.rate, buf)
				bdp := float64(c.rate) * c.rtt.Seconds()
				t.Logf("RESULT rtt=%-5v link=%2dMB/s bdp=%4.1fMB buf=%2dMB -> %5.1f MB/s (%3.0f%% of link)",
					c.rtt, c.rate>>20, bdp/(1<<20), buf>>20, got/(1<<20), got/float64(c.rate)*100)
			})
		}
	}
}

// measureDownload 通过带时延的限速链路下载，返回稳定后的平均速度（字节/秒）
func measureDownload(t *testing.T, rtt time.Duration, rate, bufferSize int) float64 {
	t.Helper()
	const (
		warmup  = 3 * time.Second
		measure = 6 * time.Second
	)

	target, _ := streamingServer(t)
	agentTun := freePortAddr(t)
	proxyAddr := freePortAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	r, err := newLinkRelay(agentTun, rate, rtt/2)
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	t.Cleanup(r.Close)

	a := agent.New(
		agent.WithTunServer(tun.NewServer(tun.WithListenAddress(fmt.Sprintf("ws://%s/stream", agentTun)))),
		agent.WithBufferSize(bufferSize),
		agent.WithRetryPolicy(retryFast),
	)
	go func() { _ = a.Serve(ctx) }()

	p := proxy.New(
		proxy.WithTunClient(tun.NewClient(tun.WithConnectAddress("ws://"+r.Addr()+"/stream"))),
		proxy.WithListenAddress(proxyAddr),
		proxy.WithConnectAddress(target),
		proxy.WithBufferSize(bufferSize),
		proxy.WithRetryPolicy(retryFast),
	)
	go func() { _ = p.Serve(ctx) }()
	// 目标服务只接受一条连接，不能用探测连接等待就绪
	time.Sleep(time.Second)

	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()

	var total atomic.Int64
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := c.Read(buf)
			total.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()

	time.Sleep(warmup)
	start, base := time.Now(), total.Load()
	time.Sleep(measure)
	return float64(total.Load()-base) / time.Since(start).Seconds()
}
