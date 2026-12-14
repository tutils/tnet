package common

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/tutils/tnet/tun"
)

// ServeOptions 是隧道监听端的选项
type ServeOptions struct {
	// Retry 是重连策略（每一条对端会话各自计数）
	Retry RetryPolicy
	// BufferSize 是每条流单方向的窗口上限
	BufferSize int
	// AcceptNewPeers 为 true 时每个新的对端会话都独立服务，
	// 因此同一个监听端可以同时被多个拨号方使用（一个 agent 对多个 proxy）。
	// 为 false 时同一时刻只服务一个对端，陌生对端会被拒绝。
	AcceptNewPeers bool
	// WrapConn 在读取握手之前装饰连接（解密、统计等）。
	// 因为监听方要先读握手才能分派会话，装饰必须早于分派完成。
	WrapConn func(tun.Conn) tun.Conn
	// PeerOptions 为每个新对端会话生成额外选项（帧处理器等）。
	// 每次调用都应返回一套独立的选项。
	PeerOptions func() []SessionOption
}

// peerSession 是一个对端（拨号方）对应的会话及其监督循环
type peerSession struct {
	id       int64
	sess     *Session
	incoming chan peerConn
	retire   func()
}

// peerConn 是一条已读过握手的连接及对端的握手参数
type peerConn struct {
	conn  tun.Conn
	hello Hello
}

// offer 交出一条新连接，只保留最新的一条
func (p *peerSession) offer(conn tun.Conn, hello Hello) {
	for {
		select {
		case stale := <-p.incoming:
			_ = stale.conn.Close()
			continue
		default:
		}
		break
	}
	select {
	case p.incoming <- peerConn{conn: conn, hello: hello}:
	default:
		_ = conn.Close()
	}
}

// ServeSessions 在隧道服务端上按对端会话 ID 分派连接，为每个对端维护一个独立会话。
//
// 这解决了「一个 agent 被多个 proxy 连接」的问题：不同的 proxy 有各自的会话 ID，
// 各自拥有独立的流、序号与接收窗口，互不干扰；同一个 proxy 断线重连时仍复用原来的会话，
// 因此本地连接与缓冲的数据都能续上。
func ServeSessions(ctx context.Context, srv tun.Server, o ServeOptions) error {
	if o.BufferSize <= 0 {
		o.BufferSize = DefaultBufferSize
	}
	if o.Retry.Interval <= 0 {
		o.Retry.Interval = DefaultReconnectInterval
	}
	if o.Retry.MaxInterval <= 0 {
		o.Retry.MaxInterval = DefaultReconnectMaxInterval
	}

	connCh := make(chan tun.Conn, 16)
	srvCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	srvErr := make(chan error, 1)
	go func() {
		srvErr <- srv.ListenAndServe(srvCtx, tun.HandlerFunc(func(ctx context.Context, conn tun.Conn) {
			select {
			case connCh <- conn:
			case <-ctx.Done():
				_ = conn.Close()
			default:
				log.Printf("too many pending tunnel connections, dropping one")
				_ = conn.Close()
			}
		}))
	}()

	var (
		mu        sync.Mutex
		peers     = make(map[int64]*peerSession)
		pending   = make(map[tun.Conn]struct{}) // 正在握手、尚未分派的连接
		shutdown  bool
		handshake sync.WaitGroup
	)

	// remove 移除一个对端会话（由它的监督循环在退出时调用）
	remove := func(id int64) {
		mu.Lock()
		delete(peers, id)
		mu.Unlock()
	}

	// closeAll 关闭全部对端会话与未分派的连接
	closeAll := func() {
		mu.Lock()
		shutdown = true
		all := make([]*peerSession, 0, len(peers))
		for _, p := range peers {
			all = append(all, p)
		}
		peers = make(map[int64]*peerSession)
		waiting := make([]tun.Conn, 0, len(pending))
		for c := range pending {
			waiting = append(waiting, c)
		}
		mu.Unlock()

		for _, c := range waiting {
			_ = c.Close()
		}
		for _, p := range all {
			_ = p.sess.Close()
		}
	}

	// dispatch 读取握手并决定这条连接属于哪个对端会话
	dispatch := func(raw tun.Conn) {
		defer handshake.Done()

		// 连接装饰（解密等）必须先于握手
		conn := raw
		if o.WrapConn != nil {
			conn = o.WrapConn(raw)
		}

		hello, err := ReadHello(conn)
		if err != nil {
			log.Printf("tunnel handshake failed: %v", err)
			mu.Lock()
			delete(pending, raw)
			mu.Unlock()
			_ = conn.Close()
			return
		}

		var (
			newPeer  *peerSession
			stranger *peerSession // 单对端模式下需要让位的旧对端
			reject   error
		)

		peerID := hello.SessionID
		mu.Lock()
		delete(pending, raw)
		if shutdown {
			mu.Unlock()
			_ = conn.Close()
			return
		}
		p := peers[peerID]
		if p == nil {
			if !o.AcceptNewPeers && len(peers) > 0 {
				// 只服务一个对端：现有对端还有活跃连接时拒绝，
				// 已经断开时视为对端重启，让出位置给新会话。
				for id, cur := range peers {
					if cur.sess.HasTransport() {
						reject = ErrPeerBusy
						break
					}
					delete(peers, id)
					stranger = cur
				}
			}
			if reject == nil {
				p = newPeerSession(peerID, &o)
				p.retire = func() { remove(peerID) }
				peers[peerID] = p
				newPeer = p
			}
		}
		mu.Unlock()

		if reject != nil {
			log.Printf("tunnel peer %d rejected: %v", peerID, reject)
			_ = rejectHello(conn, reject)
			_ = conn.Close()
			return
		}
		if stranger != nil {
			log.Printf("previous tunnel peer %d is gone, switching to peer %d", stranger.id, peerID)
			_ = stranger.sess.Close()
		}
		if newPeer != nil {
			log.Printf("new tunnel peer %d, serving it in its own session", peerID)
			go newPeer.serve(ctx, o)
		}
		p.offer(conn, hello)
	}

	var runErr error
loop:
	for {
		select {
		case <-ctx.Done():
			runErr = ctx.Err()
			break loop
		case err := <-srvErr:
			if err != nil {
				runErr = err
			}
			break loop
		case conn := <-connCh:
			mu.Lock()
			if shutdown {
				mu.Unlock()
				_ = conn.Close()
				continue
			}
			pending[conn] = struct{}{}
			mu.Unlock()

			handshake.Add(1)
			go dispatch(conn)
		}
	}

	closeAll()
	handshake.Wait()

	mu.Lock()
	defer mu.Unlock()
	return runErr
}

// newPeerSession 为一个对端创建独立会话
func newPeerSession(peerID int64, o *ServeOptions) *peerSession {
	opts := []SessionOption{
		WithIsDialer(false),
		WithBufferSize(o.BufferSize),
		WithRetry(o.Retry),
	}
	if o.PeerOptions != nil {
		opts = append(opts, o.PeerOptions()...)
	}
	return &peerSession{
		id:       peerID,
		sess:     NewSession(opts...),
		incoming: make(chan peerConn, 1),
	}
}

// waitDone 有界地等待一次 ServeConn 收尾，返回是否在超时前结束
func waitDone(done <-chan connResult, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// serve 监督一个对端会话：等待重连、接管新连接、在断线过久或连续失败过多后放弃
func (p *peerSession) serve(ctx context.Context, o ServeOptions) {
	defer func() {
		_ = p.sess.Close()
		if p.retire != nil {
			p.retire()
		}
	}()

	// 一次“等待重连”的窗口：拨号方本就在按指数退避重连，
	// 用最大退避间隔作为窗口，才不会把正常的重连等到超时。
	waitTimeout := o.Retry.MaxInterval
	if waitTimeout < o.Retry.Interval {
		waitTimeout = o.Retry.Interval
	}

	var (
		fails     int
		downSince = time.Now()
	)
	for {
		var pc peerConn
		timer := time.NewTimer(waitTimeout)
		select {
		case pc = <-p.incoming:
			timer.Stop()
		case <-p.sess.Done():
			timer.Stop()
			return
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			fails++
			downFor := time.Since(downSince)
			log.Printf("tunnel peer %d: waiting for reconnect (%s)", p.id, o.Retry.progress(fails, downFor))
			if o.Retry.exhausted(fails, downFor) {
				log.Printf("tunnel peer %d: giving up, connections of this peer are closed", p.id)
				return
			}
			continue
		}

		serveConn := func(c peerConn) chan connResult {
			out := make(chan connResult, 1)
			go func() {
				ok, err := p.sess.ServeConnWithPeer(ctx, c.conn, c.hello)
				out <- connResult{ok: ok, err: err}
			}()
			return out
		}
		done := serveConn(pc)

		var (
			result    connResult
			preempted bool
		)
	wait:
		for {
			select {
			case result = <-done:
				break wait
			case next := <-p.incoming:
				log.Printf("tunnel peer %d: new connection replaces the current one", p.id)
				p.sess.preemptTransport()
				if !waitDone(done, preemptTimeout) {
					log.Printf("tunnel peer %d: previous connection did not exit in %v", p.id, preemptTimeout)
				}
				preempted = true
				done = serveConn(next)
			case <-p.sess.Done():
				p.sess.preemptTransport()
				waitDone(done, preemptTimeout)
				return
			case <-ctx.Done():
				p.sess.preemptTransport()
				waitDone(done, preemptTimeout)
				return
			}
		}

		if ctx.Err() != nil || p.sess.isClosed() {
			return
		}
		if preempted || result.ok {
			fails = 0
			downSince = time.Now()
			if !preempted {
				log.Printf("tunnel peer %d disconnected: %v, waiting for reconnect", p.id, result.err)
			}
			continue
		}
		fails++
		downFor := time.Since(downSince)
		log.Printf("tunnel peer %d connection rejected (%s): %v", p.id, o.Retry.progress(fails, downFor), result.err)
		if o.Retry.exhausted(fails, downFor) {
			return
		}
	}
}
