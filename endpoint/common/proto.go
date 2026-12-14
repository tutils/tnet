package common

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
)

// Cmd is command code of tunnel packet
type Cmd int8

// command values
const (
	CmdConfig Cmd = iota
	CmdConnect
	CmdConnectResult
	CmdSend
	CmdClose

	CmdConnectPTY
	CmdConnectPTYResult
	CmdResizePTY
	CmdIOPTY
	CmdClosePTY

	// 以下命令为带外帧，不带序号、不参与重传
	CmdHello       // 隧道建立后由拨号方发送，携带本端会话 ID
	CmdHelloResult // 监听方对 CmdHello 的应答，携带本端会话 ID
	CmdAck         // 入站帧收妥确认，用于驱动对端丢弃已送达的重传数据
	CmdCredit      // 某条流已写入本地连接的累计字节数，即该流的接收窗口
)

var cmdNames = map[Cmd]string{
	CmdConfig:           "CmdConfig",
	CmdConnect:          "CmdConnect",
	CmdConnectResult:    "CmdConnectResult",
	CmdSend:             "CmdSend",
	CmdClose:            "CmdClose",
	CmdConnectPTY:       "CmdConnectPTY",
	CmdConnectPTYResult: "CmdConnectPTYResult",
	CmdResizePTY:        "CmdResizePTY",
	CmdIOPTY:            "CmdIOPTY",
	CmdClosePTY:         "CmdClosePTY",
	CmdHello:            "CmdHello",
	CmdHelloResult:      "CmdHelloResult",
	CmdAck:              "CmdAck",
	CmdCredit:           "CmdCredit",
}

func (cmd Cmd) String() string {
	if name, ok := cmdNames[cmd]; ok {
		return name
	}
	return "Cmd(unknown)"
}

// IsOutOfBand 判断该命令是否为带外帧（不参与序号与重传）
func (cmd Cmd) IsOutOfBand() bool {
	switch cmd {
	case CmdHello, CmdHelloResult, CmdAck, CmdCredit:
		return true
	}
	return false
}

// FrameHeaderLen 是带序号帧的头部长度: Cmd(1) + Seq(8) + BodyLen(4)
const FrameHeaderLen = 1 + 8 + 4

// MaxFrameBodyLen 是允许的单帧最大体积，避免异常数据造成超大内存分配
const MaxFrameBodyLen = 8 << 20

// PackHeader 写入带外帧的命令字
func PackHeader(w io.Writer, cmd Cmd) error {
	_, err := w.Write([]byte{byte(cmd)})
	return err
}

// UnpackHeader 读取带外帧的命令字
func UnpackHeader(r io.Reader) (cmd Cmd, err error) {
	var b [1]byte
	if _, err = io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return Cmd(int8(b[0])), nil
}

// packFramePrefix 写入带序号帧的头部，bodyLen 由 FinishFrame 回填
func packFramePrefix(buf []byte, cmd Cmd, seq uint64) {
	buf[0] = byte(cmd)
	binary.BigEndian.PutUint64(buf[1:9], seq)
}

// FinishFrame 回填帧体内的数据长度
func FinishFrame(hdr []byte, bodyLen int) {
	binary.BigEndian.PutUint32(hdr[9:13], uint32(bodyLen))
}

// UnpackFrameRest 读取带序号帧头部中命令字之后的序号与帧体长度
func UnpackFrameRest(r io.Reader) (seq uint64, bodyLen int, err error) {
	var rest [FrameHeaderLen - 1]byte
	if _, err = io.ReadFull(r, rest[:]); err != nil {
		return 0, 0, err
	}
	seq = binary.BigEndian.Uint64(rest[0:8])
	bodyLen = int(binary.BigEndian.Uint32(rest[8:12]))
	if bodyLen < 0 || bodyLen > MaxFrameBodyLen {
		return 0, 0, errors.New("invalid frame body length")
	}
	return seq, bodyLen, nil
}

// UnpackFrameHeader 读取带序号帧的完整头部
func UnpackFrameHeader(r io.Reader) (cmd Cmd, seq uint64, bodyLen int, err error) {
	if cmd, err = UnpackHeader(r); err != nil {
		return 0, 0, 0, err
	}
	seq, bodyLen, err = UnpackFrameRest(r)
	return cmd, seq, bodyLen, err
}

// Hello 是握手时双方交换的会话参数
type Hello struct {
	// SessionID 是发送方的会话 ID，用于识别对端是否重启
	SessionID int64
	// BufferSize 是发送方每条流的接收缓冲上限。
	// 对端的发送窗口不能超过它，否则本端缓冲会被塞满。
	BufferSize int
}

func packHello(w io.Writer, h Hello) error {
	size := h.BufferSize
	if size < 0 {
		size = 0
	}
	if size > math.MaxUint32 {
		size = math.MaxUint32
	}
	var b [8 + 4]byte
	binary.BigEndian.PutUint64(b[0:8], uint64(h.SessionID))
	binary.BigEndian.PutUint32(b[8:12], uint32(size))
	_, err := w.Write(b[:])
	return err
}

func unpackHello(r io.Reader) (h Hello, err error) {
	var b [8 + 4]byte
	if _, err = io.ReadFull(r, b[:]); err != nil {
		return Hello{}, err
	}
	h.SessionID = int64(binary.BigEndian.Uint64(b[0:8]))
	h.BufferSize = int(binary.BigEndian.Uint32(b[8:12]))
	return h, nil
}

// PackBodyHello 打包 CmdHello 帧体
func PackBodyHello(w io.Writer, h Hello) error {
	return packHello(w, h)
}

// UnpackBodyHello 解包 CmdHello 帧体
func UnpackBodyHello(r io.Reader) (Hello, error) {
	return unpackHello(r)
}

// PackBodyHelloResult 打包 CmdHelloResult 帧体
func PackBodyHelloResult(w io.Writer, h Hello, helloErr error) error {
	if err := packHello(w, h); err != nil {
		return err
	}
	if helloErr != nil {
		if err := binary.Write(w, binary.BigEndian, int16(len(helloErr.Error()))); err != nil {
			return err
		}
		if _, err := w.Write([]byte(helloErr.Error())); err != nil {
			return err
		}
		return nil
	}
	return binary.Write(w, binary.BigEndian, int16(0))
}

// UnpackBodyHelloResult 解包 CmdHelloResult 帧体
func UnpackBodyHelloResult(r io.Reader) (h Hello, helloErr error, err error) {
	if h, err = unpackHello(r); err != nil {
		return Hello{}, nil, err
	}
	var n int16
	if err = binary.Read(r, binary.BigEndian, &n); err != nil {
		return Hello{}, nil, err
	}
	if n > 0 {
		b := make([]byte, n)
		if _, err = io.ReadFull(r, b); err != nil {
			return Hello{}, nil, err
		}
		helloErr = errors.New(string(b))
	}
	return h, helloErr, nil
}

// PackBodyAck 打包 CmdAck 帧体
func PackBodyAck(w io.Writer, seq uint64) error {
	return binary.Write(w, binary.BigEndian, seq)
}

// UnpackBodyAck 解包 CmdAck 帧体
func UnpackBodyAck(r io.Reader) (seq uint64, err error) {
	err = binary.Read(r, binary.BigEndian, &seq)
	return seq, err
}

// PackBodyCredit 打包 CmdCredit 帧体
func PackBodyCredit(w io.Writer, connID int64, consumed int64) error {
	if err := binary.Write(w, binary.BigEndian, connID); err != nil {
		return err
	}
	return binary.Write(w, binary.BigEndian, consumed)
}

// UnpackBodyCredit 解包 CmdCredit 帧体
func UnpackBodyCredit(r io.Reader) (connID int64, consumed int64, err error) {
	if err = binary.Read(r, binary.BigEndian, &connID); err != nil {
		return 0, 0, err
	}
	if err = binary.Read(r, binary.BigEndian, &consumed); err != nil {
		return 0, 0, err
	}
	return connID, consumed, nil
}

// PackBodyConfig 打包 CmdConfig 帧体
func PackBodyConfig(w io.Writer, connectAddr string) error {
	if err := binary.Write(w, binary.BigEndian, int16(len(connectAddr))); err != nil {
		return err
	}
	_, err := w.Write([]byte(connectAddr))
	return err
}

// UnpackBodyConfig 解包 CmdConfig 帧体
func UnpackBodyConfig(r io.Reader) (connectAddr string, err error) {
	var n int16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return connectAddr, err
	}
	if n < 0 {
		return connectAddr, errors.New("invalid address length")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return connectAddr, err
	}
	connectAddr = string(b)
	return connectAddr, nil
}

// PackBodyConnect 打包 CmdConnect 帧体
func PackBodyConnect(w io.Writer, connID int64) error {
	return binary.Write(w, binary.BigEndian, connID)
}

// UnpackBodyConnect 解包 CmdConnect 帧体
func UnpackBodyConnect(r io.Reader) (connID int64, err error) {
	err = binary.Read(r, binary.BigEndian, &connID)
	return connID, err
}

// PackBodyConnectResult 打包 CmdConnectResult 帧体
func PackBodyConnectResult(w io.Writer, connID int64, connectResult error) error {
	if err := binary.Write(w, binary.BigEndian, connID); err != nil {
		return err
	}
	if connectResult != nil {
		if err := binary.Write(w, binary.BigEndian, int16(len(connectResult.Error()))); err != nil {
			return err
		}
		_, err := w.Write([]byte(connectResult.Error()))
		return err
	}
	return binary.Write(w, binary.BigEndian, int16(0))
}

// UnpackBodyConnectResult 解包 CmdConnectResult 帧体
func UnpackBodyConnectResult(r io.Reader) (connID int64, connectResult error, err error) {
	if err := binary.Read(r, binary.BigEndian, &connID); err != nil {
		return 0, connectResult, err
	}
	var n int16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return connID, connectResult, err
	}
	if n > 0 {
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return connID, connectResult, err
		}
		connectResult = errors.New(string(b))
	}
	return connID, connectResult, nil
}

// PackBodySend 打包 CmdSend 帧体
func PackBodySend(w io.Writer, connID int64, data []byte) error {
	var hdr [8 + 4]byte
	binary.BigEndian.PutUint64(hdr[0:8], uint64(connID))
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(data)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

// UnpackBodySend 解包 CmdSend 帧体
func UnpackBodySend(r io.Reader) (connID int64, data []byte, err error) {
	var hdr [8 + 4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	connID = int64(binary.BigEndian.Uint64(hdr[0:8]))
	n := int64(binary.BigEndian.Uint32(hdr[8:12]))
	if n < 0 || n > MaxFrameBodyLen {
		return connID, nil, errors.New("invalid send body length")
	}
	data = make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return connID, nil, err
	}
	return connID, data, nil
}

// PackBodyClose 打包 CmdClose 帧体
func PackBodyClose(w io.Writer, connID int64) error {
	return binary.Write(w, binary.BigEndian, connID)
}

// UnpackBodyClose 解包 CmdClose 帧体
func UnpackBodyClose(r io.Reader) (connID int64, err error) {
	err = binary.Read(r, binary.BigEndian, &connID)
	return connID, err
}

// PackBodyConnectPTY 打包 CmdConnectPTY 帧体
func PackBodyConnectPTY(w io.Writer, rawMode bool, args []string, width int16, height int16) error {
	var mode uint8
	if rawMode {
		mode = 1
	}
	if err := binary.Write(w, binary.BigEndian, mode); err != nil {
		return err
	}
	n := int16(len(args))
	if err := binary.Write(w, binary.BigEndian, n); err != nil {
		return err
	}
	for _, arg := range args {
		if err := binary.Write(w, binary.BigEndian, int16(len(arg))); err != nil {
			return err
		}
		if _, err := w.Write([]byte(arg)); err != nil {
			return err
		}
	}
	return PackBodyResizePTY(w, width, height)
}

// UnpackBodyConnectPTY 解包 CmdConnectPTY 帧体
func UnpackBodyConnectPTY(r io.Reader) (rawMode bool, args []string, width int16, height int16, err error) {
	var mode uint8
	if err := binary.Read(r, binary.BigEndian, &mode); err != nil {
		return false, nil, 0, 0, err
	}
	if mode == 1 {
		rawMode = true
	}

	var n int16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return false, nil, 0, 0, err
	}

	for i := int16(0); i < n; i++ {
		var argLen int16
		if err := binary.Read(r, binary.BigEndian, &argLen); err != nil {
			return false, nil, 0, 0, err
		}
		b := make([]byte, argLen)
		if _, err := io.ReadFull(r, b); err != nil {
			return false, nil, 0, 0, err
		}
		args = append(args, string(b))
	}

	if width, height, err = UnpackBodyResizePTY(r); err != nil {
		return false, nil, 0, 0, err
	}

	return rawMode, args, width, height, nil
}

// PackBodyConnectPTYResult 打包 CmdConnectPTYResult 帧体
func PackBodyConnectPTYResult(w io.Writer, connectResult error) error {
	if connectResult != nil {
		if err := binary.Write(w, binary.BigEndian, int16(len(connectResult.Error()))); err != nil {
			return err
		}
		_, err := w.Write([]byte(connectResult.Error()))
		return err
	}
	return binary.Write(w, binary.BigEndian, int16(0))
}

// UnpackBodyConnectPTYResult 解包 CmdConnectPTYResult 帧体
func UnpackBodyConnectPTYResult(r io.Reader) (connectResult error, err error) {
	var n int16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	if n > 0 {
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		connectResult = errors.New(string(b))
	}
	return connectResult, nil
}

// PackBodyResizePTY 打包 CmdResizePTY 帧体
func PackBodyResizePTY(w io.Writer, width int16, height int16) error {
	if err := binary.Write(w, binary.BigEndian, width); err != nil {
		return err
	}
	return binary.Write(w, binary.BigEndian, height)
}

// UnpackBodyResizePTY 解包 CmdResizePTY 帧体
func UnpackBodyResizePTY(r io.Reader) (width int16, height int16, err error) {
	if err = binary.Read(r, binary.BigEndian, &width); err != nil {
		return 0, 0, err
	}
	if err = binary.Read(r, binary.BigEndian, &height); err != nil {
		return 0, 0, err
	}
	return width, height, nil
}

// PackBodyIOPTY 打包 CmdIOPTY 帧体
func PackBodyIOPTY(w io.Writer, data []byte) error {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(data)))
	if _, err := w.Write(n[:]); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

// UnpackBodyIOPTY 解包 CmdIOPTY 帧体
func UnpackBodyIOPTY(r io.Reader) (data []byte, err error) {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, err
	}
	size := int32(binary.BigEndian.Uint32(n[:]))
	if size < 0 || size > MaxFrameBodyLen {
		return nil, errors.New("invalid pty body length")
	}
	data = make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	return data, nil
}

// PackBodyClosePTY 打包 CmdClosePTY 帧体
func PackBodyClosePTY(w io.Writer, exitCode int64) error {
	return binary.Write(w, binary.BigEndian, exitCode)
}

// UnpackBodyClosePTY 解包 CmdClosePTY 帧体
func UnpackBodyClosePTY(r io.Reader) (exitCode int64, err error) {
	err = binary.Read(r, binary.BigEndian, &exitCode)
	return exitCode, err
}
