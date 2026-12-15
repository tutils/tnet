package agent

import (
	"bytes"
	"context"
	"io"
	"log"
	"sync"
	"time"

	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/tcp"
)

type streamContextKey struct{}

// agentHandler 处理一个对端会话的隧道帧与到远端服务的连接。
// 每个 proxy 会话各有一个独立的 handler，因此 connectAddr、pty 等状态互不干扰。
type agentHandler struct {
	a    *Agent
	ctx  context.Context
	sess *common.Session

	mu          sync.Mutex
	connectAddr string
	client      *tcp.Client

	ptyMu sync.Mutex
	pty   *ptySession

	// 已关闭流的迟到帧日志，只在隧道读协程中使用
	stray common.StrayLog
}

// newAgentHandler 为一个对端会话创建处理器
func newAgentHandler(a *Agent, ctx context.Context, sess *common.Session) *agentHandler {
	return &agentHandler{a: a, ctx: ctx, sess: sess}
}

// onPeerFresh 对端会话重新建立：本端随旧会话启动的 pty 进程已无人接管
func (h *agentHandler) onPeerFresh() {
	h.closePTY()
}

// setConnectAddr 记录远端服务地址，重复配置忽略
func (h *agentHandler) setConnectAddr(addr string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.connectAddr == addr && h.client != nil {
		return
	}
	h.connectAddr = addr
	h.client = tcp.NewClient(
		tcp.WithConnectAddress(addr),
		tcp.WithClientHandler(tcp.NewRawTCPConnHandler(h)),
		tcp.WithClientKeepAlivePeriod(time.Second*15),
		tcp.WithClientKeepAliveCount(3),
		// 目标不可达时尽快回报失败，否则 proxy 侧的本地连接要挂到系统建连超时（一两分钟）
		tcp.WithClientDialTimeout(dialTimeout),
	)
}

// dialTimeout 是连接远端服务的超时
const dialTimeout = 10 * time.Second

func (h *agentHandler) getClient() *tcp.Client {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.client
}

func (h *agentHandler) connectAddress() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.connectAddr
}

// ServeTCP 与远端服务的连接建立成功后处理双向数据
func (h *agentHandler) ServeTCP(ctx context.Context, conn tcp.Conn) {
	st, ok := ctx.Value(streamContextKey{}).(*common.Stream)
	if !ok {
		log.Printf("stream not found in context")
		return
	}
	tunID := h.sess.ID()
	log.Printf("new agent connection, connID %d:%d", tunID, st.ID())
	defer log.Printf("agent connection closed, connID %d:%d", tunID, st.ID())

	// 挂到所属流上：与该流的数据一起排队，流关闭后不再发送
	if err := h.sess.Send(common.CmdConnectResult, st, func(w io.Writer) error {
		return common.PackBodyConnectResult(w, st.ID(), nil)
	}); err != nil {
		log.Printf("send CmdConnectResult err: %v, connID %d:%d", err, tunID, st.ID())
		return
	}

	common.Pipe(ctx, conn, st, nil)
}

// dial 连接远端服务并把结果回送 proxy
func (h *agentHandler) dial(ctx context.Context, connID int64, st *common.Stream) {
	defer st.Close()

	client := h.getClient()
	if client == nil {
		h.sendConnectResult(ctx, st, connID, errNoConnectAddr)
		return
	}

	connCtx := context.WithValue(ctx, streamContextKey{}, st)
	if err := client.DialAndServe(connCtx); err != nil {
		log.Printf("connect %s failed, connID %d:%d: %v", h.connectAddress(), h.sess.ID(), connID, err)
		h.sendConnectResult(ctx, st, connID, err)
	}
}

func (h *agentHandler) sendConnectResult(ctx context.Context, st *common.Stream, connID int64, connectErr error) {
	if ctx.Err() != nil {
		return
	}
	if err := h.sess.Send(common.CmdConnectResult, st, func(w io.Writer) error {
		return common.PackBodyConnectResult(w, connID, connectErr)
	}); err != nil {
		log.Printf("send CmdConnectResult err: %v, connID %d:%d", err, h.sess.ID(), connID)
	}
}

// HandleFrame 处理来自 proxy 的帧，在隧道读协程中按序调用
func (h *agentHandler) HandleFrame(ctx context.Context, cmd common.Cmd, body []byte) error {
	tunID := h.sess.ID()
	r := bytes.NewReader(body)

	switch cmd {
	case common.CmdConfig:
		connectAddr, err := common.UnpackBodyConfig(r)
		if err != nil {
			log.Printf("unpackBodyConfig err: %v", err)
			return nil
		}
		log.Printf("Read CmdConfig, connectAddr %s", connectAddr)
		h.setConnectAddr(connectAddr)

	case common.CmdConnect:
		connID, err := common.UnpackBodyConnect(r)
		if err != nil {
			log.Printf("unpackBodyConnect err: %v", err)
			return nil
		}
		log.Printf("Read CmdConnect, connID %d:%d", tunID, connID)
		st := h.sess.OpenStream(connID)
		go h.dial(ctx, connID, st)

	case common.CmdSend:
		connID, data, err := common.UnpackBodySend(r)
		if err != nil {
			log.Printf("unpackBodySend err: %v", err)
			return nil
		}
		log.Printf("Read CmdSend, connID %d:%d, %d bytes", tunID, connID, len(data))
		st, ok := h.sess.Stream(connID)
		if !ok {
			h.stray.Add(tunID, connID, len(data), log.Printf)
			return nil
		}
		h.stray.Sweep(tunID, log.Printf)
		if err := st.Push(data); err != nil {
			log.Printf("push data err: %v, connID %d:%d", err, tunID, connID)
			if common.PushRetryable(err) {
				return err
			}
		}

	case common.CmdClose:
		connID, err := common.UnpackBodyClose(r)
		if err != nil {
			log.Printf("unpackBodyClose err: %v", err)
			return nil
		}
		log.Printf("Read CmdClose, connID %d:%d", tunID, connID)
		if st, ok := h.sess.Stream(connID); ok {
			st.MarkRemoteDone()
		}

	case common.CmdConnectPTY:
		h.handleConnectPTY(ctx, r)
	case common.CmdResizePTY:
		width, height, err := common.UnpackBodyResizePTY(r)
		if err != nil {
			log.Printf("unpackBodyResizePTY err: %v", err)
			return nil
		}
		log.Printf("Read CmdResizePTY, tunID %d, size %dx%d", tunID, width, height)
		h.resizePTY(width, height)
	case common.CmdIOPTY:
		data, err := common.UnpackBodyIOPTY(r)
		if err != nil {
			log.Printf("unpackBodyIOPTY err: %v", err)
			return nil
		}
		log.Printf("Read CmdIOPTY, tunID %d, %d bytes", tunID, len(data))
		h.writePTY(data)

	default:
		log.Printf("unexpected cmd %s", cmd)
	}
	return nil
}
