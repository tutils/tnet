package tun

import (
	"context"
	"io"
)

// Addr is tunnel address
type Addr interface {
	String() string
}

// Conn is a single tunnel connection (one transport of a session)
type Conn interface {
	io.Reader
	io.Writer
	io.Closer
}

// Handler is tunnel handler, it is called once for every tunnel connection
type Handler interface {
	ServeTun(ctx context.Context, conn Conn)
}

// HandlerFunc adapts a function to Handler
type HandlerFunc func(ctx context.Context, conn Conn)

// ServeTun implements Handler
func (f HandlerFunc) ServeTun(ctx context.Context, conn Conn) {
	f(ctx, conn)
}
