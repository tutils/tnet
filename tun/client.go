package tun

import "context"

// Client is tunnel client
type Client interface {
	// Dial opens a single tunnel connection
	Dial(ctx context.Context) (Conn, error)
}

// default client
var (
	NewClient = newWsClient
)
