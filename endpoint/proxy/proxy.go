package proxy

import (
	"context"
	"fmt"
	"io"
	"log"
	"sync"

	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/tun"
)

// Proxy for proxying remote tcp server to local address
type Proxy struct {
	opts Options
}

// New create a new proxy
func New(opts ...Option) *Proxy {
	opt := newOptions(opts...)
	return &Proxy{
		opts: *opt,
	}
}

// wrapTun 为隧道连接加上加密与流量统计
func (p *Proxy) wrapTun(conn tun.Conn) tun.Conn {
	opts := &p.opts

	var tunr io.Reader = conn
	var tunw io.Writer = conn
	if crypt := opts.tunCrypt; crypt != nil {
		tunr = crypt.NewDecoder(conn)
		tunw = crypt.NewEncoder(conn)
	}
	if counter := opts.downloadCounter; counter != nil {
		tunr = &counterReader{r: tunr, c: counter}
	}
	if counter := opts.uploadCounter; counter != nil {
		tunw = &counterWriter{w: tunw, c: counter}
	}
	return common.NewTransportConn(conn, tunr, tunw)
}

// Serve starts proxy
func (p *Proxy) Serve(ctx context.Context) error {
	opts := &p.opts

	isDialer := opts.tunClient != nil
	if !isDialer && opts.tunServer == nil {
		return fmt.Errorf("neither tunnel client nor server is configured")
	}
	if len(opts.listenAddr) == 0 && len(opts.executeArgs) == 0 {
		return fmt.Errorf("invalid options")
	}

	if !isDialer {
		// 反向模式：本地监听只创建一次，隧道断线重连期间本地连接保持存活。
		// 同一时刻只服务一个 agent，陌生的对端会被拒绝，避免互相顶掉。
		front := &frontend{p: p, ctx: ctx}
		srv, lnErr, err := front.listenLocal()
		if err != nil {
			return err
		}
		defer srv.Close()

		log.Println("start tun server (reverse mode)")
		defer log.Println("tun server exit")
		return serveWithListener(ctx, lnErr, func(ctx context.Context) error {
			return p.serveSessions(ctx, front)
		})
	}

	// 正向模式：proxy 主动连一个 agent，只维护一个会话
	var handler *proxyHandler
	sess := common.NewSession(
		common.WithIsDialer(true),
		common.WithBufferSize(opts.bufferSize),
		common.WithRetry(opts.retry),
		common.WithTransportWrapper(p.wrapTun),
		common.WithHandlerNewer(func(s *common.Session) (common.FrameHandler, func()) {
			handler = newProxyHandler(p, nil, s)
			return handler, handler.onPeerFresh
		}),
	)
	defer sess.Close()

	var lnErr <-chan error // 不监听本地端口时为 nil，永不就绪
	if len(opts.listenAddr) > 0 {
		srv, failed, err := handler.listenLocal()
		if err != nil {
			return err
		}
		defer srv.Close()
		lnErr = failed
	}

	log.Println("start tun client")
	defer log.Println("tun client exit")
	return serveWithListener(ctx, lnErr, func(ctx context.Context) error {
		return sess.ServeDial(ctx, opts.tunClient.Dial)
	})
}

// serveSessions 在反向模式下服务 agent 的隧道连接
func (p *Proxy) serveSessions(ctx context.Context, front *frontend) error {
	opts := &p.opts
	return common.ServeSessions(ctx, opts.tunServer, common.ServeOptions{
		Retry:          opts.retry,
		BufferSize:     opts.bufferSize,
		AcceptNewPeers: false,
		WrapConn:       p.wrapTun,
		PeerOptions: func() []common.SessionOption {
			return []common.SessionOption{
				common.WithHandlerNewer(func(sess *common.Session) (common.FrameHandler, func()) {
					h := newProxyHandler(p, front, sess)
					front.use(h)
					return h, h.onPeerFresh
				}),
			}
		},
	})
}

// frontend 把本地监听与「当前对端会话的处理器」解耦。
// 本地监听只创建一次，对端重启后处理器会被替换，监听端口保持不变。
type frontend struct {
	p   *Proxy
	ctx context.Context

	mu sync.Mutex
	h  *proxyHandler
}

// use 切换当前对端会话的处理器
func (f *frontend) use(h *proxyHandler) {
	f.mu.Lock()
	f.h = h
	f.mu.Unlock()
}

// current 取当前处理器
func (f *frontend) current() *proxyHandler {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h
}
