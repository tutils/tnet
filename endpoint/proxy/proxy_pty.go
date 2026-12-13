package proxy

import (
	"context"
	"io"
	"log"
	"os"
	"time"

	"github.com/tutils/tnet/endpoint/common"
	"golang.org/x/term"
)

// connectPTY 请求 agent 分配一个 pty 并执行命令
func (h *proxyHandler) connectPTY() error {
	opts := &h.p.opts
	if len(opts.executeArgs) == 0 {
		return nil
	}

	width, height, err := term.GetSize(int(os.Stdin.Fd()))
	if err != nil {
		return err
	}
	if err := h.sess.Send(common.CmdConnectPTY, nil, func(w io.Writer) error {
		return common.PackBodyConnectPTY(w, opts.rawPTYMode, opts.executeArgs, int16(width), int16(height))
	}); err != nil {
		return err
	}
	log.Printf("Write CmdConnectPTY, pty[%dx%d] %v", width, height, opts.executeArgs)
	return nil
}

func (h *proxyHandler) handleConnectPTYResult(ctx context.Context, r io.Reader) {
	connectResult, err := common.UnpackBodyConnectPTYResult(r)
	if err != nil {
		log.Printf("unpackBodyConnectPTYResult err: %v", err)
		return
	}
	log.Printf("Read CmdConnectPTYResult, tunID %d, %v", h.sess.ID(), connectResult)
	if connectResult != nil {
		os.Exit(1)
	}

	// 只启动一次标准输入泵；隧道重连期间它继续把输入写入会话发送队列
	h.ptyOnce.Do(func() {
		if !h.p.opts.rawPTYMode {
			fd := int(os.Stdin.Fd())
			oldState, err := term.MakeRaw(fd)
			if err != nil {
				log.Printf("term err: %v", err)
				return
			}
			go func() {
				<-ctx.Done()
				_ = term.Restore(fd, oldState)
			}()
		}
		go h.pumpStdin()
	})
}

// pumpStdin 把标准输入与终端尺寸变化写入隧道
func (h *proxyHandler) pumpStdin() {
	fd := int(os.Stdin.Fd())
	width, height, _ := term.GetSize(fd)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	err := common.Copy(os.Stdin, func(data []byte) error {
		select {
		case <-ticker.C:
			if w, hh, err := term.GetSize(fd); err == nil && (w != width || hh != height) {
				width, height = w, hh
				if err := h.sess.Send(common.CmdResizePTY, nil, func(w io.Writer) error {
					return common.PackBodyResizePTY(w, int16(width), int16(height))
				}); err != nil {
					return err
				}
			}
		default:
		}

		return h.sess.Send(common.CmdIOPTY, nil, func(w io.Writer) error {
			return common.PackBodyIOPTY(w, data)
		})
	})
	if err != nil {
		log.Printf("copy pty input err: %v", err)
	}
}

func (h *proxyHandler) handleIOPTY(r io.Reader) {
	data, err := common.UnpackBodyIOPTY(r)
	if err != nil {
		log.Printf("unpackBodyIOPTY err: %v", err)
		return
	}
	if h.p.opts.rawPTYMode {
		if c := h.p.opts.downloadCounter; c != nil {
			log.Printf("Read CmdIOPTY, tunID %d, %d bytes, download %s/s",
				h.sess.ID(), len(data), humanReadable(uint64(c.IncreaceRatePerSec())))
		} else {
			log.Printf("Read CmdIOPTY, tunID %d, %d bytes", h.sess.ID(), len(data))
		}
	}
	if _, err := os.Stdout.Write(data); err != nil {
		log.Printf("write stdout err: %v", err)
	}
}
