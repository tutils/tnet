package common

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/tutils/tnet/tcp"
)

var (
	// ErrSessionClosed 表示会话已关闭
	ErrSessionClosed = errors.New("tnet: session closed")
	// ErrStreamClosed 表示流已关闭
	ErrStreamClosed = errors.New("tnet: stream closed")
	// ErrTransportClosed 表示隧道连接已失效
	ErrTransportClosed = errors.New("tnet: transport closed")
	// ErrBackpressureTimeout 表示某条流长时间不接受数据，判定为停滞
	ErrBackpressureTimeout = errors.New("tnet: stream stalled by backpressure")
)

// chunkBuf 是按字节计量、可阻塞的缓冲。
// 隧道方向的数据先到这里，再由本地连接写入协程取走。
//
// 等待数据与等待空间都用通道实现，因此都能被 ctx、流关闭、隧道连接失效打断，
// 不会出现“读协程永久阻塞在某个流的缓冲上”的情况。
type chunkBuf struct {
	mu     sync.Mutex
	chunks [][]byte
	n      int
	max    int

	dataCh  chan struct{} // 有新数据或状态变化时关闭并置空
	spaceCh chan struct{} // 有可用空间时关闭并置空

	eof     bool // 对端已关闭发送方向
	dead    bool // 流/会话已关闭
	deadErr error
}

func newChunkBuf(max int) *chunkBuf {
	return &chunkBuf{
		max:     max,
		dataCh:  make(chan struct{}),
		spaceCh: make(chan struct{}),
	}
}

// broadcastLocked 关闭旧通道唤醒所有等待者，再重建一个新通道
func broadcastLocked(ch *chan struct{}) {
	close(*ch)
	*ch = make(chan struct{})
}

// Push 放入一段数据。缓冲已满时最多等待 timeout，避免读协程被单条流无限期卡住。
func (b *chunkBuf) Push(data []byte, timeout time.Duration, abort <-chan struct{}) error {
	if len(data) == 0 {
		return nil
	}

	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}

	for {
		b.mu.Lock()
		if b.dead {
			err := b.deadErr
			b.mu.Unlock()
			return err
		}
		if b.eof {
			b.mu.Unlock()
			return ErrStreamClosed
		}
		if b.n == 0 || b.n+len(data) <= b.max {
			b.chunks = append(b.chunks, data)
			b.n += len(data)
			broadcastLocked(&b.dataCh)
			b.mu.Unlock()
			return nil
		}
		spaceCh := b.spaceCh
		b.mu.Unlock()

		select {
		case <-spaceCh:
		case <-abort:
			return ErrTransportClosed
		case <-deadline:
			return ErrBackpressureTimeout
		}
	}
}

func (b *chunkBuf) Read(p []byte) (int, error) {
	for {
		b.mu.Lock()
		if len(b.chunks) > 0 {
			if len(p) == 0 {
				b.mu.Unlock()
				return 0, nil
			}
			chunk := b.chunks[0]
			n := copy(p, chunk)
			if n < len(chunk) {
				b.chunks[0] = chunk[n:]
			} else {
				// 先清掉引用再移走，否则底层数组扩容前读完的块都释放不了
				b.chunks[0] = nil
				b.chunks = b.chunks[1:]
			}
			b.n -= n
			broadcastLocked(&b.spaceCh)
			b.mu.Unlock()
			return n, nil
		}
		if b.dead {
			err := b.deadErr
			b.mu.Unlock()
			return 0, err
		}
		if b.eof {
			b.mu.Unlock()
			return 0, io.EOF
		}
		dataCh := b.dataCh
		b.mu.Unlock()

		<-dataCh
	}
}

// Finish 表示对端不再发送数据，取完剩余数据后返回 EOF
func (b *chunkBuf) Finish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.eof || b.dead {
		return
	}
	b.eof = true
	broadcastLocked(&b.dataCh)
}

// Kill 关闭缓冲，立即打断读写
func (b *chunkBuf) Kill(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dead {
		return
	}
	b.dead = true
	b.deadErr = err
	b.chunks = nil
	b.n = 0
	broadcastLocked(&b.dataCh)
	broadcastLocked(&b.spaceCh)
}

// Stream 是会话中的一条逻辑连接，对应一对本地连接与远端连接
type Stream struct {
	sess *Session
	id   int64

	in *chunkBuf // 隧道 -> 本地连接

	// 发送方向：用对端回报的消费量做窗口控制。
	// sent 是本端写入该流的累计字节，consumed 是对端消费的累计字节（来自 CmdCredit），
	// 未消费量受 bufferSize 限制，超限时阻塞本端读本地连接，形成端到端反压。
	sendMu   sync.Mutex
	sendCond *sync.Cond
	sent     int64
	consumed int64

	// 以下由 sess.mu 保护：本流待调度的帧，以及是否已排进会话的轮转队列
	pending []*outFrame
	queued  bool
	dropped bool   // 对端已关闭该流，不再接受新帧
	peerGen uint64 // 创建时的对端会话代次，对端重启后本流作废

	// 接收方向：consumedAll 是本端已写入本地连接的累计字节，
	// creditPublished 是已回报给对端的值。
	creditMu        sync.Mutex
	consumedAll     int64
	creditPublished int64

	connectCh chan error
	done      chan struct{}

	mu         sync.Mutex
	remoteDone bool
	abandoned  bool
	closeOnce  sync.Once
}

func newStream(sess *Session, id int64) *Stream {
	st := &Stream{
		sess: sess,
		id:   id,
		// 比发送窗口多留一帧，保证正常反压下推送不会阻塞
		in:        newChunkBuf(sess.opts.bufferSize + maxChunkSize),
		connectCh: make(chan error, 1),
		done:      make(chan struct{}),
	}
	st.sendCond = sync.NewCond(&st.sendMu)
	return st
}

// ID 返回流的编号（与 proxy 侧本地连接编号一致）
func (st *Stream) ID() int64 { return st.id }

// Done 返回一个在流关闭时关闭的通道
func (st *Stream) Done() <-chan struct{} { return st.done }

// isDead 判断还能否往该流发送数据。
// 对端关闭后它已删除该流、不再回报窗口，继续发送只会永久阻塞在发送窗口上。
func (st *Stream) isDead() bool {
	st.mu.Lock()
	dead := st.abandoned || st.remoteDone
	st.mu.Unlock()
	return dead || st.sess.isClosed()
}

// wakeSenders 唤醒阻塞在发送窗口上的写入方。
// 持有 sendMu 广播，避免写入方检查完状态、尚未进入 Wait 时错过唤醒。
func (st *Stream) wakeSenders() {
	st.sendMu.Lock()
	st.sendCond.Broadcast()
	st.sendMu.Unlock()
}

// Write 把本地连接的数据写入隧道。
// 对端未消费的数据超过窗口上限时阻塞，直到对端回报消费进度。
func (st *Stream) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > maxChunkSize {
			n = maxChunkSize
		}
		data := p[:n]
		if err := st.send(CmdSend, n, func(w io.Writer) error {
			return PackBodySend(w, st.id, data)
		}); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// Read 读取隧道方向的数据
func (st *Stream) Read(p []byte) (int, error) {
	return st.in.Read(p)
}

// send 编码一帧并放入会话发送队列。
// budget 是该帧占用的窗口字节数（只算数据载荷，帧头开销不算），
// 这样长期运行的流不会因为开销累积而把窗口慢慢吃光。
func (st *Stream) send(cmd Cmd, budget int, pack func(io.Writer) error) error {
	if st.isDead() {
		return ErrStreamClosed
	}

	// 每流的编码与入队必须原子，否则同一流的数据会乱序
	st.sendMu.Lock()
	defer st.sendMu.Unlock()

	frame, err := newFrame(cmd, pack)
	if err != nil {
		return err
	}
	for budget > 0 && st.sent-st.consumed > 0 && st.sent-st.consumed+int64(budget) > int64(st.sess.sendWindow()) {
		if st.isDead() {
			return ErrStreamClosed
		}
		st.sendCond.Wait()
	}
	if st.isDead() {
		return ErrStreamClosed
	}
	if err := st.sess.enqueue(frame, st); err != nil {
		return err
	}
	st.sent += int64(budget)
	return nil
}

// onCredit 对端回报了该流的累计消费字节数
func (st *Stream) onCredit(consumed int64) {
	if consumed < 0 {
		return
	}
	st.sendMu.Lock()
	if consumed > st.consumed {
		st.consumed = consumed
	}
	st.sendMu.Unlock()
	st.sendCond.Broadcast()
}

// consume 记录本地连接已经写入的字节数，用于向对端回报窗口
func (st *Stream) consume(n int) {
	if n <= 0 {
		return
	}
	st.creditMu.Lock()
	st.consumedAll += int64(n)
	st.creditMu.Unlock()
}

// creditValue 返回待回报的累计消费值（无变化且未强制时返回 false）
func (st *Stream) creditValue(force bool) (int64, bool) {
	st.creditMu.Lock()
	defer st.creditMu.Unlock()
	if !force && st.consumedAll == st.creditPublished {
		return 0, false
	}
	return st.consumedAll, true
}

// commitCredit 记录该值已经成功发给对端。
// 只有写成功才推进，否则写失败时这条回报会永久丢失，对端的窗口再也放不出来。
func (st *Stream) commitCredit(v int64) {
	st.creditMu.Lock()
	if v > st.creditPublished {
		st.creditPublished = v
	}
	st.creditMu.Unlock()
}

// Push 放入隧道方向收到的数据。
// 发送窗口取两端缓冲的较小值，正常情况下缓冲不会满；万一长时间无法写入本地连接则返回错误，
// 调用方（帧处理器）应把错误返回给会话，由会话丢弃当前连接并让对端重传，
// 避免整条隧道被单条流卡死，也避免这段数据丢失。
// 流已关闭时返回 ErrStreamClosed，此时数据已无处可去，调用方可以忽略。
func (st *Stream) Push(data []byte) error {
	return st.in.Push(data, stallTimeout, st.sess.pushAbort())
}

// strayQuiet 是一条流多久没有迟到帧就输出汇总
const strayQuiet = 2 * time.Second

// StrayLog 合并「已关闭流的迟到帧」日志。
// 本端关闭流后，对端在收到 CmdClose 前已发出的数据还会陆续到达，最多约一个窗口，
// 逐帧打印会刷出上百行 not found；多条流轮流发送，迟到帧与正常帧交错，不能只看相邻帧。
// 每条流只在第一帧打一行，安静 strayQuiet 后再打一行汇总。
// 只在隧道读协程中使用，不需要加锁。
type StrayLog struct {
	entries map[int64]*strayEntry
}

type strayEntry struct {
	frames int
	bytes  int
	last   time.Time
}

// Add 记录一帧找不到所属流的数据
func (l *StrayLog) Add(tunID, connID int64, n int, logf func(format string, args ...interface{})) {
	now := time.Now()
	l.sweep(tunID, now, logf)
	if e, ok := l.entries[connID]; ok {
		e.frames++
		e.bytes += n
		e.last = now
		return
	}
	if l.entries == nil {
		l.entries = make(map[int64]*strayEntry)
	}
	l.entries[connID] = &strayEntry{frames: 1, bytes: n, last: now}
	logf("connID %d:%d not found, discarding late frames", tunID, connID)
}

// Sweep 输出已经安静下来的流的汇总，每处理一帧调用一次
func (l *StrayLog) Sweep(tunID int64, logf func(format string, args ...interface{})) {
	if len(l.entries) == 0 {
		return
	}
	l.sweep(tunID, time.Now(), logf)
}

func (l *StrayLog) sweep(tunID int64, now time.Time, logf func(format string, args ...interface{})) {
	for id, e := range l.entries {
		if now.Sub(e.last) < strayQuiet {
			continue
		}
		if e.frames > 1 {
			logf("connID %d:%d not found, discarded %d late frame(s), %d bytes", tunID, id, e.frames, e.bytes)
		}
		delete(l.entries, id)
	}
}

// PushRetryable 判断 Push 的错误是否值得让对端重传
func PushRetryable(err error) bool {
	return err != nil && !errors.Is(err, ErrStreamClosed)
}

// SetConnectResult 记录 CmdConnectResult 的结果
func (st *Stream) SetConnectResult(err error) {
	select {
	case st.connectCh <- err:
	default:
	}
}

// WaitConnect 等待对端的 CmdConnectResult
func (st *Stream) WaitConnect(ctx context.Context) error {
	select {
	case err := <-st.connectCh:
		return err
	case <-st.done:
		return ErrStreamClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// MarkRemoteDone 对端关闭了该流
func (st *Stream) MarkRemoteDone() {
	st.mu.Lock()
	if st.remoteDone {
		st.mu.Unlock()
		return
	}
	st.remoteDone = true
	st.mu.Unlock()
	st.in.Finish()
	if n := st.sess.dropPending(st); n > 0 {
		st.sess.logf("connID %d:%d closed by peer, dropped %d queued frame(s)", st.sess.ID(), st.id, n)
	}
	st.wakeSenders()
}

// Close 关闭流并通知对端
func (st *Stream) Close() error {
	st.closeOnce.Do(st.close)
	return nil
}

// abandon 静默放弃流：对端已丢失该流的状态，无需再发 CmdClose
func (st *Stream) abandon() {
	st.mu.Lock()
	st.abandoned = true
	st.mu.Unlock()
	st.closeOnce.Do(st.close)
}

func (st *Stream) close() {
	st.mu.Lock()
	silent := st.abandoned || st.remoteDone
	st.mu.Unlock()

	st.in.Kill(ErrStreamClosed)
	st.wakeSenders()
	if !silent {
		// 通知对端关闭。必须排在本流的队列里：控制帧会插队，
		// 走控制队列的话 CmdClose 可能赶在本流尚未发出的数据前面，对端会截断数据。
		_ = st.sess.Send(CmdClose, st, func(w io.Writer) error {
			return PackBodyClose(w, st.id)
		})
	}
	st.sess.removeStream(st.id)
	close(st.done)
}

// PipeHooks 用于观察双向流量（导出到文件、统计速度等）
type PipeHooks struct {
	Upload   io.Writer // 本地连接 -> 隧道
	Download io.Writer // 隧道 -> 本地连接

	// OnUpload 在本端把一块数据交给隧道后回调（打印上行速度等）
	OnUpload func(n int)
	// OnDownload 在本端把一块隧道数据写入本地连接后回调
	OnDownload func(n int)
}

// Pipe 在本地连接与流之间双向搬运数据，任一侧结束则关闭另一侧。
// 隧道断开时流仍然存活，只有流本身关闭或会话关闭才会结束。
func Pipe(ctx context.Context, conn tcp.Conn, st *Stream, hooks *PipeHooks) {
	tunnelToConn := make(chan struct{})
	go func() {
		defer close(tunnelToConn)
		buf := make([]byte, maxChunkSize)
		for {
			n, err := st.Read(buf)
			if n > 0 {
				if hooks != nil && hooks.Download != nil {
					_, _ = hooks.Download.Write(buf[:n])
				}
				if _, ew := conn.Writer().Write(buf[:n]); ew != nil {
					break
				}
				// 只有真正写进本地连接才回报窗口，实现端到端反压
				st.consume(n)
			}
			if err != nil {
				break
			}
		}
		// 隧道侧结束（对端关闭或会话关闭），打断本地连接的阻塞读
		conn.CancelContext()
		conn.AbortPendingRead()
	}()

	buf := make([]byte, maxChunkSize)
	for {
		n, err := conn.Reader().Read(buf)
		if n > 0 {
			if hooks != nil && hooks.Upload != nil {
				_, _ = hooks.Upload.Write(buf[:n])
			}
			if _, ew := st.Write(buf[:n]); ew != nil {
				break
			}
			if hooks != nil && hooks.OnUpload != nil {
				hooks.OnUpload(n)
			}
		}
		if err != nil {
			break
		}
	}

	st.Close()

	// 等隧道方向收尾，避免调用方返回后仍有写协程引用本地连接
	select {
	case <-tunnelToConn:
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
}
