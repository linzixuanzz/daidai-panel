package service

import (
	"sync"
	"testing"
	"time"

	"daidai-panel/database"
	"daidai-panel/model"
	panelcron "daidai-panel/pkg/cron"
	"daidai-panel/testutil"
)

// issue #191：排队中的任务被停止后，留在队列里的请求必须作废，worker 轮到时不再执行；
// 取消之后新入队的请求不受影响，照常执行。
func TestSchedulerV2CancelQueuedDropsPendingRequestButKeepsLaterOnes(t *testing.T) {
	handler := newFakeSchedulerHandler(0)
	release := make(chan struct{})
	var mu sync.Mutex
	var executed []*ExecutionRequest
	handler.runFunc = func(req *ExecutionRequest) {
		mu.Lock()
		executed = append(executed, req)
		mu.Unlock()
		// 任务 1 是占位任务：占住唯一的 worker，让后面的请求稳稳停在队列里。
		if req.TaskID == 1 {
			<-release
		}
	}

	scheduler := newTestScheduler(t, 1, handler)
	scheduler.Start()

	if err := scheduler.Enqueue(newTestRequest(1, false)); err != nil {
		t.Fatalf("enqueue blocker: %v", err)
	}
	handler.waitForStarts(t, 1, 5*time.Second)

	canceled := newTestRequest(2, false)
	if err := scheduler.Enqueue(canceled); err != nil {
		t.Fatalf("enqueue request to cancel: %v", err)
	}
	scheduler.CancelQueued(2)

	later := newTestRequest(2, false)
	if err := scheduler.Enqueue(later); err != nil {
		t.Fatalf("enqueue request after cancel: %v", err)
	}
	// 哨兵任务：它跑完说明队列里排在它前面的请求都已经被处理过了。
	if err := scheduler.Enqueue(newTestRequest(3, false)); err != nil {
		t.Fatalf("enqueue sentinel: %v", err)
	}

	close(release)
	handler.waitForFinishes(t, 3, 5*time.Second)

	mu.Lock()
	defer mu.Unlock()
	task2Runs := 0
	for _, req := range executed {
		if req == canceled {
			t.Fatal("取消排队之前排上的请求不能再被执行")
		}
		if req.TaskID == 2 {
			task2Runs++
			if req != later {
				t.Fatalf("任务 2 执行的应是取消之后新入队的请求")
			}
		}
	}
	if task2Runs != 1 {
		t.Fatalf("取消之后新入队的请求应照常执行一次，实际 %d 次", task2Runs)
	}
}

// 随机延迟期间被取消的请求，延迟到期后不能再入队；没被取消的照常重新入队。
// 这里不启动 worker，直接看队列长度，只验证 EnqueueDelayed 自己的判断。
func TestSchedulerV2CancelQueuedStopsDelayedRequeue(t *testing.T) {
	scheduler := NewSchedulerV2(SchedulerConfig{
		WorkerCount:  1,
		QueueSize:    8,
		RateInterval: time.Hour,
	}, newFakeSchedulerHandler(0))
	t.Cleanup(scheduler.Stop)

	// 模拟 worker 取走请求、判定需要随机延迟：请求先正常入队拿到序号，再从队列里取出来交给 EnqueueDelayed。
	canceled := newTestRequest(7, false)
	if err := scheduler.Enqueue(canceled); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	<-scheduler.taskQueue
	scheduler.CancelQueued(7)
	scheduler.EnqueueDelayed(time.Millisecond, func() *ExecutionRequest { return canceled })

	time.Sleep(100 * time.Millisecond)
	if got := scheduler.GetQueueLength(); got != 0 {
		t.Fatalf("延迟期间被取消的请求不能再入队，队列长度 %d", got)
	}

	// 对照：取消之后才排上的请求，延迟到期照常入队（沿用自己的序号，不受截止线影响）。
	kept := newTestRequest(7, false)
	if err := scheduler.Enqueue(kept); err != nil {
		t.Fatalf("enqueue kept: %v", err)
	}
	<-scheduler.taskQueue
	scheduler.EnqueueDelayed(time.Millisecond, func() *ExecutionRequest { return kept })

	deadline := time.Now().Add(5 * time.Second)
	for scheduler.GetQueueLength() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := scheduler.GetQueueLength(); got != 1 {
		t.Fatalf("未被取消的请求延迟到期后应重新入队，队列长度 %d", got)
	}
}

// 调度器为 nil 时 CancelQueued 不能 panic（与 Enqueue / AddJob 一致）；
// 没走 NewSchedulerV2、直接构造的调度器也要能用。
func TestSchedulerV2CancelQueuedIsNilSafe(t *testing.T) {
	var nilScheduler *SchedulerV2
	nilScheduler.CancelQueued(1)

	bare := &SchedulerV2{}
	bare.CancelQueued(1)
	if bare.isQueuedRequestCanceled(&ExecutionRequest{TaskID: 1}) {
		t.Fatal("没有入队序号的请求不能被判成已取消")
	}
}

// issue #191：判断 cron 回调是不是休眠 / 暂停之后迟到的补跑。
func TestIsMissedCronFire(t *testing.T) {
	cases := []struct {
		name       string
		expression string
		firedAt    time.Time
		want       bool
	}{
		{name: "每天 03:00 准点（晚 50ms）不跳", expression: "0 3 * * *", firedAt: time.Date(2026, 12, 3, 3, 0, 0, int(50*time.Millisecond), time.Local), want: false},
		{name: "每天 03:00 的任务 5 小时后才触发要跳", expression: "0 3 * * *", firedAt: time.Date(2026, 12, 3, 8, 0, 0, 0, time.Local), want: true},
		{name: "每 5 分钟的任务准点不跳", expression: "*/5 * * * *", firedAt: time.Date(2026, 12, 3, 10, 5, 0, int(50*time.Millisecond), time.Local), want: false},
		{name: "每 5 分钟的任务在非整点迟到触发要跳", expression: "*/5 * * * *", firedAt: time.Date(2026, 12, 3, 10, 7, 30, 0, time.Local), want: true},
		{name: "每 5 分钟的任务迟到 40 秒仍在容差内不跳", expression: "*/5 * * * *", firedAt: time.Date(2026, 12, 3, 10, 5, 40, 0, time.Local), want: false},
		{name: "秒级任务不跳", expression: "*/10 * * * * *", firedAt: time.Date(2026, 12, 3, 10, 7, 33, 0, time.Local), want: false},
		{name: "每秒任务不跳", expression: "* * * * * *", firedAt: time.Date(2026, 12, 3, 23, 59, 59, int(900*time.Millisecond), time.Local), want: false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			schedule, err := panelcron.ParseSchedule(testCase.expression)
			if err != nil {
				t.Fatalf("parse %q: %v", testCase.expression, err)
			}
			if got := isMissedCronFire(schedule, testCase.firedAt); got != testCase.want {
				t.Fatalf("isMissedCronFire(%q, %s) = %v, want %v", testCase.expression, testCase.firedAt, got, testCase.want)
			}
		})
	}
}

// issue #191：开关开着时，迟到的定时触发不入队、不改 status，只记跳过原因；关掉则照常入队。
// 直接调用 AddJob 挂上的 cron 回调：计划时间是每年 1 月 1 日 03:00，此刻调用必然是「迟到」的。
func TestSchedulerV2CronCallbackSkipsMissedFireUnlessDisabled(t *testing.T) {
	testutil.SetupTestEnv(t)

	now := time.Now()
	if now.Month() == time.January && now.Day() == 1 && now.Hour() == 3 && now.Minute() <= 1 {
		t.Skip("恰好处在计划时间点附近，这一刻的调用不算迟到")
	}

	cases := []struct {
		name         string
		switchValue  string
		wantEnqueued bool
	}{
		{name: "开关开（默认）跳过补跑", switchValue: "", wantEnqueued: false},
		{name: "开关关照常补跑", switchValue: "false", wantEnqueued: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.switchValue != "" {
				if err := model.SetConfig("skip_missed_schedules", testCase.switchValue); err != nil {
					t.Fatalf("set skip_missed_schedules: %v", err)
				}
				t.Cleanup(func() { _ = model.SetConfig("skip_missed_schedules", "true") })
			}

			task := &model.Task{
				Name:           "错过的定时-" + testCase.name,
				Command:        "echo hi",
				TaskType:       model.TaskTypeCron,
				CronExpression: "0 3 1 1 *",
				Status:         model.TaskStatusEnabled,
			}
			if err := database.DB.Create(task).Error; err != nil {
				t.Fatalf("create task: %v", err)
			}

			// 不启动调度器：没有 worker 取请求，入没入队直接看队列长度。
			scheduler := NewSchedulerV2(SchedulerConfig{WorkerCount: 1, QueueSize: 8, RateInterval: time.Hour}, newFakeSchedulerHandler(0))
			t.Cleanup(scheduler.Stop)
			if err := scheduler.AddJob(task); err != nil {
				t.Fatalf("add job: %v", err)
			}
			entryIDs := scheduler.entryMap[task.ID]
			if len(entryIDs) != 1 {
				t.Fatalf("expected one cron entry, got %d", len(entryIDs))
			}
			scheduler.cron.Entry(entryIDs[0]).Job.Run()

			var stored model.Task
			if err := database.DB.First(&stored, task.ID).Error; err != nil {
				t.Fatalf("reload task: %v", err)
			}
			if testCase.wantEnqueued {
				if got := scheduler.GetQueueLength(); got != 1 {
					t.Fatalf("开关关闭时迟到的触发应照常入队，队列长度 %d", got)
				}
				if stored.Status != model.TaskStatusQueued {
					t.Fatalf("照常入队后 status 应为排队中，实际 %v", stored.Status)
				}
				return
			}

			if got := scheduler.GetQueueLength(); got != 0 {
				t.Fatalf("开关开着时迟到的触发不能入队，队列长度 %d", got)
			}
			if stored.Status != model.TaskStatusEnabled {
				t.Fatalf("跳过补跑不能改 status，实际 %v", stored.Status)
			}
			if stored.LastSkipReason != SkipReasonMissedSchedule || stored.LastSkipAt == nil {
				t.Fatalf("跳过补跑应记下跳过原因与时间，实际 %q / %v", stored.LastSkipReason, stored.LastSkipAt)
			}
		})
	}
}
