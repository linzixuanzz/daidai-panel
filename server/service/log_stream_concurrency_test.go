package service

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// 一边写一边订阅：历史 + 通道里收到的内容拼起来必须正好是完整日志，不漏不重。
func TestTinyLogSubscribeWithHistoryNoGapNoDuplicate(t *testing.T) {
	for round := 0; round < 20; round++ {
		tl, err := NewTinyLog("subscribe-history")
		if err != nil {
			t.Fatalf("new tiny log: %v", err)
		}
		// 总写入次数不超过订阅通道的缓冲（100），排除慢消费者的有意丢弃
		var want strings.Builder
		chunks := make([]string, 90)
		for i := range chunks {
			chunks[i] = fmt.Sprintf("第%d行\n", i)
			want.WriteString(chunks[i])
		}

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// 关闭之后才轮到订阅的拿到的是已关闭通道，不参与比对
				history, sub := tl.SubscribeWithHistory()
				got := append([]byte(nil), history...)
				for data := range sub {
					got = append(got, data...)
				}
				if len(got) > 0 && string(got) != want.String() {
					t.Errorf("订阅到的内容与完整日志不一致：%d 字节，应为 %d 字节", len(got), want.Len())
				}
			}()
		}
		for i, chunk := range chunks {
			// 隔几次就把一个汉字切成两次写，覆盖「半个字符暂存」的情形
			if i%10 == 0 {
				tl.Write([]byte(chunk[:1]))
				chunk = chunk[1:]
			}
			tl.Write([]byte(chunk))
		}
		encoded, err := tl.Close()
		if err != nil {
			t.Fatalf("close: %v", err)
		}
		wg.Wait()
		if text, err := DecompressFromBase64(encoded); err != nil || text != want.String() {
			t.Fatalf("落库内容不一致: %v", err)
		}
	}
}

// 已收口的日志再订阅要立刻得到「已结束」，不能永远等下去。
func TestTinyLogSubscribeAfterCloseReturnsClosedChannel(t *testing.T) {
	tl, err := NewTinyLog("subscribe-closed")
	if err != nil {
		t.Fatalf("new tiny log: %v", err)
	}
	tl.Close()
	history, sub := tl.SubscribeWithHistory()
	if _, ok := <-sub; ok || len(history) != 0 {
		t.Fatal("已收口的日志应返回关闭了的通道")
	}
	tl.Unsubscribe(sub) // 不能重复关闭通道而 panic
}

// 压缩收口期间才打开日志的人：要拿到完整内容，不能是空白。
func TestTinyLogSubscribeAfterCloseReturnsFullHistory(t *testing.T) {
	tl, err := NewTinyLog("subscribe-closed-history")
	if err != nil {
		t.Fatalf("new tiny log: %v", err)
	}
	tl.Write([]byte("第一行\n10%\r20%\n"))
	tl.Close()
	history, sub := tl.SubscribeWithHistory()
	if _, ok := <-sub; ok || string(history) != "第一行\n10%\r20%\n" {
		t.Fatalf("应返回完整日志和关闭了的通道，实际 %q", history)
	}
}

// 流式压缩：大日志、空日志、结尾残留半个字符都能原样还原，临时文件要删掉。
func TestTinyLogCloseStreamingRoundTrip(t *testing.T) {
	for name, content := range map[string]string{
		"空":    "",
		"大日志":  strings.Repeat("进度 10%\r第一行 hello\r\n", 100000),
		"半个字符": "abc\xe5\x91",
	} {
		tl, err := NewTinyLog("round-trip")
		if err != nil {
			t.Fatalf("new tiny log: %v", err)
		}
		tl.Write([]byte(content))
		encoded, err := tl.Close()
		if err != nil {
			t.Fatalf("%s: close: %v", name, err)
		}
		if got, err := DecompressFromBase64(encoded); err != nil || got != content {
			t.Fatalf("%s: 还原结果不一致（%d / %d 字节）: %v", name, len(got), len(content), err)
		}
		if _, err := os.Stat(tl.file.Name()); !os.IsNotExist(err) {
			t.Fatalf("%s: 临时文件应被删除: %v", name, err)
		}
	}
}

// 写入与关闭并发：每次写入都完整落盘（关闭后再写会重新打开追加），不串文件、不 panic。
func TestLogStreamManagerConcurrentWriteAndClose(t *testing.T) {
	mgr := &LogStreamManager{streams: make(map[string]*logFileStream), maxSize: 10 * 1024 * 1024}
	defer mgr.CloseAll()
	dir := t.TempDir()

	var wg sync.WaitGroup
	for f := 0; f < 3; f++ {
		path := filepath.Join(dir, fmt.Sprintf("%d.log", f))
		line := fmt.Sprintf("file-%d\n", f)
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					if err := mgr.Write(path, line); err != nil {
						t.Errorf("write: %v", err)
					}
					if i%50 == 0 {
						mgr.CloseStream(path)
						mgr.IsStreamOpen(path)
					}
				}
			}()
		}
	}
	wg.Wait()

	for f := 0; f < 3; f++ {
		path := filepath.Join(dir, fmt.Sprintf("%d.log", f))
		mgr.CloseStream(path)
		if mgr.IsStreamOpen(path) {
			t.Fatal("关闭后 IsStreamOpen 应为 false")
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != strings.Repeat(fmt.Sprintf("file-%d\n", f), 800) {
			t.Fatalf("文件 %d 内容不对（%d 字节）: %v", f, len(got), err)
		}
	}
}

// 多个协程同时把文件写到上限：上限标记只出现一次，之后不再写入。
func TestLogStreamManagerConcurrentLimitMarkerOnce(t *testing.T) {
	mgr := &LogStreamManager{streams: make(map[string]*logFileStream), maxSize: 100}
	defer mgr.CloseAll()
	path := filepath.Join(t.TempDir(), "limit.log")

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				mgr.Write(path, "0123456789")
			}
		}()
	}
	wg.Wait()
	mgr.CloseStream(path)

	got, err := os.ReadFile(path)
	want := strings.Repeat("0123456789", 10) + "\n[日志文件已达到大小限制，停止写入]"
	if err != nil || string(got) != want {
		t.Fatalf("期望写满 100 字节加一次标记，实际 %q: %v", got, err)
	}
}
