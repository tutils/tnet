package agent

import (
	"context"
	"errors"
	"io"
	"log"
	"sync"

	"github.com/aymanbagabas/go-pty"
	"github.com/tutils/tnet/endpoint/common"
	"golang.org/x/term"
)

var (
	errNoConnectAddr      = errors.New("connect address is not configured")
	errExecuteNotEnabled  = errors.New("remote execute is not enabled")
	errExecuteArgsMissing = errors.New("command to execute is missing")
)

// ptySession 是 agent 侧随会话存活的一个 pty 进程
type ptySession struct {
	h    *agentHandler
	term pty.Pty
	cmd  *pty.Cmd

	exitCh chan int
	once   sync.Once
}

// handleConnectPTY 分配 pty 并启动子进程
func (h *agentHandler) handleConnectPTY(ctx context.Context, r io.Reader) {
	rawMode, executeArgs, width, height, err := common.UnpackBodyConnectPTY(r)
	if err != nil {
		log.Printf("unpackBodyConnectPTY err: %v", err)
		return
	}
	log.Printf("Read CmdConnectPTY, args %v, size %dx%d, raw %v", executeArgs, width, height, rawMode)

	if !h.a.opts.enabledExecute {
		h.sendConnectPTYResult(errExecuteNotEnabled)
		return
	}
	if len(executeArgs) == 0 {
		h.sendConnectPTYResult(errExecuteArgsMissing)
		return
	}

	h.closePTY()

	t, err := pty.New()
	if err != nil {
		log.Printf("new pty err: %v", err)
		h.sendConnectPTYResult(err)
		return
	}

	if rawMode {
		if _, err := term.MakeRaw(int(t.Fd())); err != nil {
			log.Printf("make raw err: %v", err)
		}
	}
	if err := t.Resize(int(width), int(height)); err != nil {
		log.Printf("resize pty err: %v", err)
	}

	cmd := t.CommandContext(ctx, executeArgs[0], executeArgs[1:]...)
	startErr := cmd.Start()
	h.sendConnectPTYResult(startErr)
	if startErr != nil {
		log.Printf("start pty cmd err: %v", startErr)
		_ = t.Close()
		return
	}

	ps := &ptySession{
		h:      h,
		term:   t,
		cmd:    cmd,
		exitCh: make(chan int, 1),
	}
	h.ptyMu.Lock()
	h.pty = ps
	h.ptyMu.Unlock()

	go func() {
		_ = cmd.Wait()
		ps.exitCh <- cmd.ProcessState.ExitCode()
	}()
	go ps.pumpOutput()
}

func (h *agentHandler) sendConnectPTYResult(connectErr error) {
	if err := h.sess.Send(common.CmdConnectPTYResult, nil, func(w io.Writer) error {
		return common.PackBodyConnectPTYResult(w, connectErr)
	}); err != nil {
		log.Printf("send CmdConnectPTYResult err: %v", err)
		return
	}
	log.Printf("Write CmdConnectPTYResult, %v", connectErr)
}

// pumpOutput 把 pty 输出写入隧道，进程结束后通知 proxy
func (ps *ptySession) pumpOutput() {
	err := common.Copy(ps.term, func(data []byte) error {
		return ps.h.sess.Send(common.CmdIOPTY, nil, func(w io.Writer) error {
			return common.PackBodyIOPTY(w, data)
		})
	})
	if err != nil {
		log.Printf("copy pty output err: %v", err)
	}

	// 输出结束：终止子进程并回收退出码
	_ = ps.term.Close()
	if ps.cmd.Process != nil {
		_ = ps.cmd.Process.Kill()
	}
	exitCode := <-ps.exitCh
	log.Printf("pty cmd exited, exitCode %d", exitCode)

	if err := ps.h.sess.Send(common.CmdClosePTY, nil, func(w io.Writer) error {
		return common.PackBodyClosePTY(w, int64(exitCode))
	}); err != nil {
		log.Printf("send CmdClosePTY err: %v", err)
	}
	ps.close()
}

func (ps *ptySession) close() {
	ps.once.Do(func() {
		if ps.cmd.Process != nil {
			_ = ps.cmd.Process.Kill()
		}
		_ = ps.term.Close()
	})
}

func (h *agentHandler) currentPTY() *ptySession {
	h.ptyMu.Lock()
	defer h.ptyMu.Unlock()
	return h.pty
}

// closePTY 关闭当前的 pty 进程
func (h *agentHandler) closePTY() {
	h.ptyMu.Lock()
	ps := h.pty
	h.pty = nil
	h.ptyMu.Unlock()
	if ps != nil {
		ps.close()
	}
}

func (h *agentHandler) resizePTY(width, height int16) {
	ps := h.currentPTY()
	if ps == nil {
		return
	}
	if err := ps.term.Resize(int(width), int(height)); err != nil {
		log.Printf("resize pty err: %v", err)
	}
}

func (h *agentHandler) writePTY(data []byte) {
	ps := h.currentPTY()
	if ps == nil {
		return
	}
	if _, err := ps.term.Write(data); err != nil {
		log.Printf("write pty err: %v", err)
	}
}
