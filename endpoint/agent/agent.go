package agent

import (
	"context"
	"fmt"
	"log"

	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/tun"
)

// Agent for connecting remote tcp server
type Agent struct {
	opts Options
}

// New create a new Endpoint
func New(opts ...Option) *Agent {
	opt := newOptions(opts...)
	return &Agent{
		opts: *opt,
	}
}

// wrapTun 为隧道连接加上解密
func (a *Agent) wrapTun(conn tun.Conn) tun.Conn {
	if crypt := a.opts.tunCrypt; crypt != nil {
		return common.NewTransportConn(conn, crypt.NewDecoder(conn), crypt.NewEncoder(conn))
	}
	return conn
}

// Serve starts agent
func (a *Agent) Serve(ctx context.Context) error {
	opts := &a.opts

	isDialer := opts.tunClient != nil
	if !isDialer && opts.tunServer == nil {
		return fmt.Errorf("neither tunnel client nor server is configured")
	}

	// 正向模式：同一个 agent 可以被多个 proxy 同时连接。
	// 每个 proxy 有各自的会话 ID、各自的流与连接，互不干扰，
	// 所以这里按对端分派会话，而不是只维护一个会话。
	if !isDialer {
		log.Println("start tun server")
		defer log.Println("tun server exit")
		return common.ServeSessions(ctx, opts.tunServer, common.ServeOptions{
			Retry:          opts.retry,
			BufferSize:     opts.bufferSize,
			AcceptNewPeers: true,
			WrapConn:       a.wrapTun,
			PeerOptions: func() []common.SessionOption {
				return []common.SessionOption{
					common.WithHandlerNewer(func(sess *common.Session) (common.FrameHandler, func()) {
						h := newAgentHandler(a, ctx, sess)
						return h, h.onPeerFresh
					}),
				}
			},
		})
	}

	// 反向模式：agent 主动连一个 proxy，只维护一个会话
	var handler *agentHandler
	sess := common.NewSession(
		common.WithIsDialer(true),
		common.WithBufferSize(opts.bufferSize),
		common.WithRetry(opts.retry),
		common.WithTransportWrapper(a.wrapTun),
		common.WithHandlerNewer(func(s *common.Session) (common.FrameHandler, func()) {
			handler = newAgentHandler(a, ctx, s)
			return handler, handler.onPeerFresh
		}),
	)
	defer sess.Close()
	defer func() {
		if handler != nil {
			handler.closePTY()
		}
	}()

	log.Println("start tun client (reverse mode)")
	defer log.Println("tun client exit")
	return sess.ServeDial(ctx, opts.tunClient.Dial)
}
