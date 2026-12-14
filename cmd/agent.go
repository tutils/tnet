package cmd

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/spf13/cobra"
	"github.com/tutils/tnet/crypt/xor"
	"github.com/tutils/tnet/endpoint/agent"
	"github.com/tutils/tnet/endpoint/common"
	"github.com/tutils/tnet/tun"
)

// agentCmd represents the agent command
var agentCmd = &cobra.Command{
	Use:   "agent",
	Short: "TCP tunnel agent",
	Long: `Start TCP tunnel agent, For example:
  tnet agent --tunnel-listen=ws://0.0.0.0:8080/stream --crypt-key=816559
  tnet agent --tunnel-connect=ws://proxy-server:8080/stream --crypt-key=816559`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if tunClientConnectAddress != "" && tunServerListenAddress != "" {
			return fmt.Errorf("cannot specify both --tunnel-connect and --tunnel-listen")
		}
		if tunClientConnectAddress == "" && tunServerListenAddress == "" {
			return fmt.Errorf("must specify either --tunnel-connect or --tunnel-listen")
		}
		var epOpt agent.Option
		var a *agent.Agent
		if tunServerListenAddress != "" {
			// Normal mode: agent waits for proxy to connect
			epOpt = agent.WithTunServer(
				tun.NewServer(
					tun.WithListenAddress(tunServerListenAddress),
				),
			)
		} else {
			// Reverse mode: agent actively connects to proxy
			epOpt = agent.WithTunClient(
				tun.NewClient(
					tun.WithConnectAddress(tunClientConnectAddress),
				),
			)
		}

		a = agent.New(
			epOpt,
			agent.WithTunCrypt(xor.NewCrypt(xorCryptSeed)),
			agent.WithEnabledExecute(enabledExecute),
			agent.WithBufferSize(tunBufferSize),
			agent.WithRetryPolicy(common.NewRetryPolicy(tunReconnectRetries, tunReconnectInterval, tunReconnectTimeout)),
		)

		// backoff
		var tempDelay time.Duration
		for {
			// Create a new context for each Serve call
			ctx := context.Background()
			err := a.Serve(ctx)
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
	enabledExecute bool
)

const defaultXorCryptSeed = 98545715754651

func init() {
	rootCmd.AddCommand(agentCmd)

	// Here you will define your flags and configuration settings.

	// Cobra supports Persistent Flags which will work for this command
	// and all subcommands, e.g.:
	// agentCmd.PersistentFlags().String("foo", "", "A help for foo")

	// Cobra supports local flags which will only run when this command
	// is called directly, e.g.:
	flags := agentCmd.Flags()
	flags.BoolVarP(&enabledExecute, "enabled-execute", "e", false, "enable remote command execution (SECURITY WARNING: only use with trusted input)")
	flags.StringVarP(&tunServerListenAddress, "tunnel-listen", "", "", "tunnel server listening address")
	flags.StringVarP(&tunClientConnectAddress, "tunnel-connect", "", "", "tunnel client connect address (for reverse mode)")
	flags.Int64VarP(&xorCryptSeed, "crypt-key", "k", defaultXorCryptSeed, "crypt key")
	flags.IntVarP(&tunReconnectRetries, "tun-reconnect-retries", "", common.DefaultReconnectRetries, "close both sides after this many consecutive tunnel reconnect failures, <=0 for no count limit")
	flags.DurationVarP(&tunReconnectInterval, "tun-reconnect-interval", "", common.DefaultReconnectInterval, "initial interval between tunnel reconnect attempts")
	flags.DurationVarP(&tunReconnectTimeout, "tun-reconnect-timeout", "", common.DefaultReconnectTimeout, "close both sides after the tunnel has been down this long, <=0 for no time limit")
	flags.IntVarP(&tunBufferSize, "tun-buffer-size", "", common.DefaultBufferSize, "max unconsumed bytes per stream direction; the smaller value of both ends is used")

	agentCmd.MarkFlagsMutuallyExclusive("tunnel-connect", "tunnel-listen")
	agentCmd.MarkFlagsOneRequired("tunnel-connect", "tunnel-listen")
}
