package common

import (
	"bytes"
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
	p := NewRetryPolicy(5, 100*time.Millisecond)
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

	if p.exhausted(4) {
		t.Errorf("exhausted(4) = true, want false")
	}
	if !p.exhausted(5) {
		t.Errorf("exhausted(5) = false, want true")
	}

	unlimited := NewRetryPolicy(0, 100*time.Millisecond)
	if unlimited.exhausted(1000) {
		t.Errorf("unlimited policy gave up")
	}
}
