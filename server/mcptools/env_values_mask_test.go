package mcptools

import (
	"net/http"
	"strings"
	"testing"
)

// #205：日志正文与运行输出里出现的环境变量值要换成 ******。

func useEnvValues(t *testing.T, values ...string) {
	t.Helper()
	previous := EnvValueSource
	EnvValueSource = func() []string { return values }
	t.Cleanup(func() { EnvValueSource = previous })
}

// maskedToolOutputs 让四个工具都返回同一段文本，给出各自的完整输出与正文字段。
func maskedToolOutputs(t *testing.T, content string) map[string]map[string]any {
	t.Helper()
	useFastScriptPolling(t)
	fake := &fakeDispatcher{respond: func(call recordedCall) (int, any, error) {
		switch {
		case call.method == http.MethodPost:
			return http.StatusCreated, map[string]any{"run_id": "r1"}, nil
		case strings.HasPrefix(call.path, "/scripts/run/"):
			// 面板按行给运行输出，多行的值会落在好几个元素里
			lines := []any{}
			for _, line := range strings.Split(content, "\n") {
				lines = append(lines, line)
			}
			return http.StatusOK, map[string]any{"data": map[string]any{"logs": lines, "done": true, "exit_code": 0, "status": "success"}}, nil
		}
		return http.StatusOK, map[string]any{"id": 1, "task_id": 3, "status": 0, "content": content}, nil
	}}
	session := connectTestClient(t, fake, true)

	outputs := map[string]map[string]any{}
	for name, args := range map[string]map[string]any{
		"get_task_log": {"id": 3},
		"get_log":      {"id": 1},
		"run_script":   {"path": "demo.py"},
		"run_code":     {"code": "env", "language": "shell"},
	} {
		result, text := callTool(t, session, name, args)
		if result.IsError {
			t.Fatalf("%s 不应失败: %s", name, text)
		}
		out := decodeObject(t, text)
		field := "output"
		if strings.HasPrefix(name, "get_") {
			field = "content"
		}
		out["__text"] = out[field]
		outputs[name] = out
	}
	return outputs
}

func TestEnvValuesMaskedInLogsAndRunOutput(t *testing.T) {
	cases := []struct {
		name    string
		values  []string
		content string
		want    string
		masked  bool
	}{
		{"整段值出现两次都替换", []string{"hello-world-123"}, "a=hello-world-123\nb=hello-world-123 end", "a=******\nb=****** end", true},
		{"值首尾的空白不影响匹配", []string{"  hello-world-123\n"}, "[hello-world-123]", "[******]", true},
		{"7 个字符不替换", []string{"abcdefg"}, "v=abcdefg", "v=abcdefg", false},
		{"8 个字符替换", []string{"abcdefgh"}, "v=abcdefgh", "v=******", true},
		{"没出现的值不带标记", []string{"hello-world-123"}, "一切正常", "一切正常", false},
		{"按 & 拆开的后一段", []string{"ck_aaaaaaaa1&ck_bbbbbbbb2"}, "账号2: ck_bbbbbbbb2", "账号2: ******", true},
		{"JSON 数组写法的某个账号", []string{`["ck_aaaaaaaa1","ck_bbbbbbbb2"]`}, "账号2: ck_bbbbbbbb2", "账号2: ******", true},
		{"&& 分隔的某个账号，账号内每段都不足 8 个字符", []string{"user1&pw1&&user2&pw2"}, "账号1: user1&pw1", "账号1: ******", true},
		{"同名多条合并后反斜杠被转义", []string{`dom\user-pw-1`, "second-acc-2"}, `v=dom\\user-pw-1&second-acc-2 原值 dom\user-pw-1`, "v=******&****** 原值 ******", true},
		{"多行值的某一行", []string{"line-one-secret\r\nline-two-secret"}, "got line-two-secret", "got ******", true},
		{"多行值整段输出", []string{"line-one-secret\nshort\nline-two-secret"}, "<line-one-secret\nshort\nline-two-secret>", "<******>", true},
		{"前缀关系的两个值不留尾巴", []string{"token-12345678", "token-12345678-extra"}, "x=token-12345678-extra y=token-12345678", "x=****** y=******", true},
		{"8 个汉字替换", []string{"一二三四五六七八"}, "口令一二三四五六七八。", "口令******。", true},
		{"7 个汉字不替换", []string{"一二三四五六七"}, "口令一二三四五六七。", "口令一二三四五六七。", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useEnvValues(t, tc.values...)
			for tool, out := range maskedToolOutputs(t, tc.content) {
				if out["__text"] != tc.want {
					t.Errorf("%s 的正文是 %q，期望 %q", tool, out["__text"], tc.want)
				}
				flag, exists := out["env_values_masked"]
				if exists != tc.masked || (tc.masked && flag != true) {
					t.Errorf("%s 的 env_values_masked 是 %v（存在=%v），期望存在=%v", tool, flag, exists, tc.masked)
				}
			}
		})
	}
}

// 先替换、再截断：值跨在 48KB 截断点上时，先截再换会把后半截原样留在开头。
func TestEnvValueAcrossTruncationPointDoesNotLeak(t *testing.T) {
	const secret = "HEADHEADHEAD-TAILTAILTAIL"
	useEnvValues(t, secret)
	// 让截断点正好落在值的中间：值的后 12 个字节 + 后面的填充 = contentBudget
	content := strings.Repeat("a", 1000) + secret + strings.Repeat("z", contentBudget-12)
	for tool, out := range maskedToolOutputs(t, content) {
		text, _ := out["__text"].(string)
		if strings.Contains(text, "TAIL") || out["env_values_masked"] != true {
			t.Errorf("%s 露出了跨截断点的后半截: %q", tool, text[:40])
		}
		if out["content_truncated"] == nil && out["output_truncated"] == nil {
			t.Errorf("%s 仍应当注明截断", tool)
		}
	}
}

func TestNilEnvValueSourceLeavesOutputUntouched(t *testing.T) {
	previous := EnvValueSource
	EnvValueSource = nil
	t.Cleanup(func() { EnvValueSource = previous })
	const content = "a=hello-world-123\n******\nend"
	for tool, out := range maskedToolOutputs(t, content) {
		if _, exists := out["env_values_masked"]; exists || out["__text"] != content {
			t.Errorf("%s 没有取值来源时应当原样返回，实际 %v", tool, out)
		}
	}
}

// 每次调用现取：变量改完，下一次调用就按新值替换。
func TestEnvValueSourceIsReadOnEveryCall(t *testing.T) {
	values := []string{"old-value-1"}
	useEnvValues(t)
	EnvValueSource = func() []string { return values }
	fake := &fakeDispatcher{respond: okResponder(map[string]any{"id": 1, "status": 0, "content": "new-value-2"})}
	session := connectTestClient(t, fake, false)
	if _, text := callTool(t, session, "get_log", map[string]any{"id": 1}); !strings.Contains(text, "new-value-2") {
		t.Fatalf("还不是变量值时不应替换: %s", text)
	}
	values = []string{"new-value-2"}
	if _, text := callTool(t, session, "get_log", map[string]any{"id": 1}); strings.Contains(text, "new-value-2") {
		t.Fatalf("变量改完后下一次调用就应当替换: %s", text)
	}
}

// 脚本内容与任务命令是「读出来改一改再写回去」的字段，不能打码，否则 AI 原样保存会把真实内容覆盖成星号。
// 日志详情里的 command 字段同理。谁要把替换挪成所有输出的统一过滤，这里会红。
func TestEnvValueMaskingDoesNotTouchEditableFields(t *testing.T) {
	const secret = "hello-world-123"
	useEnvValues(t, secret)

	session := connectTestClient(t, &fakeDispatcher{respond: scriptContentResponder("TOKEN = '" + secret + "'")}, false)
	if result, text := callTool(t, session, "read_script", map[string]any{"path": "big.js"}); result.IsError || !strings.Contains(text, secret) || strings.Contains(text, "******") {
		t.Fatalf("read_script 的内容应当原样返回: %s", text)
	}

	session = connectTestClient(t, &fakeDispatcher{respond: okResponder(map[string]any{
		"data": []any{map[string]any{"id": 7, "name": "demo", "status": 1, "command": "task demo.js " + secret}},
	})}, false)
	result, text := callTool(t, session, "get_task", map[string]any{"id": 7})
	if result.IsError || decodeObject(t, text)["command"] != "task demo.js "+secret {
		t.Fatalf("get_task 的 command 应当原样返回: %s", text)
	}
}
