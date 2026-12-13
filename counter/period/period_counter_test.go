package period

import (
	"sync"
	"testing"
	"time"
)

// TestPeriodCounterRate 验证速率是“当前这一轮流量的平均速度”
func TestPeriodCounterRate(t *testing.T) {
	c := NewPeriodCounter(100 * time.Millisecond)

	// 静默时速度应为 0
	if got := c.IncreaceRatePerSec(); got != 0 {
		t.Fatalf("idle rate = %d, want 0", got)
	}

	// 模拟持续传输：每 10ms 写入 1KB，持续 300ms
	var wg sync.WaitGroup
	wg.Add(1)
	start := time.Now()
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			c.Add(1024)
			time.Sleep(10 * time.Millisecond)
		}
	}()
	time.Sleep(150 * time.Millisecond)

	// 理论速度约 1024B/10ms ≈ 100 KB/s，允许较大误差
	rate := c.IncreaceRatePerSec()
	if rate < 50_000 || rate > 200_000 {
		t.Fatalf("rate = %d B/s, want around 100 KB/s", rate)
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("transfer finished too early: %v", elapsed)
	}

	// 静默超过一个周期后速度归零
	time.Sleep(200 * time.Millisecond)
	if got := c.IncreaceRatePerSec(); got != 0 {
		t.Fatalf("rate after idle = %d, want 0", got)
	}

	// 累计值不受影响
	if got := c.Value(); got != 30*1024 {
		t.Fatalf("value = %d, want %d", got, 30*1024)
	}
}

// TestPeriodCounterBurst 验证短促突发的速度不会被之前的空闲时间稀释
func TestPeriodCounterBurst(t *testing.T) {
	c := NewPeriodCounter(time.Second)

	// 空闲 1.5 秒后再来一次突发
	time.Sleep(1500 * time.Millisecond)
	c.Add(1 << 20) // 1MB
	c.IncreaceRatePerSec()

	// 立刻查询：窗口从突发开始，速度应远超 1MB/s 的下限
	time.Sleep(20 * time.Millisecond)
	rate := c.IncreaceRatePerSec()
	if rate < 5<<20 {
		t.Fatalf("burst rate = %d B/s, want > 5 MB/s", rate)
	}
}
