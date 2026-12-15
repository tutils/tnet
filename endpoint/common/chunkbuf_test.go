package common

import (
	"io"
	"runtime"
	"testing"
	"time"
)

// TestChunkBufReleasesConsumedChunks 验证读完的数据块不会继续被接收缓冲引用。
// 长连接上缓冲一直有数据时，已读走的块原本要等切片扩容才释放，内存占用会远超窗口。
func TestChunkBufReleasesConsumedChunks(t *testing.T) {
	b := newChunkBuf(4 << 20)
	released := make(chan struct{})
	first := make([]byte, 1<<20)
	runtime.SetFinalizer(&first[0], func(*byte) { close(released) })
	if err := b.Push(first, 0, nil); err != nil {
		t.Fatalf("push: %v", err)
	}
	first = nil
	// 第二块留在缓冲里，切片的底层数组因此仍然存活
	if err := b.Push(make([]byte, 16), 0, nil); err != nil {
		t.Fatalf("push: %v", err)
	}
	if n, err := io.ReadFull(b, make([]byte, 1<<20)); err != nil || n != 1<<20 {
		t.Fatalf("read = %d, %v", n, err)
	}

	for i := 0; i < 20; i++ {
		runtime.GC()
		select {
		case <-released:
			runtime.KeepAlive(b)
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("consumed chunk is still referenced by the buffer")
}
