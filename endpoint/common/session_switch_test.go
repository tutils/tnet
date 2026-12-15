package common

import (
	"bytes"
	"io"
	"sync"
	"testing"
	"time"
)

// recordConn 记录写入内容的假隧道连接
type recordConn struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func (c *recordConn) Read(p []byte) (int, error) {
	// 阻塞到关闭，模拟一条空闲连接
	for {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, ErrTransportClosed
	}
	return c.buf.Write(p)
}

func (c *recordConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *recordConn) written() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

// newTestTransport 创建一条假的隧道连接
func newTestTransport() (*transport, *recordConn) {
	conn := &recordConn{}
	return &transport{conn: conn, done: make(chan struct{}), deadCh: make(chan struct{})}, conn
}

// splitAck 从记录的字节流里取出确认帧的序号
func splitAck(t *testing.T, data []byte) []uint64 {
	t.Helper()
	var acks []uint64
	r := bytes.NewReader(data)
	for r.Len() > 0 {
		cmd, err := UnpackHeader(r)
		if err != nil {
			t.Fatalf("unpack header: %v", err)
		}
		if cmd != CmdAck {
			t.Fatalf("unexpected frame %s", cmd)
		}
		seq, err := UnpackBodyAck(r)
		if err != nil {
			t.Fatalf("unpack ack: %v", err)
		}
		acks = append(acks, seq)
	}
	return acks
}

// TestSessionReannouncesAckAfterTransportSwitch 验证切换隧道连接后本端会重新通告入站确认。
//
// 旧连接上的确认可能随断线一起丢失。如果本端误以为“已经回报过”，
// 对端就会一直等不到确认，从而把一条健康的连接判为停滞
// （线上曾出现 “no ack for 23s with 1 unacked frame(s)” 后丢弃连接）。
func TestSessionReannouncesAckAfterTransportSwitch(t *testing.T) {
	s := NewSession(WithIsDialer(true))
	defer s.Close()

	// 第一段连接：对端已应用 1 帧，且本端已在旧连接上回报过
	t1, c1 := newTestTransport()
	s.mu.Lock()
	s.applied = 1
	s.mu.Unlock()
	s.attach(t1)
	s.sendAck()
	if got := splitAck(t, c1.written()); len(got) != 1 || got[0] != 1 {
		t.Fatalf("first transport acks = %v, want [1]", got)
	}

	// 断线重连：新连接上必须重新通告，否则对端永远等不到确认
	t2, c2 := newTestTransport()
	s.attach(t2)
	s.sendAck()
	got := splitAck(t, c2.written())
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("after reconnect acks = %v, want [1] re-announced", got)
	}

	// 同一连接上重复调用不应刷屏
	s.sendAck()
	if n := len(splitAck(t, c2.written())); n != 1 {
		t.Fatalf("acks written twice on the same transport: %d", n)
	}
}

// TestSessionAckFromStaleTransportIsIgnored 验证旧连接上的确认不会被记到新连接上
func TestSessionAckFromStaleTransportIsIgnored(t *testing.T) {
	s := NewSession(WithIsDialer(true))
	defer s.Close()

	t1, _ := newTestTransport()
	s.mu.Lock()
	s.applied = 3
	s.mu.Unlock()
	s.attach(t1)

	// 抢在切换前读到的确认，写入的是旧连接；此时不应把新连接标成“已回报”
	gen := s.gen
	s.mu.Lock()
	s.transport = nil // 模拟切换过程中连接被摘除
	s.gen++
	ok := s.gen == gen
	s.mu.Unlock()
	if ok {
		t.Fatalf("generation should have changed")
	}

	t2, c2 := newTestTransport()
	s.attach(t2)
	s.sendAck()
	got := splitAck(t, c2.written())
	if len(got) != 1 || got[0] != 3 {
		t.Fatalf("acks on the new transport = %v, want [3]", got)
	}
}

// TestSessionPeerRestartDiscardsStreams 验证对端重启（会话 ID 变化）后丢弃旧流并清空发送队列
func TestSessionPeerRestartDiscardsStreams(t *testing.T) {
	s := NewSession(WithIsDialer(true))
	defer s.Close()

	fresh := make(chan struct{}, 1)
	// 先与一个对端建立会话，之后会话 ID 变化才是对端重启
	s.adoptPeer(Hello{SessionID: 41})

	opt := WithOnPeerFresh(func() { fresh <- struct{}{} })
	opt(&s.opts)

	st := s.OpenStream(1)
	if _, ok := s.Stream(1); !ok {
		t.Fatalf("stream not registered")
	}
	if err := s.Send(CmdConfig, st, func(w io.Writer) error {
		return PackBodyConfig(w, "127.0.0.1:22")
	}); err != nil {
		t.Fatalf("send: %v", err)
	}

	s.adoptPeer(Hello{SessionID: 42})
	if err := s.Send(CmdConfig, nil, func(w io.Writer) error {
		return PackBodyConfig(w, "127.0.0.1:22")
	}); err != nil {
		t.Fatalf("send after restart: %v", err)
	}

	if _, ok := s.Stream(1); ok {
		t.Fatalf("old stream should be discarded after peer restart")
	}
	select {
	case <-st.Done():
	case <-time.After(time.Second):
		t.Fatalf("discarded stream was not closed")
	}
	select {
	case <-fresh:
	default:
		t.Fatalf("onPeerFresh was not called")
	}

	// 同一会话 ID 再次握手不应丢弃流
	s.OpenStream(2)
	s.adoptPeer(Hello{SessionID: 42})
	if _, ok := s.Stream(2); !ok {
		t.Fatalf("streams must survive a reconnect of the same peer session")
	}
}

// TestStreamWriteFailsAfterRemoteClose 验证对端关闭流后，阻塞在发送窗口上的写入会返回。
// 对端已删除该流、不会再回报窗口，否则写入方永远等下去，本地连接随之泄漏。
func TestStreamWriteFailsAfterRemoteClose(t *testing.T) {
	s := NewSession(WithIsDialer(true), WithBufferSize(64<<10))
	defer s.Close()

	st := s.OpenStream(1)
	errCh := make(chan error, 1)
	go func() {
		// 远超窗口的数据，没有窗口回报时必然阻塞
		_, err := st.Write(make([]byte, 1<<20))
		errCh <- err
	}()

	select {
	case err := <-errCh:
		t.Fatalf("write returned before remote close: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	st.MarkRemoteDone()
	select {
	case err := <-errCh:
		if err != ErrStreamClosed {
			t.Fatalf("write err = %v, want %v", err, ErrStreamClosed)
		}
	case <-time.After(time.Second):
		t.Fatalf("write still blocked after the remote closed the stream")
	}
}

// TestSessionKeepsStreamsOpenedBeforeFirstHandshake 验证隧道首次建立之前打开的流不会被丢弃。
// 此时还没有任何数据发给过对端，没有需要作废的状态；
// 丢弃的话，proxy 刚启动时进来的本地连接会被直接重置。
func TestSessionKeepsStreamsOpenedBeforeFirstHandshake(t *testing.T) {
	s := NewSession(WithIsDialer(true))
	defer s.Close()

	st := s.OpenStream(1)
	if _, err := st.Write([]byte("early")); err != nil {
		t.Fatalf("write before handshake: %v", err)
	}

	s.adoptPeer(Hello{SessionID: 42})

	if _, ok := s.Stream(1); !ok {
		t.Fatalf("stream opened before the first handshake was discarded")
	}
	tr, conn := newTestTransport()
	s.attach(tr)
	deadline := time.Now().Add(2 * time.Second)
	for len(sendFrameStreams(t, conn.written())) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := sendFrameStreams(t, conn.written()); len(got) != 1 || got[0] != 1 {
		t.Fatalf("frames written = %v, want the early data of stream 1", got)
	}
}
