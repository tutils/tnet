package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/tcp"
)

// proxyHandler 处理一个对端会话的本地连接与隧道帧
type proxyHandler struct {
	p     *Proxy
	front *frontend
	sess  *common.Session

	// 正向模式下一条本地连接编号；反向模式由 frontend 统一分配
	connID atomic.Int64

	// 已关闭流的迟到帧日志，只在隧道读协程中使用
	stray common.StrayLog

	ptyOnce sync.Once
}

// newProxyHandler 为一个对端会话创建处理器
func newProxyHandler(p *Proxy, front *frontend, sess *common.Session) *proxyHandler {
	return &proxyHandler{p: p, front: front, sess: sess}
}

// listenLocal 创建本地监听，隧道断线重连不会影响它。
// 监听失败直接返回错误；运行中 accept 出错时，错误从返回的通道送出，
// 由调用方结束本轮 Serve，交给外层重新建立监听。
func (f *frontend) listenLocal() (*tcp.Server, <-chan error, error) {
	opts := &f.p.opts
	ln, err := net.Listen("tcp", opts.listenAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen on %s: %w", opts.listenAddr, err)
	}
	srv := tcp.NewServer(
		tcp.WithListenAddress(opts.listenAddr),
		tcp.WithServerHandler(tcp.NewRawTCPConnHandler(f)),
		tcp.WithServerKeepAlivePeriod(time.Second*15),
		tcp.WithServerKeepAliveCount(3),
	)
	failed := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && err != tcp.ErrServerClosed {
			log.Printf("tcp server exit: %v", err)
			failed <- err
		}
	}()
	log.Printf("tcp server listen on %s", opts.listenAddr)
	return srv, failed, nil
}

// serveWithListener 运行 serve；本地监听意外退出时取消 serve 并返回监听错误。
// 以前监听退出后隧道照常运行，本地端口却再也无法连接，且不会自行恢复。
func serveWithListener(ctx context.Context, lnErr <-chan error, serve func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx) }()
	select {
	case err := <-done:
		return err
	case err := <-lnErr:
		cancel()
		<-done
		return fmt.Errorf("local listener failed: %w", err)
	}
}

// ServeTCP 把本地连接交给当前对端会话处理（反向模式的入口）
func (f *frontend) ServeTCP(ctx context.Context, conn tcp.Conn) {
	h := f.current()
	if h == nil {
		// 还没有 tunnel 对端，无法服务这条连接
		conn.CancelContext()
		conn.AbortPendingRead()
		return
	}
	h.ServeTCP(ctx, conn)
}

// onPeerFresh 对端会话重新建立时重发配置
func (h *proxyHandler) onPeerFresh() {
	opts := &h.p.opts
	if len(opts.listenAddr) > 0 {
		if err := h.sess.Send(common.CmdConfig, nil, func(w io.Writer) error {
			return common.PackBodyConfig(w, opts.connectAddr)
		}); err != nil {
			log.Printf("send CmdConfig err: %v", err)
			return
		}
		log.Printf("Write CmdConfig, connectAddr %s", opts.connectAddr)
		return
	}
	if len(opts.executeArgs) > 0 {
		if err := h.connectPTY(); err != nil {
			log.Printf("send CmdConnectPTY err: %v", err)
		}
	}
}

// listenLocal 在正向模式下由 handler 创建本地监听（此时 frontend 不存在）
func (h *proxyHandler) listenLocal() (*tcp.Server, <-chan error, error) {
	f := &frontend{p: h.p}
	f.h = h
	return f.listenLocal()
}

// ServeTCP 处理一条本地连接，对应会话中的一条流
func (h *proxyHandler) ServeTCP(ctx context.Context, conn tcp.Conn) {
	connID := h.connID.Add(1)
	st := h.sess.OpenStream(connID)
	defer st.Close()

	log.Printf("new proxy connection, connID %d:%d", h.sess.ID(), connID)
	defer log.Printf("proxy connection closed, connID %d:%d", h.sess.ID(), connID)

	if err := h.sess.Send(common.CmdConnect, st, func(w io.Writer) error {
		return common.PackBodyConnect(w, connID)
	}); err != nil {
		log.Printf("send CmdConnect err: %v, connID %d:%d", err, h.sess.ID(), connID)
		return
	}
	log.Printf("Write CmdConnect, connID %d:%d", h.sess.ID(), connID)

	if err := st.WaitConnect(ctx); err != nil {
		log.Printf("connect %s failed, connID %d:%d: %v", h.p.opts.connectAddr, h.sess.ID(), connID, err)
		return
	}

	hooks, closeDump := h.newPipeHooks(connID)
	defer closeDump()

	common.Pipe(ctx, conn, st, hooks)
}

// HandleFrame 处理来自 agent 的帧，在隧道读协程中按序调用
func (h *proxyHandler) HandleFrame(ctx context.Context, cmd common.Cmd, body []byte) error {
	tunID := h.sess.ID()
	r := bytes.NewReader(body)

	switch cmd {
	case common.CmdConnectResult:
		connID, connectResult, err := common.UnpackBodyConnectResult(r)
		if err != nil {
			log.Printf("unpackBodyConnectResult err: %v", err)
			return nil
		}
		log.Printf("Read CmdConnectResult, connID %d:%d, %v", tunID, connID, connectResult)
		st, ok := h.sess.Stream(connID)
		if !ok {
			log.Printf("connID %d:%d not found", tunID, connID)
			return nil
		}
		st.SetConnectResult(connectResult)

	case common.CmdSend:
		connID, data, err := common.UnpackBodySend(r)
		if err != nil {
			log.Printf("unpackBodySend err: %v", err)
			return nil
		}
		if c := h.p.opts.downloadCounter; c != nil {
			log.Printf("Read CmdSend, connID %d:%d, %d bytes, download %s/s",
				tunID, connID, len(data), humanReadable(uint64(c.IncreaceRatePerSec())))
		} else {
			log.Printf("Read CmdSend, connID %d:%d, %d bytes", tunID, connID, len(data))
		}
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

	case common.CmdConnectPTYResult:
		h.handleConnectPTYResult(ctx, r)
	case common.CmdIOPTY:
		h.handleIOPTY(r)
	case common.CmdClosePTY:
		exitCode, err := common.UnpackBodyClosePTY(r)
		if err != nil {
			log.Printf("unpackBodyClosePTY err: %v", err)
			return nil
		}
		log.Printf("Read CmdClosePTY, tunID %d, exitCode %d", tunID, exitCode)
		os.Exit(int(exitCode))

	default:
		log.Printf("unexpected cmd %s", cmd)
	}
	return nil
}

// newPipeHooks 创建流量观测钩子：速度日志，以及可选的 dump 文件
func (h *proxyHandler) newPipeHooks(connID int64) (*common.PipeHooks, func()) {
	tunID := h.sess.ID()
	hooks := &common.PipeHooks{}

	// 上行：本地连接 -> 隧道
	hooks.OnUpload = func(n int) {
		if c := h.p.opts.uploadCounter; c != nil {
			log.Printf("Write CmdSend, connID %d:%d, %d bytes, upload %s/s",
				tunID, connID, n, humanReadable(uint64(c.IncreaceRatePerSec())))
		} else {
			log.Printf("Write CmdSend, connID %d:%d, %d bytes", tunID, connID, n)
		}
	}

	dumpDir := h.p.opts.dumpDir
	if dumpDir == "" {
		return hooks, func() {}
	}
	dumpPath := fmt.Sprintf("%s/%d/%d", dumpDir, tunID, connID)
	if err := os.MkdirAll(dumpPath, 0755); err != nil {
		log.Printf("create dump dir err: %v", err)
		return hooks, func() {}
	}
	writeDump, err := os.Create(dumpPath + "/write.dmp")
	if err != nil {
		log.Printf("create write dump file err: %v", err)
		return hooks, func() {}
	}
	readDump, err := os.Create(dumpPath + "/read.dmp")
	if err != nil {
		log.Printf("create read dump file err: %v", err)
		_ = writeDump.Close()
		return hooks, func() {}
	}
	hooks.Upload = writeDump  // 本地连接 -> 隧道
	hooks.Download = readDump // 隧道 -> 本地连接
	return hooks, func() {
		_ = writeDump.Close()
		_ = readDump.Close()
	}
}
