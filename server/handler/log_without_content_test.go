package handler_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"daidai-panel/database"
	"daidai-panel/model"
	"daidai-panel/testutil"
)

// GET /logs 默认带 content；with_content=0 只少这一个键，其余字段（含任务名）一致。仪表板的 recent_logs 不带 content。
func TestLogListWithoutContentAndDashboardOmitContent(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newProtectedRouter()
	user := testutil.MustCreateUser(t, "log-no-content", "viewer")
	headers := map[string]string{"Authorization": "Bearer " + testutil.MustCreateAccessToken(t, user.Username, user.Role)}

	task := mustCreateStreamTask(t, "no-content-task", model.TaskStatusEnabled)
	status, duration, logPath, endedAt := model.LogStatusSuccess, 1.5, "task_1/a.log", time.Now()
	record := &model.TaskLog{TaskID: task.ID, Content: "encoded-content", Status: &status, Duration: &duration,
		LogPath: &logPath, StartedAt: endedAt.Add(-time.Second), EndedAt: &endedAt}
	if err := database.DB.Create(record).Error; err != nil {
		t.Fatalf("create log: %v", err)
	}

	get := func(path string, out any) {
		t.Helper()
		rec := performRequest(engine, http.MethodGet, path, headers)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d body=%s", path, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: decode: %v", path, err)
		}
	}
	type listResp struct {
		Data  []map[string]any `json:"data"`
		Total int              `json:"total"`
	}

	var full, slim listResp
	get("/api/v1/logs?keyword=no-content", &full)
	get("/api/v1/logs?keyword=no-content&with_content=0", &slim)
	if len(full.Data) != 1 || full.Data[0]["content"] != "encoded-content" {
		t.Fatalf("默认应返回 content，实际 %v", full.Data)
	}
	if len(slim.Data) != 1 || slim.Total != 1 {
		t.Fatalf("with_content=0 应照常返回 1 条，实际 %+v", slim)
	}
	if _, exists := slim.Data[0]["content"]; exists {
		t.Fatal("with_content=0 不应返回 content")
	}
	delete(full.Data[0], "content")
	wantJSON, _ := json.Marshal(full.Data[0])
	gotJSON, _ := json.Marshal(slim.Data[0])
	if string(wantJSON) != string(gotJSON) || slim.Data[0]["task_name"] != "no-content-task" {
		t.Fatalf("除 content 外应完全一致：\n默认 %s\n精简 %s", wantJSON, gotJSON)
	}

	var dashboard struct {
		Data struct {
			RecentLogs []map[string]any `json:"recent_logs"`
		} `json:"data"`
	}
	get("/api/v1/system/dashboard", &dashboard)
	if len(dashboard.Data.RecentLogs) != 1 || dashboard.Data.RecentLogs[0]["task_name"] != "no-content-task" {
		t.Fatalf("recent_logs 应有 1 条且带任务名，实际 %v", dashboard.Data.RecentLogs)
	}
	if _, exists := dashboard.Data.RecentLogs[0]["content"]; exists {
		t.Fatal("recent_logs 不应返回 content")
	}
}
