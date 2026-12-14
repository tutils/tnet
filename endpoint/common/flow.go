package common

import "time"

const (
	// minInflight 是在途字节的下限，保证低速或刚建立的链路也能正常收发
	minInflight = 64 << 10
	// maxInflight 是在途字节的上限
	maxInflight = 64 << 20
	// inflightGain 是在途上限相对带宽时延积的倍数，留出确认延迟的余量
	inflightGain = 2
	// filterWindow 是带宽与最小往返时间估计的有效期
	filterWindow = 10 * time.Second
	// probeRTTDuration 是重新测量最小往返时间时压低在途数据的时长
	probeRTTDuration = 200 * time.Millisecond
)

// flowCtl 估计隧道链路的带宽时延积，并据此限制已写出但未确认的字节数。
//
// 不加限制时，发送方会把整个流窗口（默认 4MB）一口气写进内核缓冲与链路，
// 其他连接的数据只能排在后面：慢链路上一条大下载就能让交互连接等上好几秒，
// 对端的确认也会被同样堵住，进而被误判为停滞。
// 把在途数据控制在带宽时延积的两倍左右，排队就留在本端的发送队列里，
// 由调度器在各条流之间轮转，交互连接只需等待一个往返左右。
//
// 估计方法参照 BBR：交付速率取窗口内最大值，往返时间取窗口内最小值，
// 最小值过期后短暂压低在途数据重新测量，避免把自身造成的排队当成链路时延。
type flowCtl struct {
	delivered   int64     // 累计已确认字节
	deliveredAt time.Time // 最近一次确认的时间

	maxRate float64 // 交付速率估计（字节/秒）
	rateAt  time.Time
	minRTT  time.Duration
	rttAt   time.Time

	probing    bool
	probeStart time.Time
	probeRTT   time.Duration
}

// limit 返回当前允许的在途字节数
func (c *flowCtl) limit() int {
	if c.probing || c.maxRate <= 0 || c.minRTT <= 0 {
		return minInflight
	}
	l := c.maxRate * c.minRTT.Seconds() * inflightGain
	if l < minInflight {
		return minInflight
	}
	if l > maxInflight {
		return maxInflight
	}
	return int(l)
}

// onSend 在一帧写出前记录交付状态，inflight 是写出前的在途字节数
func (c *flowCtl) onSend(now time.Time, inflight int, f *outFrame) {
	if !c.probing && c.minRTT > 0 && now.Sub(c.rttAt) > filterWindow {
		c.probing, c.probeStart, c.probeRTT = true, now, 0
	}
	if inflight == 0 {
		// 链路空闲后的第一帧：不能把空闲时间算进交付间隔，否则速率被严重低估
		c.deliveredAt = now
	}
	if !f.sentAt.IsZero() {
		f.retrans = true
	}
	f.sentAt = now
	f.delivered = c.delivered
	f.deliveredAt = c.deliveredAt
	f.probe = c.probing
}

// onAck 处理一次确认，acked 是本次确认释放的字节数，f 是其中最后一帧
func (c *flowCtl) onAck(now time.Time, acked int, f *outFrame) {
	c.delivered += int64(acked)
	c.deliveredAt = now
	if f == nil || f.sentAt.IsZero() {
		return
	}

	// 压低在途数据期间的速率样本不代表链路能力，不参与估计
	if !f.probe {
		if interval := now.Sub(f.deliveredAt); interval >= time.Millisecond {
			rate := float64(c.delivered-f.delivered) / interval.Seconds()
			if rate >= c.maxRate || now.Sub(c.rateAt) > filterWindow {
				c.maxRate, c.rateAt = rate, now
			}
		}
	}

	// 重传帧分不清确认对应哪一次发送，不能用来测往返时间
	if f.retrans {
		return
	}
	rtt := now.Sub(f.sentAt)
	if c.minRTT == 0 || rtt <= c.minRTT {
		c.minRTT, c.rttAt = rtt, now
	}
	if c.probing && f.probe {
		if c.probeRTT == 0 || rtt < c.probeRTT {
			c.probeRTT = rtt
		}
		if now.Sub(c.probeStart) >= probeRTTDuration {
			c.minRTT, c.rttAt = c.probeRTT, now
			c.probing = false
		}
	}
}
