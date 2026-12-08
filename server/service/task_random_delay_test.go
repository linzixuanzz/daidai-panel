package service

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"daidai-panel/config"
	"daidai-panel/model"
	"daidai-panel/testutil"
)

func TestResolveTaskRandomDelaySeconds(t *testing.T) {
	testutil.SetupTestEnv(t)

	model.SetConfig("random_delay", "15")
	model.SetConfig("random_delay_extensions", ".py,.sh")

	t.Run("inherits global delay when task value is nil and extension matches", func(t *testing.T) {
		task := &model.Task{Command: "task demo.py"}
		if got := resolveTaskRandomDelaySeconds(task, nil); got != 15 {
			t.Fatalf("expected inherited delay 15, got %d", got)
		}
	})

	t.Run("skips inherited delay when extension does not match", func(t *testing.T) {
		task := &model.Task{Command: "task demo.js"}
		if got := resolveTaskRandomDelaySeconds(task, nil); got != 0 {
			t.Fatalf("expected inherited delay 0, got %d", got)
		}
	})

	t.Run("explicit zero disables random delay", func(t *testing.T) {
		zero := 0
		task := &model.Task{Command: "task demo.py", RandomDelaySeconds: &zero}
		if got := resolveTaskRandomDelaySeconds(task, nil); got != 0 {
			t.Fatalf("expected explicit disable to return 0, got %d", got)
		}
	})

	t.Run("custom task value overrides global delay", func(t *testing.T) {
		custom := 42
		task := &model.Task{Command: "echo demo", RandomDelaySeconds: &custom}
		if got := resolveTaskRandomDelaySeconds(task, nil); got != 42 {
			t.Fatalf("expected custom delay 42, got %d", got)
		}
	})

	t.Run("now mode skips inherited delay", func(t *testing.T) {
		task := &model.Task{Command: "task demo.py now"}
		plan := &CommandExecutionPlan{SkipRandomDelay: true}
		if got := resolveTaskRandomDelaySeconds(task, plan); got != 0 {
			t.Fatalf("expected now mode to skip delay, got %d", got)
		}
	})
}

func TestShouldApplyRandomDelayForTrigger(t *testing.T) {
	// A5：定时与开机都是无人值守的自动触发，需要随机延迟错峰；只有手动执行立即运行。
	cases := []struct {
		trigger string
		want    bool
	}{
		{TriggerTypeCron, true},
		{TriggerTypeStartup, true},
		{TriggerTypeManual, false},
		{"", false},
	}
	for _, c := range cases {
		if got := shouldApplyRandomDelayForTrigger(c.trigger); got != c.want {
			t.Fatalf("trigger %q: expected %v, got %v", c.trigger, c.want, got)
		}
	}
}

func mustWriteDelayTestScript(t *testing.T, name string) {
	t.Helper()

	path := filepath.Join(config.C.Data.ScriptsDir, name)
	if err := os.WriteFile(path, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
}

// A5 补充：开机任务经由执行器解析出的实际延迟必须大于 0，手动执行必须为 0。
func TestTaskExecutorResolveExecutionDelayByTrigger(t *testing.T) {
	testutil.SetupTestEnv(t)
	mustWriteDelayTestScript(t, "demo.py")

	model.SetConfig("random_delay", "15")
	model.SetConfig("random_delay_extensions", ".py,.sh")

	executor := NewTaskExecutor()
	task := &model.Task{ID: 1, Command: "task demo.py"}

	for _, c := range []struct {
		trigger  string
		wantWait bool
	}{
		{TriggerTypeCron, true},
		{TriggerTypeStartup, true},
		{TriggerTypeManual, false},
	} {
		req := &ExecutionRequest{TaskID: task.ID, Task: task, TriggerType: c.trigger}
		got := executor.ResolveExecutionDelay(req)
		if c.wantWait && got <= 0 {
			t.Fatalf("trigger %q: expected a positive delay, got %s", c.trigger, got)
		}
		if !c.wantWait && got != 0 {
			t.Fatalf("trigger %q: expected no delay, got %s", c.trigger, got)
		}
		if got > 15*time.Second {
			t.Fatalf("trigger %q: delay %s exceeds configured upper bound", c.trigger, got)
		}
	}
}

// 显式关闭随机延迟的任务不应被开机触发重新引入等待。
func TestTaskExecutorResolveExecutionDelayRespectsExplicitZero(t *testing.T) {
	testutil.SetupTestEnv(t)
	mustWriteDelayTestScript(t, "demo.py")

	model.SetConfig("random_delay", "15")
	model.SetConfig("random_delay_extensions", ".py,.sh")

	zero := 0
	task := &model.Task{ID: 2, Command: "task demo.py", RandomDelaySeconds: &zero}
	req := &ExecutionRequest{TaskID: task.ID, Task: task, TriggerType: TriggerTypeStartup}

	if got := NewTaskExecutor().ResolveExecutionDelay(req); got != 0 {
		t.Fatalf("expected explicit zero to disable delay, got %s", got)
	}
}

// #193：命令里的普通脚本参数不能把任务级随机延迟清零。
func TestResolveTaskRandomDelayKeepsTaskDelayWithPlainScriptArgs(t *testing.T) {
	testutil.SetupTestEnv(t)
	mustWriteDelayTestScript(t, "x.py")

	model.SetConfig("random_delay", "0")

	for _, command := range []string{
		"task x.py --use-domain-from-auth",
		"task x.py foo bar",
		"task x.py -- now",
	} {
		t.Run(command, func(t *testing.T) {
			plan, err := ParseCommandExecutionPlan(command, config.C.Data.ScriptsDir)
			if err != nil {
				t.Fatalf("parse command plan: %v", err)
			}
			delay := 600
			task := &model.Task{Command: command, RandomDelaySeconds: &delay}
			if got := resolveTaskRandomDelaySeconds(task, plan); got != 600 {
				t.Fatalf("expected task delay 600, got %d", got)
			}
		})
	}
}

// #193：自动触发时本来会有延迟、但被 now / conc / desi 跳过，要在面板日志里记一行；
// 手动执行、或本来就没有延迟时不记。
func TestTaskExecutorLogsSkippedRandomDelay(t *testing.T) {
	testutil.SetupTestEnv(t)
	mustWriteDelayTestScript(t, "demo.py")

	model.SetConfig("random_delay", "15")
	model.SetConfig("random_delay_extensions", ".py,.sh")

	var buf bytes.Buffer
	originalWriter := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(originalWriter) })

	executor := NewTaskExecutor()
	zero := 0
	cases := []struct {
		name    string
		task    *model.Task
		trigger string
		wantLog string
	}{
		{name: "cron now", task: &model.Task{ID: 11, Command: "task demo.py now"}, trigger: TriggerTypeCron, wantLog: "task 11: random delay skipped (mode=now)"},
		{name: "startup desi", task: &model.Task{ID: 12, Command: "task demo.py desi JD_COOKIE 1"}, trigger: TriggerTypeStartup, wantLog: "task 12: random delay skipped (mode=desi)"},
		{name: "manual now", task: &model.Task{ID: 13, Command: "task demo.py now"}, trigger: TriggerTypeManual},
		{name: "explicit zero now", task: &model.Task{ID: 14, Command: "task demo.py now", RandomDelaySeconds: &zero}, trigger: TriggerTypeCron},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf.Reset()
			req := &ExecutionRequest{TaskID: c.task.ID, Task: c.task, TriggerType: c.trigger}
			if got := executor.ResolveExecutionDelay(req); got != 0 {
				t.Fatalf("expected no delay, got %s", got)
			}
			output := buf.String()
			if c.wantLog == "" {
				if strings.Contains(output, "random delay skipped") {
					t.Fatalf("expected no skip log, got %q", output)
				}
				return
			}
			if strings.Count(output, "random delay skipped") != 1 || !strings.Contains(output, c.wantLog) {
				t.Fatalf("expected one skip log %q, got %q", c.wantLog, output)
			}
		})
	}
}
