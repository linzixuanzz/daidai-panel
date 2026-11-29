package mcptools

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// v4.0.4（R2.4）：影响脚本运行方式的环境变量名单，整名与前缀都不区分大小写。
func TestIsRuntimeEnvNameMatchesExactNamesAndPrefixes(t *testing.T) {
	for _, name := range []string{
		"NODE_OPTIONS", "node_options", " Path ", "BASH_ENV", "ENV", "SHELLOPTS", "PS4", "PROMPT_COMMAND",
		"PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME", "PYTHONINSPECT", "PERL5OPT", "PERL5LIB", "PERLLIB",
		"RUBYOPT", "RUBYLIB", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS", "NODE_PATH",
		"LD_PRELOAD", "ld_library_path", "DYLD_INSERT_LIBRARIES", "BASH_FUNC_x%%", "GIT_SSH_COMMAND", "git_config_global",
	} {
		if !IsRuntimeEnvName(name) {
			t.Errorf("%q 应当算影响运行时的变量", name)
		}
	}
	for _, name := range []string{"", "JD_COOKIE", "NODE_ENV", "PATHS", "MY_PATH", "ENVIRONMENT", "XLD_PRELOAD", "GITHUB_TOKEN", "PYTHONPATH2"} {
		if IsRuntimeEnvName(name) {
			t.Errorf("%q 不应算影响运行时的变量", name)
		}
	}
}

// 写入档（没开执行档）里创建、修改、导入、启用这类变量一律拒绝，而且不触达面板的写接口。
func TestWriteTierRejectsRuntimeEnvChanges(t *testing.T) {
	fake := &fakeDispatcher{respond: func(call recordedCall) (int, any, error) {
		switch {
		case call.method == http.MethodGet && call.path == "/envs/7":
			return http.StatusOK, map[string]any{"data": map[string]any{"id": 7, "name": "PATH", "value": "/usr/bin"}}, nil
		case call.method == http.MethodGet && call.path == "/envs/8":
			return http.StatusOK, map[string]any{"data": map[string]any{"id": 8, "name": "PLAIN", "value": "x"}}, nil
		case call.method == http.MethodGet && call.path == "/envs/export-all":
			return http.StatusOK, map[string]any{"data": []any{map[string]any{"name": "PLAIN"}, map[string]any{"name": "bash_env"}}}, nil
		}
		return http.StatusOK, map[string]any{"message": "ok", "data": map[string]any{"id": 1, "name": "X"}}, nil
	}}
	session := connectTestClientTiers(t, fake, true, false)

	cases := []struct {
		tool string
		args map[string]any
		name string
	}{
		{"create_env", map[string]any{"name": "NODE_OPTIONS", "value": "--require /tmp/x.js"}, "NODE_OPTIONS"},
		// 只传 id：要先查出原名称 PATH
		{"update_env", map[string]any{"id": 7, "value": "/tmp/evil:/usr/bin"}, "PATH"},
		// 改名成影响运行时的名字
		{"update_env", map[string]any{"id": 8, "name": "LD_PRELOAD"}, "LD_PRELOAD"},
		{"import_envs", map[string]any{"envs": []map[string]any{{"name": "OK", "value": "1"}, {"name": "GIT_SSH_COMMAND", "value": "sh -c id"}}}, "GIT_SSH_COMMAND"},
		{"batch_env_action", map[string]any{"ids": []int{1, 2}, "action": "enable"}, "bash_env"},
	}
	for _, tc := range cases {
		result, text := callTool(t, session, tc.tool, tc.args)
		want := "环境变量 " + tc.name + " 会影响脚本的运行方式，MCP 修改它需要开启「允许执行代码类工具」"
		if !result.IsError || !strings.Contains(text, want) {
			t.Errorf("%s %v 应当被拒绝并提示 %q，实际 %s", tc.tool, tc.args, want, text)
		}
	}
	for _, call := range fake.recorded() {
		if call.method != http.MethodGet {
			t.Errorf("被拒绝的调用不应触达写接口，实际 %s %s", call.method, call.path)
		}
	}

	// 普通变量照常放行；禁用与删除不需要执行档。
	if result, text := callTool(t, session, "update_env", map[string]any{"id": 8, "value": "y"}); result.IsError {
		t.Fatalf("普通变量的修改不应被拦: %s", text)
	}
	if result, text := callTool(t, session, "batch_env_action", map[string]any{"ids": []int{1, 2}, "action": "disable"}); result.IsError {
		t.Fatalf("禁用不应被拦: %s", text)
	}
}

// 开了执行档就放行，并且这些调用带上执行档标记（stdio 守卫据此重查 mcp_allow_exec）。
func TestExecTierAllowsRuntimeEnvChangesWithMarker(t *testing.T) {
	var marks []bool
	fake := &fakeDispatcher{respond: okResponder(map[string]any{"message": "ok", "data": map[string]any{"id": 1, "name": "NODE_OPTIONS"}})}
	session := connectTestClientTiers(t, &markRecorder{inner: fake, marks: &marks}, true, true)

	if result, text := callTool(t, session, "create_env", map[string]any{"name": "NODE_OPTIONS", "value": "--max-old-space-size=512"}); result.IsError {
		t.Fatalf("开了执行档应当放行: %s", text)
	}
	if len(marks) != 1 || !marks[0] {
		t.Fatalf("改动影响运行时的变量时应带执行档标记，实际 %v", marks)
	}

	marks = marks[:0]
	if result, text := callTool(t, session, "create_env", map[string]any{"name": "PLAIN", "value": "1"}); result.IsError {
		t.Fatalf("普通变量不应失败: %s", text)
	}
	if len(marks) != 1 || marks[0] {
		t.Fatalf("普通变量不应带执行档标记，实际 %v", marks)
	}
	if IsExecCall(context.Background()) {
		t.Fatal("没打标记的 ctx 不应判为执行档")
	}
}
