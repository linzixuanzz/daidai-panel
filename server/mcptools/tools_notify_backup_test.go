package mcptools

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestSendNotificationForwardsTargetsAndSummarizes(t *testing.T) {
	fake := &fakeDispatcher{respond: okResponder(map[string]any{
		"message": "通知发送完成，成功 1 个渠道",
		"data": map[string]any{"sent_count": 1, "failed_count": 0, "channel_names": []any{"我的 Bark"}, "errors": []any{},
			"used_all": false, "requested_ids": []any{3}, "content_length": 5},
	})}
	session := connectTestClient(t, fake, true)

	result, text := callTool(t, session, "send_notification", map[string]any{
		"title": " 巡检 ", "content": "失败 2 个", "content_type": "markdown",
		"channel_ids": []int{3}, "channel_names": []string{"我的 Bark"}, "channel_types": []string{"bark"},
	})
	if result.IsError {
		t.Fatalf("send_notification 不应失败: %s", text)
	}
	call := fake.recorded()[0]
	want := map[string]any{
		"title": "巡检", "content": "失败 2 个", "content_type": "markdown",
		"channel_ids": []int64{3}, "channel_names": []string{"我的 Bark"}, "channel_types": []string{"bark"},
	}
	if call.method != http.MethodPost || call.path != "/notifications/send" || !reflect.DeepEqual(call.body, want) {
		t.Fatalf("应当以 POST /notifications/send 转发，实际 %s %s %#v", call.method, call.path, call.body)
	}
	out := decodeObject(t, text)
	if out["sent_count"] != float64(1) || out["used_all"] != false || out["requested_ids"] != nil || out["message"] == nil {
		t.Fatalf("应当整理出发送结果，实际 %s", text)
	}

	// 不点名渠道时请求体里不带任何渠道键：面板把这种请求当广播。
	if result, text := callTool(t, session, "send_notification", map[string]any{"title": "t", "content": "c"}); result.IsError {
		t.Fatalf("广播不应失败: %s", text)
	}
	if body := fake.recorded()[1].body; !reflect.DeepEqual(body, map[string]any{"title": "t", "content": "c"}) {
		t.Fatalf("广播的请求体不应带渠道键，实际 %#v", body)
	}

	for _, args := range []map[string]any{{"title": " ", "content": "c"}, {"title": "t", "content": "c", "channel_ids": []int{0}}} {
		if result, text := callTool(t, session, "send_notification", args); !result.IsError {
			t.Errorf("参数 %v 应当报错，实际 %s", args, text)
		}
	}
	if len(fake.recorded()) != 2 {
		t.Fatal("参数校验失败时不应调用面板接口")
	}
}

func TestListAndCreateBackup(t *testing.T) {
	backupPath := "/app/Dumb-Panel/backups/nightly.enc"
	fake := &fakeDispatcher{respond: func(call recordedCall) (int, any, error) {
		switch {
		case call.method == http.MethodGet && call.path == "/system/backups":
			return http.StatusOK, map[string]any{"data": []any{map[string]any{"name": "a.tar.gz", "size": 100, "created_at": "2026-09-18T10:00:00Z"}}}, nil
		case call.method == http.MethodPost && call.path == "/system/backup":
			return http.StatusOK, map[string]any{"message": "备份成功", "data": map[string]any{"path": backupPath}}, nil
		}
		return http.StatusTeapot, map[string]any{"error": "unexpected"}, nil
	}}
	session := connectTestClient(t, fake, true)

	result, text := callTool(t, session, "list_backups", nil)
	if out := decodeObject(t, text); result.IsError || out["total"] != float64(1) {
		t.Fatalf("list_backups 应当返回备份列表，实际 %s", text)
	}

	result, text = callTool(t, session, "create_backup", map[string]any{"name": " nightly ", "password": "p@ss", "include": []string{"tasks", "ENV_VARS"}})
	if result.IsError {
		t.Fatalf("create_backup 不应失败: %s", text)
	}
	call := fake.recorded()[1]
	want := map[string]any{"name": "nightly", "password": "p@ss", "selection": map[string]bool{"tasks": true, "env_vars": true}}
	if !reflect.DeepEqual(call.body, want) {
		t.Fatalf("include 应当换成面板的 selection，实际 %#v", call.body)
	}
	if out := decodeObject(t, text); out["filename"] != "nightly.enc" || out["path"] != backupPath {
		t.Fatalf("应当从绝对路径里取出文件名，实际 %s", text)
	}

	// 默认备份全部：请求体不带 selection，由面板补默认值。
	if result, text := callTool(t, session, "create_backup", nil); result.IsError {
		t.Fatalf("默认备份不应失败: %s", text)
	}
	if body := fake.recorded()[2].body; !reflect.DeepEqual(body, map[string]any{}) {
		t.Fatalf("什么都不传时请求体应当为空对象，实际 %#v", body)
	}

	backupPath = `C:\daidai\data\backups\win.tar.gz`
	if _, text := callTool(t, session, "create_backup", nil); decodeObject(t, text)["filename"] != "win.tar.gz" {
		t.Fatalf("Windows 路径也要能取出文件名，实际 %s", text)
	}

	before := len(fake.recorded())
	if result, _ := callTool(t, session, "create_backup", map[string]any{"include": []string{"users"}}); !result.IsError {
		t.Fatal("未知的备份项应当报错")
	}
	if len(fake.recorded()) != before {
		t.Fatal("参数校验失败时不应调用面板接口")
	}
}

// v4.0.4（R1.5）：MCP 只认应用身份后，删除 / 恢复备份（只挂了 RequireAdmin 的接口）永远调不到，
// 这两个工具已删除；list_backups 的描述要说清这两件事只能在网页端做，免得 AI 去找不存在的工具。
func TestBackupToolsUnreachableByAppsAreRemoved(t *testing.T) {
	session := connectTestClient(t, &fakeDispatcher{respond: okResponder(map[string]any{})}, true)
	tools := listedTools(t, session)
	for _, name := range []string{"restore_backup", "delete_backup"} {
		if _, ok := tools[name]; ok {
			t.Errorf("%s 应用凭据调不到，不应注册", name)
		}
	}
	if description := tools["list_backups"].Description; !strings.Contains(description, "网页端") || strings.Contains(description, "restore_backup") {
		t.Errorf("list_backups 的描述应当说明删除与恢复只能在网页端操作: %s", description)
	}
}
