package common

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tutils/tnet/tun"
)

// 会话默认参数
const (
	// DefaultBufferSize 是每个流单方向的最大缓冲字节数
	DefaultBufferSize = 4 << 20
	// DefaultReconnectRetries 是隧道连续重连失败多少次后放弃两侧连接
	DefaultReconnectRetries = 10
	// DefaultReconnectInterval 是首次重连的等待时间
	DefaultReconnectInterval = 500 * time.Millisecond
	// DefaultReconnectMaxInterval 是重连等待时间的上限
	DefaultReconnectMaxInterval = 5 * time.Second

	// ackPeriod 是入站消费确认的发送周期
	ackPeriod = 100 * time.Millisecond
	// maxChunkSize 是单帧承载的最大数据量
	maxChunkSize = 32 << 10
	// attachWait 是等待旧隧道连接读协程退出的最长时间
	attachWait = 5 * time.Second
	// preemptTimeout 是新连接接管时等待旧连接退出的最长时间
	preemptTimeout = 5 * time.Second
	// stallTimeout 是对端无进展多久后判定连接停滞（也用于流缓冲的等待上限）
	stallTimeout = 10 * time.Second
)

var (
	// ErrRetriesExhausted 表示连续重连失败次数超限
	ErrRetriesExhausted = errors.New("tnet: tunnel reconnect retries exhausted")
	// ErrProtocol 表示隧道协议错误
	ErrProtocol = errors.New("tnet: tunnel protocol error")
	// ErrPeerBusy 表示监听方已经在服务另一个对端会话
	ErrPeerBusy = errors.New("tnet: another tunnel peer is already connected")
	// ErrTransportStalled 表示隧道连接已停滞（对端长时间不确认）
	ErrTransportStalled = errors.New("tnet: tunnel connection stalled")
)

// RetryPolicy 描述隧道重连策略
type RetryPolicy struct {
	// Retries 是连续失败次数上限，<=0 表示无限重试
	Retries int
	// Interval 是首次等待时间
	Interval time.Duration
	// MaxInterval 是等待时间上限
	MaxInterval time.Duration
}

// delay 返回第 attempt 次（从 0 开始）重连前的等待时间
func (p RetryPolicy) delay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 16 {
		attempt = 16
	}
	d := p.Interval
	for i := 0; i < attempt; i++ {
		d *= 2
		if p.MaxInterval > 0 && d >= p.MaxInterval {
			return p.MaxInterval
		}
	}
	if p.MaxInterval > 0 && d > p.MaxInterval {
		d = p.MaxInterval
	}
	return d
}

func (p RetryPolicy) exhausted(fails int) bool {
	return p.Retries > 0 && fails >= p.Retries
}

// NewRetryPolicy 创建重连策略，MaxInterval 取 interval 与默认上限中的较大者
func NewRetryPolicy(retries int, interval time.Duration) RetryPolicy {
	maxInterval := DefaultReconnectMaxInterval
	if interval > maxInterval {
		maxInterval = interval
	}
	return RetryPolicy{
		Retries:     retries,
		Interval:    interval,
		MaxInterval: maxInterval,
	}
}

// FrameHandler 按序处理隧道中收到的帧，回调发生在隧道读协程中
type FrameHandler interface {
	HandleFrame(ctx context.Context, cmd Cmd, body []byte)
}

// FrameHandlerFunc 把函数适配为 FrameHandler
type FrameHandlerFunc func(ctx context.Context, cmd Cmd, body []byte)

// HandleFrame implements FrameHandler
func (f FrameHandlerFunc) HandleFrame(ctx context.Context, cmd Cmd, body []byte) {
	f(ctx, cmd, body)
}

// SessionOptions 是会话的选项
type SessionOptions struct {
	isDialer     bool
	bufferSize   int
	retry        RetryPolicy
	handler      FrameHandler
	onPeerFresh  func()
	handlerNewer func(*Session) (FrameHandler, func())
	wrapConn     func(tun.Conn) tun.Conn
	logf         func(format string, args ...interface{})
}

// SessionOption 是会话选项设置函数
type SessionOption func(*SessionOptions)

// WithIsDialer 设置本端是否为隧道拨号方（拨号方首先发送 CmdHello）
func WithIsDialer(isDialer bool) SessionOption {
	return func(o *SessionOptions) { o.isDialer = isDialer }
}

// WithBufferSize 设置每流单方向的最大缓冲字节数
func WithBufferSize(size int) SessionOption {
	return func(o *SessionOptions) { o.bufferSize = size }
}

// WithRetry 设置重连策略
func WithRetry(policy RetryPolicy) SessionOption {
	return func(o *SessionOptions) { o.retry = policy }
}

// WithFrameHandler 设置帧处理回调
func WithFrameHandler(h FrameHandler) SessionOption {
	return func(o *SessionOptions) { o.handler = h }
}

// WithHandlerNewer 在会话创建后生成帧处理器。
// 处理器通常需要反向引用会话（用它发送响应帧），所以只能在会话存在之后创建。
func WithHandlerNewer(newer func(*Session) (FrameHandler, func())) SessionOption {
	return func(o *SessionOptions) { o.handlerNewer = newer }
}

// WithOnPeerFresh 设置对端会话发生（首次建立或对端重启）时的回调，
// 回调发生在握手流程中，此时发送队列已清空，适合重发配置帧。
func WithOnPeerFresh(f func()) SessionOption {
	return func(o *SessionOptions) { o.onPeerFresh = f }
}

// WithTransportWrapper 设置隧道连接的装饰函数（加密、统计等）
func WithTransportWrapper(wrap func(tun.Conn) tun.Conn) SessionOption {
	return func(o *SessionOptions) { o.wrapConn = wrap }
}

// WithLogf 设置日志输出函数
func WithLogf(f func(format string, args ...interface{})) SessionOption {
	return func(o *SessionOptions) { o.logf = f }
}

// transport 是一条隧道连接（一次 ws 连接）
type transport struct {
	conn   tun.Conn
	dead   atomic.Bool
	mu     sync.Mutex // 串行化写入
	done   chan struct{}
	deadCh chan struct{} // 关闭时广播，用于打断阻塞在推送上的读协程
}

func (t *transport) write(p []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dead.Load() {
		return ErrTransportClosed
	}
	n, err := t.conn.Write(p)
	if err != nil {
		return err
	}
	if n < len(p) {
		return io.ErrShortWrite
	}
	return nil
}

func (t *transport) close() {
	if t.dead.Swap(true) {
		return
	}
	close(t.deadCh)
	// 不持锁关闭：只有关闭底层连接才能打断阻塞中的写
	_ = t.conn.Close()
}

type outFrame struct {
	seq  uint64
	data []byte
}

// Session 是跨越隧道断线重连而存活的会话。
//
// 会话把「隧道」与「连接」解耦：本地连接（proxy 的监听连接、agent 的远端连接）只在会话
// 建立时创建一次，隧道断开时保持存活，重连后用序号重传与去重补齐断线期间的数据。
type Session struct {
	opts SessionOptions
	id   int64 // 本端会话 ID，用于识别对端是否重启

	mu        sync.Mutex
	cond      *sync.Cond // 发送队列/隧道连接变化
	streams   map[int64]*Stream
	outQ      []*outFrame // 未确认的已编码帧
	baseSeq   uint64      // outQ[0] 的序号
	nextSeq   uint64      // 已入队的下一帧序号
	cursor    uint64      // 待写入当前隧道连接的下一帧序号
	outBytes  int         // 发送队列的总字节数
	applied   uint64      // 入站已应用的帧数（下一帧期望的序号）
	acked     uint64      // 已在本连接上回报过的入站确认
	ackTarget uint64      // 本连接上待回报的入站确认
	peerID    int64
	lastAck   time.Time // 最近一次收到对端确认的时间
	lastRead  time.Time // 最近一次读到对端数据的时间
	transport *transport
	gen       uint64 // 连接代次，用于丢弃切换连接时的陈旧写入
	closed    bool

	connMu  sync.Mutex // 串行化握手与连接切换
	applyMu sync.Mutex // 串行化入站帧应用，保证跨连接按序
	// applyTun 是当前正在应用帧的隧道连接，仅在持有 applyMu 时访问。
	// 推送数据时用它判断连接是否已被取代，从而快速退出而不是干等超时。
	applyTun *transport

	creditDirty bool // 切换连接后需要重发全部流的窗口

	ackCh chan struct{}
	done  chan struct{}
	wg    sync.WaitGroup
}

// NewSession 创建一个会话
func NewSession(opts ...SessionOption) *Session {
	o := &SessionOptions{
		bufferSize: DefaultBufferSize,
		retry: RetryPolicy{
			Retries:     DefaultReconnectRetries,
			Interval:    DefaultReconnectInterval,
			MaxInterval: DefaultReconnectMaxInterval,
		},
	}
	for _, opt := range opts {
		opt(o)
	}
	if o.bufferSize <= 0 {
		o.bufferSize = DefaultBufferSize
	}
	if o.retry.Interval <= 0 {
		o.retry.Interval = DefaultReconnectInterval
	}
	if o.retry.MaxInterval <= 0 {
		o.retry.MaxInterval = DefaultReconnectMaxInterval
	}
	if o.logf == nil {
		o.logf = log.Printf
	}

	s := &Session{
		opts:    *o,
		id:      newSessionID(),
		streams: make(map[int64]*Stream),
		ackCh:   make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)

	// 处理器需要在会话存在之后创建，这里在启动后台协程之前完成
	if s.opts.handlerNewer != nil {
		s.opts.handler, s.opts.onPeerFresh = s.opts.handlerNewer(s)
	}

	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.writerLoop() }()
	go func() { defer s.wg.Done(); s.ackerLoop() }()
	return s
}

func newSessionID() int64 {
	for {
		if id := rand.Int63(); id != 0 {
			return id
		}
	}
}

// ID 返回本端会话 ID
func (s *Session) ID() int64 { return s.id }

// Done 返回一个在会话关闭时关闭的通道
func (s *Session) Done() <-chan struct{} { return s.done }

// HasTransport 判断当前是否持有一条活跃的隧道连接
func (s *Session) HasTransport() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transport != nil
}

// PeerID 返回对端会话 ID（0 表示尚未握手）
func (s *Session) PeerID() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peerID
}

func (s *Session) markActive() {
	s.mu.Lock()
	s.lastRead = time.Now()
	s.mu.Unlock()
}

func (s *Session) logf(format string, args ...interface{}) {
	if s.opts.logf != nil {
		s.opts.logf(format, args...)
	}
}

func (s *Session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// OpenStream 在会话中登记一条新的逻辑连接
func (s *Session) OpenStream(id int64) *Stream {
	st := newStream(s, id)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		st.abandon()
		return st
	}
	s.streams[id] = st
	s.mu.Unlock()
	return st
}

// Stream 查找已登记的流
func (s *Session) Stream(id int64) (*Stream, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.streams[id]
	return st, ok
}

func (s *Session) removeStream(id int64) {
	s.mu.Lock()
	delete(s.streams, id)
	s.mu.Unlock()
}

// newFrame 编码一帧：Cmd(1) + Seq(8) + BodyLen(4) + Body，序号在入队时回填
func newFrame(cmd Cmd, pack func(io.Writer) error) ([]byte, error) {
	buf := &bytes.Buffer{} // TODO: use pool
	hdr := make([]byte, FrameHeaderLen)
	packFramePrefix(hdr, cmd, 0)
	buf.Write(hdr)
	if pack != nil {
		if err := pack(buf); err != nil {
			return nil, err
		}
	}
	if buf.Len()-FrameHeaderLen > MaxFrameBodyLen {
		return nil, fmt.Errorf("frame too large: %d", buf.Len()-FrameHeaderLen)
	}
	body := buf.Bytes()
	FinishFrame(body[:FrameHeaderLen], len(body)-FrameHeaderLen)
	return body, nil
}

// Send 编码一帧并放入发送队列。owner 用于计入流的发送预算（可为 nil）。
func (s *Session) Send(cmd Cmd, owner *Stream, pack func(io.Writer) error) error {
	frame, err := newFrame(cmd, pack)
	if err != nil {
		return err
	}
	if owner == nil {
		// 控制帧没有流级窗口，这里用一个总量上限兜底
		if err := s.waitSendBudget(len(frame)); err != nil {
			return err
		}
	}
	return s.enqueue(frame, owner, len(frame))
}

// waitSendBudget 等待发送队列回落到上限之下
func (s *Session) waitSendBudget(n int) error {
	limit := s.opts.bufferSize * 4
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.closed && s.outBytes > 0 && s.outBytes+n > limit {
		s.cond.Wait()
	}
	if s.closed {
		return ErrSessionClosed
	}
	return nil
}

func (s *Session) enqueue(frame []byte, _ *Stream, _ int) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	seq := s.nextSeq
	s.nextSeq++
	binary.BigEndian.PutUint64(frame[1:9], seq)
	s.outQ = append(s.outQ, &outFrame{seq: seq, data: frame})
	s.outBytes += len(frame)
	s.cond.Broadcast()
	s.mu.Unlock()
	return nil
}

// writerLoop 把发送队列按序写入当前隧道连接；切换连接后从 baseSeq 重传
func (s *Session) writerLoop() {
	for {
		s.mu.Lock()
		for !s.closed && (s.transport == nil || s.cursor >= s.nextSeq) {
			s.cond.Wait()
		}
		if s.closed {
			s.mu.Unlock()
			return
		}
		t, gen := s.transport, s.gen
		idx := int(s.cursor - s.baseSeq)
		if idx < 0 || idx >= len(s.outQ) {
			s.cursor = s.baseSeq
			s.mu.Unlock()
			continue
		}
		data := s.outQ[idx].data
		s.mu.Unlock()

		err := t.write(data)

		s.mu.Lock()
		if err == nil && s.gen == gen {
			s.cursor++
		}
		s.mu.Unlock()

		if err != nil {
			s.failTransport(t, err)
		}
	}
}

func (s *Session) failTransport(t *transport, err error) {
	s.mu.Lock()
	current := s.transport == t
	if current {
		s.transport = nil
	}
	s.mu.Unlock()
	t.close()
	s.cond.Broadcast()
	if current && !errors.Is(err, ErrTransportClosed) {
		s.logf("tunnel write failed, connection dropped: %v", err)
	}
}

// ackerLoop 周期性地回报入站确认与各流的接收窗口，并检测停滞
func (s *Session) ackerLoop() {
	ticker := time.NewTicker(ackPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-s.ackCh:
		case <-ticker.C:
			s.checkStalled()
		}
		s.sendAck()
		s.flushCredits()
	}
}

// flushCredits 把各流已写入本地连接的累计字节数回报给对端。
// 这是流级流控的唯一来源：对端据此决定还能往该流塞多少数据。
func (s *Session) flushCredits() {
	s.mu.Lock()
	if s.closed || s.transport == nil {
		s.mu.Unlock()
		return
	}
	streams := make([]*Stream, 0, len(s.streams))
	for _, st := range s.streams {
		streams = append(streams, st)
	}
	force := s.creditDirty
	s.creditDirty = false
	s.mu.Unlock()

	for _, st := range streams {
		consumed, ok := st.creditValue(force)
		if !ok {
			continue
		}
		connID, value := st.id, consumed
		if err := s.sendControl(CmdCredit, func(w io.Writer) error {
			return PackBodyCredit(w, connID, value)
		}); err != nil {
			return
		}
		st.commitCredit(value)
	}
}

// checkStalled 在对端长时间不确认已写出的帧时丢弃当前隧道连接。
// 半开连接（对端已消失但本端仍能写入）不会自行报错，需要靠这里兜底。
func (s *Session) checkStalled() {
	s.mu.Lock()
	if s.closed || s.transport == nil || s.baseSeq >= s.cursor {
		s.mu.Unlock()
		return
	}
	t, idle := s.transport, time.Since(s.lastAck)
	pending := s.cursor - s.baseSeq
	s.mu.Unlock()

	if idle > stallTimeout {
		s.logf("no ack for %v with %d unacked frame(s), dropping tunnel connection", idle.Round(time.Second), pending)
		s.failTransport(t, ErrTransportStalled)
	}
}

func (s *Session) kickAck() {
	select {
	case s.ackCh <- struct{}{}:
	default:
	}
}

// sendControl 发送一个带外帧（不占序号、不参与重传）。
// 每个带外帧都是一次完整的写入，因此不会与发送队列的帧交错破坏字节流。
func (s *Session) sendControl(cmd Cmd, pack func(io.Writer) error) error {
	buf := &bytes.Buffer{}
	if err := PackHeader(buf, cmd); err != nil {
		return err
	}
	if pack != nil {
		if err := pack(buf); err != nil {
			return err
		}
	}

	s.mu.Lock()
	t := s.transport
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ErrSessionClosed
	}
	if t == nil {
		return ErrTransportClosed
	}
	if err := t.write(buf.Bytes()); err != nil {
		s.failTransport(t, err)
		return err
	}
	return nil
}

func (s *Session) sendAck() {
	s.mu.Lock()
	seq, t, gen := s.applied, s.transport, s.gen
	if s.closed || t == nil || seq <= s.acked {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	frame := &bytes.Buffer{}
	_ = PackHeader(frame, CmdAck)
	_ = PackBodyAck(frame, seq)
	if err := t.write(frame.Bytes()); err != nil {
		s.failTransport(t, err)
		return
	}

	// 只有仍然写在同一条连接上才算“已回报”；否则新连接要重新通告，
	// 不然对端会以为本端已确认而永远等不到，进而误判停滞。
	s.mu.Lock()
	if s.gen == gen && s.transport == t && seq > s.acked {
		s.acked = seq
	}
	s.mu.Unlock()
}

// onAck 处理对端的收妥确认，丢弃已送达的帧（重传时不必再发）
func (s *Session) onAck(seq uint64) {
	s.mu.Lock()
	s.lastAck = time.Now()
	if seq > s.nextSeq {
		seq = s.nextSeq
	}
	for len(s.outQ) > 0 && s.outQ[0].seq < seq {
		f := s.outQ[0]
		s.outQ = s.outQ[1:]
		s.baseSeq = f.seq + 1
		if s.outBytes >= len(f.data) {
			s.outBytes -= len(f.data)
		} else {
			s.outBytes = 0
		}
	}
	s.cond.Broadcast()
	s.mu.Unlock()
}

// onCredit 处理对端回报的流接收窗口
func (s *Session) onCredit(connID, consumed int64) {
	st, ok := s.Stream(connID)
	if !ok {
		return
	}
	st.onCredit(consumed)
}

// ServeConn 使用一条隧道连接收发数据，阻塞到该连接失效。
// 返回握手是否成功，以及连接失效的原因。
func (s *Session) ServeConn(ctx context.Context, conn tun.Conn) (handshakeOK bool, err error) {
	return s.serveConn(ctx, conn, nil)
}

// ServeConnWithPeer 用一条已经读过 CmdHello 的连接服务会话。
// peerID 是拨号方的会话 ID，由监听方分派连接时确定。
func (s *Session) ServeConnWithPeer(ctx context.Context, conn tun.Conn, peerID int64) (handshakeOK bool, err error) {
	return s.serveConn(ctx, conn, func(c tun.Conn) error {
		if err := s.replyHello(c); err != nil {
			return err
		}
		s.adoptPeer(peerID)
		return nil
	})
}

// serveConn 是连接服务的共用骨架，handshake 为 nil 时按本端角色执行标准握手
func (s *Session) serveConn(ctx context.Context, conn tun.Conn, handshake func(tun.Conn) error) (handshakeOK bool, err error) {
	if s.isClosed() {
		return false, ErrSessionClosed
	}
	// 连接装饰必须在建立 transport 之前完成：握手、序号帧、带外帧都要走同一条装饰后的连接。
	// 否则会出现“握手已加密、数据帧反而走原始连接”的半加密状态。
	if s.opts.wrapConn != nil {
		conn = s.opts.wrapConn(conn)
	}

	t := &transport{conn: conn, done: make(chan struct{}), deadCh: make(chan struct{})}
	defer func() {
		t.close()
		s.detach(t)
		close(t.done)
		if err != nil && err != ErrTransportClosed && err != ErrSessionClosed && ctx.Err() == nil {
			s.logf("tunnel connection closed: %v", err)
		}
	}()

	s.connMu.Lock()
	switch {
	case handshake != nil:
		err = handshake(conn)
	case s.opts.isDialer:
		err = s.handshakeDialer(conn)
	default:
		err = s.handshakeListener(conn)
	}
	if err != nil {
		s.connMu.Unlock()
		return false, err
	}
	s.attach(t)
	s.connMu.Unlock()

	// ctx 结束时关闭连接，否则阻塞中的读会让会话无法退出
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			t.close()
		case <-stop:
		}
	}()
	defer close(stop)

	return true, s.readLoop(ctx, t)
}

// handshakeDialer 拨号方：先发送本端会话 ID，再读取对端会话 ID
func (s *Session) handshakeDialer(conn tun.Conn) error {
	buf := &bytes.Buffer{}
	if err := PackHeader(buf, CmdHello); err != nil {
		return err
	}
	if err := PackBodyHello(buf, s.id); err != nil {
		return err
	}
	if _, err := conn.Write(buf.Bytes()); err != nil {
		return err
	}

	cmd, err := UnpackHeader(conn)
	if err != nil {
		return err
	}
	if cmd != CmdHelloResult {
		return fmt.Errorf("%w: expect %s, got %s", ErrProtocol, CmdHelloResult, cmd)
	}
	peerID, helloErr, err := UnpackBodyHelloResult(conn)
	if err != nil {
		return err
	}
	if helloErr != nil {
		return helloErr
	}
	s.adoptPeer(peerID)
	return nil
}

// ReadHello 读取拨号方握手帧中的会话 ID。
// 监听方用它先把连接分派到对端对应的会话，再交给该会话服务。
func ReadHello(conn tun.Conn) (peerID int64, err error) {
	cmd, err := UnpackHeader(conn)
	if err != nil {
		return 0, err
	}
	if cmd != CmdHello {
		return 0, fmt.Errorf("%w: expect %s, got %s", ErrProtocol, CmdHello, cmd)
	}
	return UnpackBodyHello(conn)
}

// replyHello 应答拨号方握手，告知本端会话 ID
func (s *Session) replyHello(conn tun.Conn) error {
	buf := &bytes.Buffer{}
	_ = PackHeader(buf, CmdHelloResult)
	_ = PackBodyHelloResult(buf, s.id, nil)
	_, err := conn.Write(buf.Bytes())
	return err
}

// rejectHello 拒绝一条握手（回一个带原因的应答，避免对端干等）
func rejectHello(conn tun.Conn, reason error) error {
	buf := &bytes.Buffer{}
	_ = PackHeader(buf, CmdHelloResult)
	_ = PackBodyHelloResult(buf, 0, reason)
	_, err := conn.Write(buf.Bytes())
	return err
}

// handshakeListener 监听方：读取对端会话 ID 并应答本端会话 ID
func (s *Session) handshakeListener(conn tun.Conn) error {
	peerID, err := ReadHello(conn)
	if err != nil {
		return err
	}
	if err := s.replyHello(conn); err != nil {
		return err
	}
	s.adoptPeer(peerID)
	return nil
}

// adoptPeer 采纳对端会话 ID；与已知会话不同则说明对端重启，丢弃本端的全部流
func (s *Session) adoptPeer(peerID int64) {
	if peerID == 0 {
		return
	}

	var (
		streams  []*Stream
		fresh    bool
		prevPeer int64
	)

	s.mu.Lock()
	if s.peerID == peerID && s.peerID != 0 {
		s.mu.Unlock()
		return
	}
	fresh = true
	prevPeer = s.peerID
	for _, st := range s.streams {
		streams = append(streams, st)
	}
	s.streams = make(map[int64]*Stream)
	s.outQ = nil
	s.outBytes = 0
	s.baseSeq, s.nextSeq, s.cursor = 0, 0, 0
	s.applied, s.acked, s.ackTarget = 0, 0, 0
	s.peerID = peerID
	s.gen++
	s.mu.Unlock()

	for _, st := range streams {
		st.abandon()
	}
	if fresh {
		s.logf("peer session %d -> %d, %d stream(s) discarded", prevPeer, peerID, len(streams))
		if s.opts.onPeerFresh != nil {
			s.opts.onPeerFresh()
		}
	}
}

// attach 切换到新的隧道连接，并从队列起点重传未确认的数据
func (s *Session) attach(t *transport) {
	s.mu.Lock()
	old := s.transport
	s.transport = t
	s.gen++
	// 从队列起点重传：队列里都是对端尚未确认的帧
	s.cursor = s.baseSeq
	// 旧连接上的确认与窗口可能随断线丢失，新连接上要重新通告
	s.acked = 0
	s.creditDirty = true
	s.lastAck = time.Now()
	s.lastRead = time.Now()
	s.mu.Unlock()

	if old != nil && old != t {
		old.close()
		select {
		case <-old.done:
		case <-time.After(attachWait):
			s.logf("previous tunnel connection did not exit in %v", attachWait)
		}
	}

	s.cond.Broadcast()
	s.kickAck()
}

// detach 连接失效时清理当前连接
func (s *Session) detach(t *transport) {
	s.mu.Lock()
	if s.transport == t {
		s.transport = nil
	}
	s.mu.Unlock()
	s.cond.Broadcast()
}

// pushAbort 返回一个在“当前应用帧的隧道连接失效”时关闭的通道。
// 只能在 apply 的调用栈内使用（由 applyMu 保护）。
func (s *Session) pushAbort() <-chan struct{} {
	if s.applyTun == nil {
		return nil
	}
	return s.applyTun.deadCh
}

// readLoop 读取并应用入站帧
func (s *Session) readLoop(ctx context.Context, t *transport) error {
	for {
		cmd, err := UnpackHeader(t.conn)
		if err != nil {
			return err
		}
		s.markActive()

		if cmd.IsOutOfBand() {
			switch cmd {
			case CmdAck:
				seq, err := UnpackBodyAck(t.conn)
				if err != nil {
					return err
				}
				s.onAck(seq)
			case CmdCredit:
				connID, consumed, err := UnpackBodyCredit(t.conn)
				if err != nil {
					return err
				}
				s.onCredit(connID, consumed)
			default:
				return fmt.Errorf("%w: unexpected %s", ErrProtocol, cmd)
			}
			continue
		}

		seq, bodyLen, err := UnpackFrameRest(t.conn)
		if err != nil {
			return err
		}
		if err := s.apply(ctx, t, seq, cmd, bodyLen); err != nil {
			return err
		}
	}
}

// apply 按序应用一帧；重复帧丢弃，缺帧视为协议错误（重连后由对端重传补齐）
func (s *Session) apply(ctx context.Context, t *transport, seq uint64, cmd Cmd, bodyLen int) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	s.applyTun = t
	defer func() { s.applyTun = nil }()

	if t.dead.Load() {
		// 连接已被取代，剩余帧由新连接重传
		return ErrTransportClosed
	}

	s.mu.Lock()
	applied := s.applied
	s.mu.Unlock()

	if seq < applied {
		if _, err := io.CopyN(io.Discard, t.conn, int64(bodyLen)); err != nil {
			return err
		}
		// 重传的重复帧：仍然要回一次确认，让对端尽快丢弃已送达的帧并释放发送预算
		s.kickAck()
		return nil
	}
	if seq > applied {
		return fmt.Errorf("%w: frame gap, got seq %d, want %d", ErrProtocol, seq, applied)
	}

	body := make([]byte, bodyLen)
	if _, err := io.ReadFull(t.conn, body); err != nil {
		return err
	}
	if h := s.opts.handler; h != nil {
		h.HandleFrame(ctx, cmd, body)
	}

	s.mu.Lock()
	s.applied = seq + 1
	s.mu.Unlock()

	s.kickAck()
	return nil
}

// ServeDial 反复拨号以维持会话，直到 ctx 结束或连续重连失败次数超限
func (s *Session) ServeDial(ctx context.Context, dial func(context.Context) (tun.Conn, error)) error {
	var fails int
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.isClosed() {
			return ErrSessionClosed
		}

		var (
			ok      bool
			err     error
			attempt int
		)
		conn, dialErr := dial(ctx)
		if dialErr != nil {
			err = dialErr
		} else {
			ok, err = s.ServeConn(ctx, conn)
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if s.isClosed() {
			return ErrSessionClosed
		}

		if ok {
			fails = 0
			s.logf("tunnel disconnected: %v, reconnecting", err)
		} else {
			fails++
			attempt = fails - 1
			s.logf("tunnel reconnect failed (%d/%d): %v", fails, s.opts.retry.Retries, err)
			if s.opts.retry.exhausted(fails) {
				return fmt.Errorf("%w: %v", ErrRetriesExhausted, err)
			}
		}
		if !sleepCtx(ctx, s.opts.retry.delay(attempt)) {
			return ctx.Err()
		}
	}
}

// connResult 是一次 ServeConn 的结果
type connResult struct {
	ok  bool
	err error
}

// preemptTransport 关闭当前隧道连接，让阻塞中的读写尽快返回
func (s *Session) preemptTransport() {
	s.mu.Lock()
	t := s.transport
	s.mu.Unlock()
	if t != nil {
		t.close()
	}
}

// Close 关闭会话：关闭隧道连接与所有流
func (s *Session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	t := s.transport
	s.transport = nil
	streams := make([]*Stream, 0, len(s.streams))
	for _, st := range s.streams {
		streams = append(streams, st)
	}
	s.streams = make(map[int64]*Stream)
	s.outQ = nil
	s.outBytes = 0
	s.mu.Unlock()

	close(s.done)
	s.cond.Broadcast()
	if t != nil {
		t.close()
	}
	for _, st := range streams {
		st.abandon()
	}
	s.wg.Wait()
	return nil
}

// sleepCtx 等待 d，ctx 结束时提前返回 false
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// timerC 把可能为 nil 的定时器转换为通道
func timerC(t *time.Timer) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}
