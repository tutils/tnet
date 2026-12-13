package common

import (
	"io"

	"github.com/tutils/tnet/tun"
)

// transportConn 用自定义 reader/writer 覆盖隧道连接的数据通道
// （用于加密、流量统计等装饰，不改变连接本身的生命周期）
type transportConn struct {
	tun.Conn
	r io.Reader
	w io.Writer
}

var _ tun.Conn = &transportConn{}

// NewTransportConn 用 r、w 替换 conn 的读写通道
func NewTransportConn(conn tun.Conn, r io.Reader, w io.Writer) tun.Conn {
	return &transportConn{
		Conn: conn,
		r:    r,
		w:    w,
	}
}

func (c *transportConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *transportConn) Write(p []byte) (int, error) {
	return c.w.Write(p)
}
