package cmd

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/spf13/cobra"
	"github.com/tutils/tnet/counter/period"
	"github.com/tutils/tnet/crypt/xor"
	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/endpoint/proxy"
	"github.com/tutils/tnet/tun"
)

// proxyCmd represents the proxy command
var proxyCmd = &cobra.Command{
	Use:   "proxy",
	Short: "TCP tunnel proxy",
	Long: `Start TCP tunnel proxy, For example:
  tnet proxy --listen=0.0.0.0:56080 --connect=127.0.0.1:3128 --tunnel-connect=ws://123.45.67.89:8080/stream --crypt-key=816559
  tnet proxy --tunnel-listen=ws://0.0.0.0:8080/stream --connect=127.0.0.1:3128 --crypt-key=816559`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if tunClientConnectAddress != "" && tunServerListenAddress != "" {
			return fmt.Errorf("cannot specify both --tunnel-connect and --tunnel-listen")
		}
		if tunClientConnectAddress == "" && tunServerListenAddress == "" {
			return fmt.Errorf("must specify either --tunnel-connect or --tunnel-listen")
		}

		var epOpt proxy.Option
		var p *proxy.Proxy
		if tunClientConnectAddress != "" {
			// Normal mode: proxy actively connects to agent
			epOpt = proxy.WithTunClient(
				tun.NewClient(
					tun.WithConnectAddress(tunClientConnectAddress),
				),
			)
		} else {
			// Reverse mode: proxy waits for agent to connect
			epOpt = proxy.WithTunServer(
				tun.NewServer(
					tun.WithListenAddress(tunServerListenAddress),
				),
			)
		}

		p = proxy.New(
			epOpt,
			proxy.WithListenAddress(listenAddress),
			proxy.WithConnectAddress(connectAddress),
			proxy.WithConnectPTY(executeArgs),
			proxy.WithRawPTYMode(rawPTYMode),
			proxy.WithTunCrypt(xor.NewCrypt(xorCryptSeed)),
			proxy.WithDownloadCounter(period.NewPeriodCounter(time.Second)),
			proxy.WithUploadCounter(period.NewPeriodCounter(time.Second)),
			proxy.WithDumpDir(dumpDir),
			proxy.WithBufferSize(tunBufferSize),
			proxy.WithRetryPolicy(common.NewRetryPolicy(tunReconnectRetries, tunReconnectInterval, tunReconnectTimeout)),
		)

		// backoff
		var tempDelay time.Duration
		for {
			// Create a new context for each Serve call
			ctx := context.Background()
			err := p.Serve(ctx)
			if err == nil {
				// 正常结束（例如监听端被关闭）时避免空转
				time.Sleep(time.Second)
				continue
			}
			if tempDelay == 0 {
				tempDelay = 5 * time.Millisecond
			} else {
				tempDelay *= 2
			}
			if max := 1 * time.Second; tempDelay > max {
				tempDelay = max
			}
			log.Println(err)
			time.Sleep(tempDelay)
		}
	},
}

var (
	listenAddress  string
	connectAddress string
	executeArgs    []string
	rawPTYMode     bool
	dumpDir        string
)

func init() {
	rootCmd.AddCommand(proxyCmd)

	// Here you will define your flags and configuration settings.

	// Cobra supports Persistent Flags which will work for this command
	// and all subcommands, e.g.:
	// proxyCmd.PersistentFlags().String("foo", "", "A help for foo")

	// Cobra supports local flags which will only run when this command
	// is called directly, e.g.:
	// proxyCmd.Flags().BoolP("toggle", "t", false, "Help message for toggle")
	flags := proxyCmd.Flags()
	flags.StringVarP(&listenAddress, "listen", "l", "", "proxy listen address")
	flags.StringVarP(&connectAddress, "connect", "c", "", "agent connect address")
	flags.StringSliceVarP(&executeArgs, "execute", "e", nil, "agent execute command")
	flags.BoolVarP(&rawPTYMode, "raw-pty", "r", false, "agent execute command in raw pty mode")
	flags.StringVarP(&tunClientConnectAddress, "tunnel-connect", "", "", "tunnel client connect address")
	flags.StringVarP(&tunServerListenAddress, "tunnel-listen", "", "", "tunnel server listening address (for reverse mode)")
	flags.Int64VarP(&xorCryptSeed, "crypt-key", "k", defaultXorCryptSeed, "crypt key")
	flags.StringVarP(&dumpDir, "dump-dir", "d", "", "dump traffic to files in this directory")
	flags.IntVarP(&tunReconnectRetries, "tun-reconnect-retries", "", common.DefaultReconnectRetries, "close both sides after this many consecutive tunnel reconnect failures, <=0 for no count limit")
	flags.DurationVarP(&tunReconnectInterval, "tun-reconnect-interval", "", common.DefaultReconnectInterval, "initial interval between tunnel reconnect attempts")
	flags.DurationVarP(&tunReconnectTimeout, "tun-reconnect-timeout", "", common.DefaultReconnectTimeout, "close both sides after the tunnel has been down this long, <=0 for no time limit")
	flags.IntVarP(&tunBufferSize, "tun-buffer-size", "", common.DefaultBufferSize, "max unconsumed bytes per stream direction; the smaller value of both ends is used")

	proxyCmd.MarkFlagsMutuallyExclusive("tunnel-connect", "tunnel-listen")
	proxyCmd.MarkFlagsOneRequired("tunnel-connect", "tunnel-listen")

	proxyCmd.MarkFlagsRequiredTogether("listen", "connect")

	proxyCmd.MarkFlagsMutuallyExclusive("listen", "execute")
	proxyCmd.MarkFlagsOneRequired("listen", "execute")
}
