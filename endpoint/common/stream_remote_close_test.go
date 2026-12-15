package common

import (
	"testing"
	"time"
)

// TestRemoteCloseDropsQueuedFrames 验证对端关闭流后，本端排队未发的帧不再发出。
// 对端已删除该流，这些帧到了只会被逐帧丢弃（proxy 侧连续的 not found 日志），慢链路上白占带宽。
func TestRemoteCloseDropsQueuedFrames(t *testing.T) {
	s := NewSession(WithIsDialer(true))
	defer s.Close()
	s.adoptPeer(Hello{SessionID: 42})

	closed := s.OpenStream(1)
	alive := s.OpenStream(2)
	// 还没有隧道连接，帧都留在队列里
	if _, err := closed.Write(make([]byte, 3*maxChunkSize)); err != nil {
		t.Fatalf("write: %v", err)
	}
	closed.MarkRemoteDone()
	if _, err := closed.Write([]byte("late")); err != ErrStreamClosed {
		t.Fatalf("write after remote close err = %v, want %v", err, ErrStreamClosed)
	}
	if _, err := alive.Write([]byte("alive")); err != nil {
		t.Fatalf("write: %v", err)
	}

	tr, conn := newTestTransport()
	s.attach(tr)
	deadline := time.Now().Add(2 * time.Second)
	for len(sendFrameStreams(t, conn.written())) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := sendFrameStreams(t, conn.written()); len(got) != 1 || got[0] != 2 {
		t.Fatalf("frames written for streams %v, want only [2]", got)
	}
}
