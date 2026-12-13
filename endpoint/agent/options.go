package agent

import (
	"github.com/tutils/tnet/crypt"
	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/tun"
)

// Options is the options of endpoint
type Options struct {
	tunServer      tun.Server // for normal mode
	tunClient      tun.Client // for reverse mode
	tunCrypt       crypt.Crypt
	enabledExecute bool
	bufferSize     int
	retry          common.RetryPolicy
}

// Option is option setter for agent
type Option func(opts *Options)

func newOptions(opts ...Option) *Options {
	opt := &Options{}
	for _, o := range opts {
		o(opt)
	}
	return opt
}

// WithTunServer sets tunnel server opt for normal mode
func WithTunServer(server tun.Server) Option {
	return func(opts *Options) {
		opts.tunServer = server
	}
}

// WithTunClient sets tunnel client opt for reverse mode
func WithTunClient(client tun.Client) Option {
	return func(opts *Options) {
		opts.tunClient = client
	}
}

// WithBufferSize sets the max buffer size of one stream direction opt
func WithBufferSize(size int) Option {
	return func(opts *Options) {
		opts.bufferSize = size
	}
}

// WithRetryPolicy sets the tunnel reconnect policy opt
func WithRetryPolicy(policy common.RetryPolicy) Option {
	return func(opts *Options) {
		opts.retry = policy
	}
}

// WithTunCrypt sets tunnel crypt opt
func WithTunCrypt(crypt crypt.Crypt) Option {
	return func(opts *Options) {
		opts.tunCrypt = crypt
	}
}

// WithEnabledExecute sets enabled execute opt
func WithEnabledExecute(enabled bool) Option {
	return func(opts *Options) {
		opts.enabledExecute = enabled
	}
}
