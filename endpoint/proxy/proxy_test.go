package proxy

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/tutils/tnet/tun"
)

// TestServeReturnsWhenLocalPortTaken 验证本地端口被占用时 Serve 直接返回错误，
// 由外层循环重试，而不是只打一行日志、留下一个没有本地端口的代理。
func TestServeReturnsWhenLocalPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	tunLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tunAddr := tunLn.Addr().String()
	_ = tunLn.Close()

	cases := []struct {
		name string
		opt  Option
	}{
		{"reverse", WithTunServer(tun.NewServer(tun.WithListenAddress("ws://" + tunAddr + "/stream")))},
		{"forward", WithTunClient(tun.NewClient(tun.WithConnectAddress("ws://" + tunAddr + "/stream")))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := New(c.opt, WithListenAddress(ln.Addr().String()), WithConnectAddress("127.0.0.1:1"))
			done := make(chan error, 1)
			go func() { done <- p.Serve(context.Background()) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("Serve returned nil, want listen error")
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("Serve kept running without its local port")
			}
		})
	}
}

// TestServeWithListenerStopsOnListenerFailure 验证本地监听运行中退出时，本轮服务会被结束
func TestServeWithListenerStopsOnListenerFailure(t *testing.T) {
	lnErr := make(chan error, 1)
	cancelled := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveWithListener(context.Background(), lnErr, func(ctx context.Context) error {
			<-ctx.Done()
			close(cancelled)
			return ctx.Err()
		})
	}()

	boom := errors.New("accept: too many open files")
	lnErr <- boom
	select {
	case err := <-done:
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want it to wrap %v", err, boom)
		}
	case <-time.After(time.Second):
		t.Fatalf("serve was not stopped after the local listener failed")
	}
	select {
	case <-cancelled:
	default:
		t.Fatalf("serve context was not cancelled")
	}

	// 没有本地监听（nil 通道）时照常等待 serve 结束
	want := errors.New("serve done")
	if err := serveWithListener(context.Background(), nil, func(context.Context) error { return want }); err != want {
		t.Fatalf("err = %v, want %v", err, want)
	}
}
