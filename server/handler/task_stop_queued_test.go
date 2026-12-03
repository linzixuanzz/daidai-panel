package handler_test

import (
	"fmt"
	"net/http"
	"testing"

	"daidai-panel/database"
	"daidai-panel/model"
	"daidai-panel/service"
	"daidai-panel/testutil"
)

// issue #191：停止排队中的任务 = 取消排队。
// 这次根本没执行，所以只能把状态放回空闲，不能改「上次结果」、不能写 task_log；
// 禁用任务被手动运行后排队，取消后要落回禁用。
// 原来停止排队中的任务会把 last_run_status 写成「已终止」、提示「任务已停止」，请求还留在队列里照样执行。
// 「请求从队列里作废、worker 不再执行」由 service 包的 TestSchedulerV2CancelQueued* 钉住。
func TestStopQueuedTaskCancelsQueueWithoutTouchingLastRun(t *testing.T) {
	testutil.SetupTestEnv(t)
	service.ShutdownSchedulerV2()

	engine := newProtectedRouter()
	user := testutil.MustCreateUser(t, "stop-queued-cancel-operator", "operator")
	token := testutil.MustCreateAccessToken(t, user.Username, user.Role)
	headers := map[string]string{"Authorization": "Bearer " + token}

	// 不启动的调度器：请求入队后一直停在队列里，任务状态稳定在排队中。
	idle := newIdleScheduler(t)

	success := model.RunSuccess
	cases := []struct {
		name       string
		status     float64
		wantStatus float64
	}{
		{name: "排队中的启用任务", status: model.TaskStatusEnabled, wantStatus: model.TaskStatusEnabled},
		{name: "手动运行后排队的禁用任务", status: model.TaskStatusDisabled, wantStatus: model.TaskStatusDisabled},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			task := mustCreateTaskWithStatus(t, testCase.name, model.TaskTypeManual, "", testCase.status)
			if err := database.DB.Model(&model.Task{}).Where("id = ?", task.ID).
				Update("last_run_status", success).Error; err != nil {
				t.Fatalf("seed last run status: %v", err)
			}
			if err := idle.RunNow(task.ID); err != nil {
				t.Fatalf("run task: %v", err)
			}
			if stored := reloadTaskRow(t, task.ID); stored.Status != model.TaskStatusQueued {
				t.Fatalf("前置条件不成立：任务应处于排队中，实际 %v", stored.Status)
			}

			rec := performRequest(engine, http.MethodPut, taskActionPath(task, "stop"), headers)
			if rec.Code != http.StatusOK {
				t.Fatalf("停止排队中的任务应返回 200，实际 %d: %s", rec.Code, rec.Body.String())
			}

			after := reloadTaskRow(t, task.ID)
			if after.Status != testCase.wantStatus {
				t.Errorf("取消排队后 status 应为 %v，实际 %v", testCase.wantStatus, after.Status)
			}
			if after.LastRunStatus == nil || *after.LastRunStatus != success {
				t.Errorf("取消排队不能改「上次结果」，期望 %d，实际 %s", success, describeIntPointer(after.LastRunStatus))
			}
			var logCount int64
			database.DB.Model(&model.TaskLog{}).Where("task_id = ?", task.ID).Count(&logCount)
			if logCount != 0 {
				t.Errorf("取消排队不能写 task_log，实际 %d 条", logCount)
			}
			if message, _ := decodeJSONMap(t, rec)["message"].(string); message != "已取消排队" {
				t.Errorf("取消排队应提示「已取消排队」，实际 %q", message)
			}
		})
	}
}

// 批量停止要覆盖排队中的任务并计数（issue #191：原来批量停止对排队中的任务直接跳过，什么都不做）。
// 空闲任务照旧跳过、不计数。
func TestBatchStopCancelsQueuedTasks(t *testing.T) {
	testutil.SetupTestEnv(t)
	service.ShutdownSchedulerV2()

	engine := newProtectedRouter()
	user := testutil.MustCreateUser(t, "batch-stop-queued-operator", "operator")
	token := testutil.MustCreateAccessToken(t, user.Username, user.Role)
	headers := map[string]string{"Authorization": "Bearer " + token}

	idle := newIdleScheduler(t)

	success := model.RunSuccess
	queuedEnabled := mustCreateTaskWithStatus(t, "批量停止-排队中的启用任务", model.TaskTypeManual, "", model.TaskStatusEnabled)
	queuedDisabled := mustCreateTaskWithStatus(t, "批量停止-排队中的禁用任务", model.TaskTypeManual, "", model.TaskStatusDisabled)
	idleTask := mustCreateTaskWithStatus(t, "批量停止-空闲任务", model.TaskTypeManual, "", model.TaskStatusEnabled)
	for _, task := range []*model.Task{queuedEnabled, queuedDisabled, idleTask} {
		if err := database.DB.Model(&model.Task{}).Where("id = ?", task.ID).
			Update("last_run_status", success).Error; err != nil {
			t.Fatalf("seed last run status: %v", err)
		}
	}
	for _, task := range []*model.Task{queuedEnabled, queuedDisabled} {
		if err := idle.RunNow(task.ID); err != nil {
			t.Fatalf("run %q: %v", task.Name, err)
		}
	}

	body := fmt.Sprintf(`{"ids":[%d,%d,%d],"action":"stop"}`, queuedEnabled.ID, queuedDisabled.ID, idleTask.ID)
	rec := performJSONRequest(engine, http.MethodPut, "/api/v1/tasks/batch", body, headers, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("批量停止应返回 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if count, _ := decodeJSONMap(t, rec)["count"].(float64); count != 2 {
		t.Errorf("批量停止应计入 2 个排队中的任务，实际 %v", count)
	}

	if got := reloadTaskRow(t, queuedEnabled.ID).Status; got != model.TaskStatusEnabled {
		t.Errorf("排队中的启用任务被批量停止后应回到启用，实际 %v", got)
	}
	if got := reloadTaskRow(t, queuedDisabled.ID).Status; got != model.TaskStatusDisabled {
		t.Errorf("排队中的禁用任务被批量停止后应回到禁用，实际 %v", got)
	}
	for _, task := range []*model.Task{queuedEnabled, queuedDisabled, idleTask} {
		stored := reloadTaskRow(t, task.ID)
		if stored.LastRunStatus == nil || *stored.LastRunStatus != success {
			t.Errorf("%q 的「上次结果」不能被批量停止改掉，实际 %s", task.Name, describeIntPointer(stored.LastRunStatus))
		}
	}
	if got := reloadTaskRow(t, idleTask.ID).Status; got != model.TaskStatusEnabled {
		t.Errorf("空闲任务不能被批量停止改状态，实际 %v", got)
	}
}
