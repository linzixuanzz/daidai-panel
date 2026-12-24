package service

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"daidai-panel/model"
	"daidai-panel/testutil"
)

// stepReader 每次 Read 只给一段，模拟脚本分几次写出来的输出。
type stepReader struct{ steps []string }

func (r *stepReader) Read(p []byte) (int, error) {
	if len(r.steps) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.steps[0])
	if r.steps[0] = r.steps[0][n:]; r.steps[0] == "" {
		r.steps = r.steps[1:]
	}
	return n, nil
}

func pumpSteps(steps ...string) []string {
	var chunks []string
	pumpTerminalChunks(bufio.NewReaderSize(&stepReader{steps: steps}, 256*1024), func(chunk string) {
		chunks = append(chunks, chunk)
	})
	return chunks
}

func assertChunks(t *testing.T, name string, got, want []string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") || len(got) != len(want) {
		t.Fatalf("%s: 期望 %q，实际 %q", name, want, got)
	}
}

// 就绪的完整行合并成一块；\r\n 被拆在两次读里时仍是一对；没换行的尾巴等到结束才发。
func TestPumpTerminalChunksBatchesReadyLines(t *testing.T) {
	assertChunks(t, "合并", pumpSteps("a\nb\r\nc\rd\ne"), []string{"a\nb\r\nc\rd\n", "e"})
	assertChunks(t, "CR 与 LF 分两次到", pumpSteps("a\r", "\nb\n"), []string{"a\r\nb\n"})
	assertChunks(t, "裸 CR 后面跟着新内容", pumpSteps("10%\r", "20%\r", "ok\n"), []string{"10%\r", "20%\rok\n"})
	assertChunks(t, "连续 CR", pumpSteps("a\r\r\n\n"), []string{"a\r\r\n\n"})
	assertChunks(t, "结尾是裸 CR", pumpSteps("a\r"), []string{"a\r"})
	assertChunks(t, "空输出", pumpSteps(), nil)
}

// 单块不超过 32KB、不切断 UTF-8 字符、拼起来逐字节等于原输出；超长行也一样。
func TestPumpTerminalChunksLimitKeepsBytesAndRunes(t *testing.T) {
	for name, input := range map[string]string{
		"多行":           strings.Repeat("第一行中文内容\r\n进度\r", 20000),
		"超长行":          "x" + strings.Repeat("呆", 50000) + "\n尾",
		"CRLF 正好跨在上限上": strings.Repeat("x", terminalChunkLimit-1) + "\r\nend\n",
	} {
		chunks := pumpSteps(input)
		for _, chunk := range chunks {
			if len(chunk) > terminalChunkLimit || !utf8.ValidString(chunk) {
				t.Fatalf("%s: 有一块 %d 字节（上限 %d）或切断了字符", name, len(chunk), terminalChunkLimit)
			}
		}
		if strings.Join(chunks, "") != input {
			t.Fatalf("%s: 拼起来与原输出不一致", name)
		}
		// 还原成逐行后也不能把 \r\n 拆开
		var lines []string
		feed, flush := newLineOutput(func(line string) { lines = append(lines, line) })
		for _, chunk := range chunks {
			feed(chunk)
		}
		flush()
		if strings.Join(lines, "") != input {
			t.Fatalf("%s: 逐行还原后与原输出不一致", name)
		}
		for _, line := range lines[:len(lines)-1] {
			if terminalLineEnd(line) != len(line) {
				t.Fatalf("%s: 还原出来的不是单独一行：%.80q", name, line)
			}
		}
	}
}

// 实时性：写端还开着、没有后续输出时，已写完的行必须立刻发出来。
func TestPumpTerminalChunksEmitsBeforeBlocking(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	got := make(chan string, 4)
	go pumpTerminalChunks(bufio.NewReader(reader), func(chunk string) { got <- chunk })
	for _, line := range []string{"第一行\n", "第二行\n"} {
		if _, err := writer.Write([]byte(line)); err != nil {
			t.Fatalf("write: %v", err)
		}
		select {
		case chunk := <-got:
			if chunk != line {
				t.Fatalf("期望 %q，实际 %q", line, chunk)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%q 没有立刻发出来", line)
		}
	}
}

func writeBatchShellScript(t *testing.T, content string) *CommandExecutionPlan {
	t.Helper()
	requireBash(t)
	testutil.SetupTestEnv(t)
	path := filepath.Join(t.TempDir(), "batch.sh")
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return &CommandExecutionPlan{Interpreter: "bash", FullPath: path}
}

// 截断仍按行算：写满上限的那一行保留完整，提示只出现一次，不会多写一整块。
func TestRunSingleCommandTruncatesAtLineBoundary(t *testing.T) {
	plan := writeBatchShellScript(t, "printf '12345678\\n%.0s' $(seq 1 5000)\n")
	var out strings.Builder
	if _, _, err := runSingleCommand(plan, 30, map[string]string{}, 20, func(chunk string) { out.WriteString(chunk) }); err != nil {
		t.Fatalf("run: %v", err)
	}
	want := strings.Repeat("12345678\n", 3) + "\n[日志已截断，超过最大大小限制]"
	if out.String() != want {
		t.Fatalf("期望 %q，实际 %.200q", want, out.String())
	}
}

// conc 的输出与逐行发送时逐字节一致：每行（含裸 CR 段、空行、没换行的结尾）各一个前缀，超时提示整条只有一个前缀。
func TestRunConcurrentCommandPrefixesEveryLine(t *testing.T) {
	plan := writeBatchShellScript(t, "printf 'a\\n\\n10%%\\r20%%\\r\\nend'\nexec sleep 30\n")
	plan.Mode, plan.EnvName, plan.AccountSpec = commandModeConc, "CK", "1"
	var out strings.Builder
	if _, _, err := runConcurrentCommand(plan, 1, map[string]string{"CK": "v1"}, 1<<20, func(chunk string) { out.WriteString(chunk) }); err != nil {
		t.Fatalf("run: %v", err)
	}
	want := "[CK#1] 开始执行\n[CK#1] a\n[CK#1] \n[CK#1] 10%\r[CK#1] 20%\r\n[CK#1] end\n" +
		"[CK#1] \n[任务超时，已在 1 秒后终止]\n[CK#1] 执行完成，退出码 -1\n"
	if !strings.HasSuffix(out.String(), want) {
		t.Fatalf("期望以 %q 结尾，实际 %q", want, out.String())
	}
}

// 订阅钩子每行都要带前缀，多行一起到也一样。
func TestSubscriptionHookPrefixesEveryLine(t *testing.T) {
	requireBash(t)
	testutil.SetupTestEnv(t)
	sub := &model.Subscription{ID: 9, Name: "demo", Type: model.SubTypeGitRepo, URL: "https://example.com/o/r.git", SaveDir: "o_r",
		HookScript: `printf 'one\ntwo\nthree'`}
	var lines []string
	if err := runSubscriptionHookIfConfigured(sub, func(line string) { lines = append(lines, line) }); err != nil {
		t.Fatalf("run hook: %v", err)
	}
	assertChunks(t, "订阅钩子", lines, []string{"[执行订阅钩子]", "[hook] one\n", "[hook] two\n", "[hook] three", "[订阅钩子完成]"})
}
