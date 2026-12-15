package tun

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/gorilla/websocket"
)

type wsAddr struct {
	url *url.URL
}

func (a *wsAddr) String() string {
	return a.url.String()
}

func (a *wsAddr) host() string {
	return a.url.Host
}

func (a *wsAddr) uri() string {
	return a.url.RequestURI()
}

func newWsAddr(rawURL string) *wsAddr {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}

	return &wsAddr{
		url: u,
	}
}

var (
	upgrader = websocket.Upgrader{
		ReadBufferSize:  4 << 10,
		WriteBufferSize: 4 << 10,
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
	}
)

// 隧道监听端口的 HTTP 超时，测试中可调小
var (
	wsReadHeaderTimeout = 10 * time.Second
	wsIdleTimeout       = 60 * time.Second
)

var _ Server = &wsServer{}

type wsServer struct {
	opts ServerOptions
}

func (s *wsServer) serveHTTP(h Handler, w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := newWsConn(conn)

	// 连接的所有权交给 handler，由它负责关闭
	h.ServeTun(r.Context(), c)
}

func (s *wsServer) ListenAndServe(ctx context.Context, h Handler) error {
	addr := newWsAddr(s.opts.addr)
	if addr == nil {
		return errors.New("invalid address")
	}
	mux := http.NewServeMux()
	mux.HandleFunc(addr.uri(), func(w http.ResponseWriter, r *http.Request) {
		s.serveHTTP(h, w, r)
	})
	var connID int64
	srv := &http.Server{
		Handler: mux,
		// 不发请求头或空闲不走的连接不能一直占着 fd 与协程。
		// 升级成功后连接被接管，这两个超时不再生效，由 wsConn 自己的读写超时负责。
		ReadHeaderTimeout: wsReadHeaderTimeout,
		IdleTimeout:       wsIdleTimeout,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			connID++
			return context.WithValue(ctx, ConnIDContextKey{}, connID)
		},
	}

	// 先同步监听，绑定失败要立刻返回给调用方
	ln, err := net.Listen("tcp", addr.host())
	if err != nil {
		log.Printf("tun server listen on %s failed: %v", addr.host(), err)
		return err
	}
	log.Printf("tun server listen on %s", ln.Addr().String())

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ln)
	}()

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			return err
		}
	}

	// Shutdown the server gracefully
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	// Shutdown 不会关闭仍被 handler 持有的连接，会话结束时强制关闭
	_ = srv.Close()
	if err == context.DeadlineExceeded {
		err = nil
	}
	return err
}

// ConnIDContextKey is context key of connID
type ConnIDContextKey struct{}

func newWsServer(opts ...ServerOption) Server {
	opt := newServerOptions(opts...)

	s := &wsServer{
		opts: *opt,
	}
	return s
}
