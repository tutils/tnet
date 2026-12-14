package common

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"
)

func TestFrameRoundTrip(t *testing.T) {
	data := []byte("hello tunnel")
	frame, err := newFrame(CmdSend, func(w io.Writer) error {
		return PackBodySend(w, 7, data)
	})
	if err != nil {
		t.Fatalf("newFrame: %v", err)
	}

	// 序号在入队时回填，这里手工写一个
	if want := FrameHeaderLen + 8 + 4 + len(data); len(frame) != want {
		t.Fatalf("frame len = %d, want %d", len(frame), want)
	}
	copy(frame[1:9], []byte{0, 0, 0, 0, 0, 0, 0, 42})

	r := bytes.NewReader(frame)
	cmd, err := UnpackHeader(r)
	if err != nil {
		t.Fatalf("UnpackHeader: %v", err)
	}
	if cmd != CmdSend {
		t.Fatalf("cmd = %s, want %s", cmd, CmdSend)
	}
	seq, bodyLen, err := UnpackFrameRest(r)
	if err != nil {
		t.Fatalf("UnpackFrameRest: %v", err)
	}
	if seq != 42 {
		t.Fatalf("seq = %d, want 42", seq)
	}
	if bodyLen != 8+4+len(data) {
		t.Fatalf("bodyLen = %d, want %d", bodyLen, 8+4+len(data))
	}
	connID, got, err := UnpackBodySend(r)
	if err != nil {
		t.Fatalf("UnpackBodySend: %v", err)
	}
	if connID != 7 {
		t.Fatalf("connID = %d, want 7", connID)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("data = %q, want %q", got, data)
	}
	if r.Len() != 0 {
		t.Fatalf("%d trailing bytes", r.Len())
	}
}

func TestRetryPolicyDelay(t *testing.T) {
	p := NewRetryPolicy(5, 100*time.Millisecond, 0)
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{0, 100 * time.Millisecond},
		{1, 200 * time.Millisecond},
		{2, 400 * time.Millisecond},
		{3, 800 * time.Millisecond},
		{10, DefaultReconnectMaxInterval}, // 退避上限
	}
	for _, c := range cases {
		if got := p.delay(c.attempt); got != c.want {
			t.Errorf("delay(%d) = %v, want %v", c.attempt, got, c.want)
		}
	}

	if p.exhausted(4, 0) {
		t.Errorf("exhausted(4, 0) = true, want false")
	}
	if !p.exhausted(5, 0) {
		t.Errorf("exhausted(5, 0) = false, want true")
	}

	unlimited := RetryPolicy{Interval: 100 * time.Millisecond}
	if unlimited.exhausted(1000, time.Hour) {
		t.Errorf("unlimited policy gave up")
	}
}

func TestRetryPolicyExhausted(t *testing.T) {
	cases := []struct {
		name    string
		policy  RetryPolicy
		fails   int
		downFor time.Duration
		want    bool
	}{
		{"count below limit", RetryPolicy{Retries: 5}, 4, time.Hour, false},
		{"count reached", RetryPolicy{Retries: 5}, 5, 0, true},
		{"time below limit", RetryPolicy{Timeout: time.Minute}, 1000, 59 * time.Second, false},
		{"time reached", RetryPolicy{Timeout: time.Minute}, 1, time.Minute, true},
		{"either limit", RetryPolicy{Retries: 3, Timeout: time.Minute}, 3, time.Second, true},
		{"no limits", RetryPolicy{}, 1000, time.Hour, false},
	}
	for _, c := range cases {
		if got := c.policy.exhausted(c.fails, c.downFor); got != c.want {
			t.Errorf("%s: exhausted(%d, %v) = %v, want %v", c.name, c.fails, c.downFor, got, c.want)
		}
	}
}

func TestHelloRoundTrip(t *testing.T) {
	buf := &bytes.Buffer{}
	if err := PackBodyHelloResult(buf, Hello{SessionID: 42, BufferSize: 64 << 10}, nil); err != nil {
		t.Fatalf("pack: %v", err)
	}
	h, helloErr, err := UnpackBodyHelloResult(buf)
	if err != nil || helloErr != nil {
		t.Fatalf("unpack: %v %v", err, helloErr)
	}
	if h.SessionID != 42 || h.BufferSize != 64<<10 {
		t.Fatalf("hello = %+v", h)
	}
}

// TestSendWindowFollowsSmallerBuffer 验证发送窗口取两端缓冲中较小的一个，
// 否则对端缓冲会被塞满，推送超时。
func TestSendWindowFollowsSmallerBuffer(t *testing.T) {
	s := NewSession(WithBufferSize(8 << 20))
	defer s.Close()

	if got := s.sendWindow(); got != 8<<20 {
		t.Fatalf("window before handshake = %d, want local size", got)
	}
	s.adoptPeer(Hello{SessionID: 1, BufferSize: 64 << 10})
	if got := s.sendWindow(); got != 64<<10 {
		t.Fatalf("window = %d, want peer size %d", got, 64<<10)
	}
}

// fakeConn 从固定字节读取、丢弃写入的隧道连接
type fakeConn struct{ r io.Reader }

func (c *fakeConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *fakeConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *fakeConn) Close() error                { return nil }

// TestApplyKeepsFrameWhenHandlerFails 验证处理器失败时不推进入站序号，
// 隧道断开后对端会重传这一帧，而不是让它静默丢失。
func TestApplyKeepsFrameWhenHandlerFails(t *testing.T) {
	fail := true
	s := NewSession(WithFrameHandler(FrameHandlerFunc(func(context.Context, Cmd, []byte) error {
		if fail {
			return ErrBackpressureTimeout
		}
		return nil
	})))
	defer s.Close()

	body := []byte("payload")
	tr := &transport{conn: &fakeConn{r: bytes.NewReader(append(append([]byte{}, body...), body...))},
		done: make(chan struct{}), deadCh: make(chan struct{})}

	if err := s.apply(context.Background(), tr, 0, CmdSend, len(body)); err == nil {
		t.Fatalf("apply succeeded although the handler failed")
	}
	if s.applied != 0 {
		t.Fatalf("applied = %d after a failed frame, want 0", s.applied)
	}

	fail = false
	if err := s.apply(context.Background(), tr, 0, CmdSend, len(body)); err != nil {
		t.Fatalf("apply retransmitted frame: %v", err)
	}
	if s.applied != 1 {
		t.Fatalf("applied = %d, want 1", s.applied)
	}
}

// TestSchedulerInterleavesStreams 验证发送队列在流之间轮转：
// 一条流排了很多帧时，另一条流的帧不必等它们全部发完。
func TestSchedulerInterleavesStreams(t *testing.T) {
	s := NewSession(WithIsDialer(true))
	defer s.Close()

	bulk := s.OpenStream(1)
	inter := s.OpenStream(2)
	for i := 0; i < 5; i++ {
		if _, err := bulk.Write(bytes.Repeat([]byte{'b'}, 1000)); err != nil {
			t.Fatalf("bulk write: %v", err)
		}
	}
	if _, err := inter.Write([]byte("i")); err != nil {
		t.Fatalf("interactive write: %v", err)
	}

	tr, conn := newTestTransport()
	s.attach(tr)

	var order []int64
	deadline := time.Now().Add(2 * time.Second)
	for len(order) < 6 && time.Now().Before(deadline) {
		order = sendFrameStreams(t, conn.written())
		time.Sleep(10 * time.Millisecond)
	}
	if len(order) != 6 {
		t.Fatalf("frames written = %v, want 6", order)
	}
	if order[0] != 1 || order[1] != 2 {
		t.Fatalf("frame order = %v, want stream 2 right after the first bulk frame", order)
	}
}

// sendFrameStreams 解析记录的字节流，返回各 CmdSend 帧所属的流
func sendFrameStreams(t *testing.T, data []byte) []int64 {
	t.Helper()
	var ids []int64
	r := bytes.NewReader(data)
	for r.Len() > 0 {
		cmd, err := UnpackHeader(r)
		if err != nil {
			t.Fatalf("unpack header: %v", err)
		}
		switch cmd {
		case CmdAck:
			_, err = UnpackBodyAck(r)
		case CmdCredit:
			_, _, err = UnpackBodyCredit(r)
		case CmdSend:
			var bodyLen int
			if _, bodyLen, err = UnpackFrameRest(r); err == nil {
				body := make([]byte, bodyLen)
				_, _ = io.ReadFull(r, body)
				id, _, perr := UnpackBodySend(bytes.NewReader(body))
				err = perr
				ids = append(ids, id)
			}
		default:
			t.Fatalf("unexpected frame %s", cmd)
		}
		if err != nil {
			t.Fatalf("parse %s: %v", cmd, err)
		}
	}
	return ids
}

// TestFlowLimitTracksBandwidthDelay 验证在途上限按带宽时延积伸缩，并有下限
func TestFlowLimitTracksBandwidthDelay(t *testing.T) {
	var c flowCtl
	if got := c.limit(); got != minInflight {
		t.Fatalf("limit without samples = %d, want %d", got, minInflight)
	}

	// 100MB/s、100ms：带宽时延积 10MB，上限取两倍
	now := time.Now()
	c.delivered, c.deliveredAt = 0, now
	f := &outFrame{sentAt: now, delivered: 0, deliveredAt: now}
	c.onAck(now.Add(100*time.Millisecond), 10<<20, f)
	if got, want := c.limit(), 20<<20; got < want*9/10 || got > want*11/10 {
		t.Fatalf("limit = %d, want about %d", got, want)
	}
}
