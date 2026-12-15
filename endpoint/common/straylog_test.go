package common

import (
	"fmt"
	"strings"
	"testing"
)

// TestStrayLogMergesLateFrames 验证已关闭流的迟到帧只打一行开头和一行汇总，
// 且与其他流的帧交错到达时也能合并
func TestStrayLogMergesLateFrames(t *testing.T) {
	var lines []string
	logf := func(format string, args ...interface{}) { lines = append(lines, fmt.Sprintf(format, args...)) }

	var l StrayLog
	for i := 0; i < 100; i++ {
		l.Add(7, 3, 1000, logf)
		l.Sweep(7, logf) // 其他流的正常帧
	}
	l.Add(7, 4, 10, logf)
	if len(lines) != 2 {
		t.Fatalf("lines = %q, want one line per stream before they go quiet", lines)
	}

	// 安静一段时间后输出汇总
	for _, e := range l.entries {
		e.last = e.last.Add(-strayQuiet)
	}
	l.Sweep(7, logf)
	want := []string{
		"connID 7:3 not found, discarding late frames",
		"connID 7:4 not found, discarding late frames",
		"connID 7:3 not found, discarded 100 late frame(s), 100000 bytes",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if len(l.entries) != 0 {
		t.Fatalf("entries not cleared: %d", len(l.entries))
	}
}
