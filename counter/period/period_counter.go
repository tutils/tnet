package period

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/tutils/tnet/counter"
)

var _ counter.Counter = &periodCounter{}

// periodCounter 是按周期统计的平均速率。
//
// 速率的计算窗口从“这一轮流量开始时”算起，因此在
//   - 持续传输时，返回最近一个周期的平均速度；
//   - 刚开始传输时（不足一个周期），返回这段突发流量到目前为止的平均速度；
//   - 静默超过一个周期后，速度归零，下一次传输重新起算。
//
// 这样日志里既不会出现“传输了 7MB 却显示 17B/s”这种陈旧值，
// 也不会在空闲时一直停在最后一个速度上。
type periodCounter struct {
	value              int64
	period             time.Duration
	increaceRatePerSec int64

	lastValue int64     // 窗口起点的累计值
	lastTime  time.Time // 窗口起点
	lastAdd   time.Time // 最近一次有数据的时间
	mut       sync.Mutex
}

// NewPeriodCounter 创建一个按周期统计速率的计数器
func NewPeriodCounter(period time.Duration) counter.Counter {
	if period <= 0 {
		period = time.Second
	}
	now := time.Now()
	return &periodCounter{
		period:   period,
		lastTime: now,
		lastAdd:  now,
	}
}

// Value implements Counter.
func (c *periodCounter) Value() int64 {
	return atomic.LoadInt64(&c.value)
}

// IncreaceRatePerSec implements Counter.
func (c *periodCounter) IncreaceRatePerSec() int64 {
	c.mut.Lock()
	defer c.mut.Unlock()

	now := time.Now()
	value := c.Value()

	// 空闲超过一个周期：速度归零，并在下一次传输时重新起算
	if now.Sub(c.lastAdd) >= c.period {
		c.resetLocked(now, value)
		return 0
	}

	elapsed := now.Sub(c.lastTime)
	if elapsed <= 0 {
		return atomic.LoadInt64(&c.increaceRatePerSec)
	}
	rate := int64(float64(value-c.lastValue) / elapsed.Seconds())
	atomic.StoreInt64(&c.increaceRatePerSec, rate)

	// 一个周期之后滑动窗口，保持“最近一个周期”的语义
	if elapsed >= c.period {
		c.lastValue = value
		c.lastTime = now
	}
	return rate
}

// Add implements Counter.
func (c *periodCounter) Add(bytes int64) {
	value := atomic.AddInt64(&c.value, bytes)
	now := time.Now()

	c.mut.Lock()
	if now.Sub(c.lastAdd) >= c.period {
		// 新一轮流量开始，窗口从这里起算，避免把空闲时间也算进平均值
		c.lastTime = now
		c.lastValue = value - bytes
	}
	c.lastAdd = now
	c.mut.Unlock()
}

func (c *periodCounter) resetLocked(now time.Time, value int64) {
	atomic.StoreInt64(&c.increaceRatePerSec, 0)
	c.lastValue = value
	c.lastTime = now
}
