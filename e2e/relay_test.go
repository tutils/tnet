package e2e

import (
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// relay 是一个可切断的 TCP 中继，用来模拟隧道链路的断线与不可达
type relay struct {
	ln     net.Listener
	target string

	// rate 是每个方向的限速（字节/秒），0 表示不限速
	rate int
	// delay 是每个方向的单程时延，0 表示不加时延
	delay time.Duration

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	down  bool
}

func newRelay(target string) (*relay, error) {
	return newThrottledRelay(target, 0)
}

// newThrottledRelay 创建一个限速中继，模拟带宽有限的跨网链路
func newThrottledRelay(target string, rate int) (*relay, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &relay{
		ln:     ln,
		target: target,
		rate:   rate,
		conns:  make(map[net.Conn]struct{}),
	}
	go r.serve()
	return r, nil
}

// newLinkRelay 创建一个限速且带单程时延的中继，模拟高带宽时延积的跨网链路
func newLinkRelay(target string, rate int, delay time.Duration) (*relay, error) {
	r, err := newThrottledRelay(target, rate)
	if err != nil {
		return nil, err
	}
	r.delay = delay
	return r, nil
}

// delayedCopy 按 rate 字节/秒读入数据，经过 delay 后再写出，相当于一条有固定传播时延的链路。
// 在路上的数据最多约为 rate×delay，与真实链路一样。
func delayedCopy(dst io.Writer, src io.Reader, rate int, delay time.Duration) {
	type chunk struct {
		data []byte
		due  time.Time
	}
	line := make(chan chunk, 4096)
	go func() {
		defer close(line)
		start, total := time.Now(), 0
		for {
			buf := make([]byte, 16<<10)
			n, err := src.Read(buf)
			if n > 0 {
				line <- chunk{data: buf[:n], due: time.Now().Add(delay)}
				total += n
				due := start.Add(time.Duration(float64(total) / float64(rate) * float64(time.Second)))
				if d := time.Until(due); d > 0 {
					time.Sleep(d)
				} else if d < -100*time.Millisecond {
					start, total = time.Now(), 0
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range line {
		if d := time.Until(c.due); d > 0 {
			time.Sleep(d)
		}
		if _, err := dst.Write(c.data); err != nil {
			// 让读协程能退出
			go func() {
				for range line {
				}
			}()
			return
		}
	}
}

// throttledCopy 按 rate 字节/秒搬运数据
func throttledCopy(dst io.Writer, src io.Reader, rate int) {
	buf := make([]byte, 4<<10)
	start := time.Now()
	total := 0
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, ew := dst.Write(buf[:n]); ew != nil {
				return
			}
			total += n
			due := start.Add(time.Duration(float64(total) / float64(rate) * float64(time.Second)))
			if d := time.Until(due); d > 0 {
				time.Sleep(d)
			} else if d < -100*time.Millisecond {
				// 空闲过后重新计时，不允许把空闲时间攒成突发
				start, total = time.Now(), 0
			}
		}
		if err != nil {
			return
		}
	}
}

// Addr 返回中继监听地址
func (r *relay) Addr() string { return r.ln.Addr().String() }

// Close 关闭中继
func (r *relay) Close() {
	r.cut()
	_ = r.ln.Close()
}

func (r *relay) serve() {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			return
		}
		r.mu.Lock()
		down := r.down
		r.mu.Unlock()
		if down {
			_ = c.Close()
			continue
		}
		go r.handle(c)
	}
}

func (r *relay) handle(c net.Conn) {
	up, err := net.Dial("tcp", r.target)
	if err != nil {
		// 目标不可达：直接重置拨号方的连接（模拟链路中断）
		_ = c.Close()
		return
	}

	r.mu.Lock()
	r.conns[c] = struct{}{}
	r.conns[up] = struct{}{}
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.conns, c)
		delete(r.conns, up)
		r.mu.Unlock()
	}()

	cp := func(dst, src net.Conn) { _, _ = io.Copy(dst, src) }
	if r.rate > 0 {
		// 链路慢时数据应该堆在发送端，而不是被中继的内核缓冲吸收掉
		for _, conn := range []net.Conn{c, up} {
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetReadBuffer(32 << 10)
				_ = tc.SetWriteBuffer(32 << 10)
			}
		}
		cp = func(dst, src net.Conn) { throttledCopy(dst, src, r.rate) }
		if r.delay > 0 {
			cp = func(dst, src net.Conn) { delayedCopy(dst, src, r.rate, r.delay) }
		}
	}

	go func() {
		cp(up, c)
		_ = up.Close()
		_ = c.Close()
	}()
	cp(c, up)
	_ = c.Close()
	_ = up.Close()
}

// Down 设置是否拒绝新连接（模拟链路不可达）
func (r *relay) Down(down bool) {
	r.mu.Lock()
	r.down = down
	r.mu.Unlock()
}

// Cut 立刻切断所有已建立的连接（模拟链路中断）
func (r *relay) Cut() {
	r.mu.Lock()
	conns := make([]net.Conn, 0, len(r.conns))
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (r *relay) cut() { r.Cut() }

// portSeq 从固定区间分配端口，避免与系统临时端口（出站连接）撞车
var portSeq atomic.Int32

func init() { portSeq.Store(21000) }

// freePort 返回一个当前空闲的本地端口
func freePort(t *testing.T) int {
	t.Helper()
	for i := 0; i < 500; i++ {
		port := int(portSeq.Add(1))
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		_ = ln.Close()
		return port
	}
	t.Fatalf("no free port available")
	return 0
}

// echoServer 启动一个回显服务，模拟被代理的远端服务
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// pattern 生成第 off 字节起的确定性数据，用于校验丢包、重复与乱序
func pattern(off int) byte {
	return byte(off*31 + off/251)
}

func fillPattern(buf []byte, off int) {
	for i := range buf {
		buf[i] = pattern(off + i)
	}
}

// freePortAddr 返回 "127.0.0.1:空闲端口"
func freePortAddr(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("127.0.0.1:%d", freePort(t))
}

// waitForListener 等待本地监听端口可用（黑盒目标无法回显时使用）
func waitForListener(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = c.Close()
			return
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("listener %s not ready in %v: %v", addr, timeout, lastErr)
}

// waitForEcho 等待代理隧道可用：写入一段数据并能收到相同数据
func waitForEcho(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			lastErr = err
			time.Sleep(50 * time.Millisecond)
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		want := []byte("ping")
		if _, err := conn.Write(want); err != nil {
			lastErr = err
			_ = conn.Close()
			time.Sleep(50 * time.Millisecond)
			continue
		}
		got := make([]byte, len(want))
		if _, err := io.ReadFull(conn, got); err != nil {
			lastErr = err
			_ = conn.Close()
			time.Sleep(50 * time.Millisecond)
			continue
		}
		_ = conn.Close()
		if string(got) != string(want) {
			lastErr = fmt.Errorf("unexpected echo %q", got)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		return
	}
	t.Fatalf("tunnel not ready in %v: %v", timeout, lastErr)
}
