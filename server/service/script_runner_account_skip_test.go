package service

import (
	"reflect"
	"runtime"
	"strings"
	"testing"

	"daidai-panel/config"
	"daidai-panel/database"
	"daidai-panel/model"
	"daidai-panel/testutil"
)

// #190：序号超出账号总数时跳过超出的部分，其余照常；一个有效序号都没有才报错。写法错误照旧报错。
func TestParseTaskAccountSpecSkipsOutOfRangeIndexes(t *testing.T) {
	cases := []struct {
		spec        string
		wantIndices []int
		wantSkipped []string
	}{
		{spec: "4-6", wantIndices: []int{4, 5}, wantSkipped: []string{"6"}},
		{spec: "1 6 3", wantIndices: []int{1, 3}, wantSkipped: []string{"6"}},
		{spec: "2,7-9", wantIndices: []int{2}, wantSkipped: []string{"7", "8", "9"}},
		// 倒着写的区间：有效部分仍按倒序展开
		{spec: "8-4", wantIndices: []int{5, 4}, wantSkipped: []string{"6", "7", "8"}},
		// 超出的一长串写成区间，不逐个列出
		{spec: "1-99999", wantIndices: []int{1, 2, 3, 4, 5}, wantSkipped: []string{"6-99999"}},
		// 同一个序号写两遍只记一次
		{spec: "6 1 6", wantIndices: []int{1}, wantSkipped: []string{"6"}},
		// 没有超出的照旧
		{spec: "", wantIndices: []int{1, 2, 3, 4, 5}, wantSkipped: []string{}},
		{spec: "max-3", wantIndices: []int{5, 4, 3}, wantSkipped: []string{}},
	}
	for _, tc := range cases {
		indices, skipped, err := parseTaskAccountSpec(tc.spec, 5)
		if err != nil {
			t.Fatalf("spec %q 不该报错：%v", tc.spec, err)
		}
		if !reflect.DeepEqual(indices, tc.wantIndices) || !reflect.DeepEqual(skipped, tc.wantSkipped) {
			t.Fatalf("spec %q：got indices=%v skipped=%v，want indices=%v skipped=%v", tc.spec, indices, skipped, tc.wantIndices, tc.wantSkipped)
		}
	}

	// 一个有效序号都没有：报错并写明哪些不存在、当前有几个
	for spec, want := range map[string]string{
		"7-9":   "第 7、8、9 个账号不存在，当前只有 5 个已启用账号",
		"6":     "第 6 个账号不存在，当前只有 5 个已启用账号",
		"6-max": "第 6 个账号不存在，当前只有 5 个已启用账号",
	} {
		_, _, err := parseTaskAccountSpec(spec, 5)
		if err == nil || err.Error() != want {
			t.Fatalf("spec %q 应报 %q，实际 %v", spec, want, err)
		}
	}

	// 写法错误照旧报「无效的账号序号」，不当成越界跳过
	for _, spec := range []string{"0", "abc", "2-x", "1 0"} {
		_, _, err := parseTaskAccountSpec(spec, 5)
		if err == nil || !strings.Contains(err.Error(), "无效的账号序号") {
			t.Fatalf("spec %q 应报无效的账号序号，实际 %v", spec, err)
		}
	}
}

// 跳过说明并进现有的账号说明行末尾，前缀不变（仍是已登记的面板行）。
func TestTaskAccountModeNoticeMentionsSkippedIndexes(t *testing.T) {
	selections := []taskAccountSelection{{Index: 4}, {Index: 5}}
	skipped := []string{"6"}

	conc := taskAccountModeNotice(&CommandExecutionPlan{Mode: commandModeConc, EnvName: "CK"}, 5, selections, skipped)
	wantConc := "[按账号并发] CK 共 5 个账号（只算已启用的，按环境变量页顺序），本次运行第 4、5 个，每个账号单独一个进程。每个进程只拿到自己那一个账号，脚本日志里的「账号1」指的是该进程分到的账号，以行首 [CK#序号] 为准。第 6 个超出范围已跳过（禁用或删除的账号不计入序号）"
	if conc != wantConc {
		t.Fatalf("conc 说明行不对：\n got %q\nwant %q", conc, wantConc)
	}
	desi := taskAccountModeNotice(&CommandExecutionPlan{Mode: commandModeDesi, EnvName: "CK"}, 5, selections, skipped)
	wantDesi := "[指定账号] 只把 CK 共 5 个账号（只算已启用的，按环境变量页顺序）中的第 4、5 个交给脚本，脚本自己的编号会从 1 开始。第 6 个超出范围已跳过（禁用或删除的账号不计入序号）"
	if desi != wantDesi {
		t.Fatalf("desi 说明行不对：\n got %q\nwant %q", desi, wantDesi)
	}
	for _, line := range []string{conc, desi} {
		if !isPanelMetaLine(line) {
			t.Fatalf("带跳过说明的账号说明行 %q 应仍是已登记的面板行", line)
		}
	}
}

// 端到端：conc / desi 经 RunCommandWithPlan 真跑，越界的序号跳过、其余照常运行，说明行里交代跳过了哪些；
// 全部越界时 conc / desi 都报错、不运行。
func TestRunCommandSkipsOutOfRangeAccounts(t *testing.T) {
	testutil.SetupTestEnv(t)

	pythonVersion := DefaultPythonVersion()
	venvBin := resolveManagedVenvBin(ManagedPythonVenvDir(pythonVersion))
	envEcho := "echo acct:$CK"
	if runtime.GOOS == "windows" {
		envEcho = "echo acct:%CK%"
	}
	writeFakeExecutable(t, venvBin, "accountprobe", []string{envEcho})
	// desi 收到的 CK 带 &，Windows 的 cmd 会把它当命令分隔符，所以 desi 只用不读 CK 的假命令
	writeFakeExecutable(t, venvBin, "plainprobe", []string{"echo plain-ok"})

	envVars := map[string]string{
		"DAIDAI_PYTHON_VERSION": pythonVersion,
		"CK":                    "a1&a2&a3",
	}
	run := func(command string) (string, error) {
		t.Helper()
		plan, err := ParseCommandExecutionPlan(command, config.C.Data.ScriptsDir)
		if err != nil {
			t.Fatalf("parse %q: %v", command, err)
		}
		var output strings.Builder
		_, _, err = RunCommandWithPlan(plan, 10, envVars, 1<<20, func(chunk string) { output.WriteString(chunk) })
		return output.String(), err
	}

	concOutput, err := run(`task accountprobe conc CK 2-5`)
	if err != nil {
		t.Fatalf("conc 有有效序号时不该报错：%v output=%q", err, concOutput)
	}
	if !strings.Contains(concOutput, "本次运行第 2、3 个，") || !strings.Contains(concOutput, "。第 4、5 个超出范围已跳过（禁用或删除的账号不计入序号）\n") {
		t.Fatalf("conc 说明行应交代运行和跳过的序号，output=%q", concOutput)
	}
	for _, want := range []string{"[CK#2] acct:a2", "[CK#3] acct:a3"} {
		if !strings.Contains(concOutput, want) {
			t.Fatalf("conc 有效账号应照常运行，缺 %q，output=%q", want, concOutput)
		}
	}
	if strings.Contains(concOutput, "[CK#4]") || strings.Contains(concOutput, "[CK#5]") {
		t.Fatalf("越界的序号不该起进程，output=%q", concOutput)
	}

	desiOutput, err := run(`task plainprobe desi CK 3 4`)
	if err != nil {
		t.Fatalf("desi 有有效序号时不该报错：%v output=%q", err, desiOutput)
	}
	if !strings.Contains(desiOutput, "中的第 3 个交给脚本，脚本自己的编号会从 1 开始。第 4 个超出范围已跳过（禁用或删除的账号不计入序号）\n") {
		t.Fatalf("desi 说明行应交代跳过的序号，output=%q", desiOutput)
	}
	if !strings.Contains(desiOutput, "plain-ok") {
		t.Fatalf("desi 应照常运行，output=%q", desiOutput)
	}

	for _, command := range []string{`task accountprobe conc CK 7-9`, `task plainprobe desi CK 7-9`} {
		output, err := run(command)
		if err == nil || err.Error() != "第 7、8、9 个账号不存在，当前只有 3 个已启用账号" {
			t.Fatalf("%q 全部越界时应报错，实际 err=%v output=%q", command, err, output)
		}
	}
}

// #190 评论：conc 运行中也要有实时日志（以前不建 TinyLog，运行中看不到输出、执行记录也是空的）。
// 走真实的 OnTaskExecuting → RunTask：准备阶段就建好 TinyLog，执行结束后执行记录里有各账号的完整输出。
func TestConcTaskHasLiveLogAndStoredContent(t *testing.T) {
	testutil.SetupTestEnv(t)

	pythonVersion := DefaultPythonVersion()
	venvBin := resolveManagedVenvBin(ManagedPythonVenvDir(pythonVersion))
	envEcho := "echo acct:$CK"
	if runtime.GOOS == "windows" {
		envEcho = "echo acct:%CK%"
	}
	writeFakeExecutable(t, venvBin, "accountprobe", []string{envEcho})

	for _, value := range []string{"a1", "a2"} {
		if err := database.DB.Create(&model.EnvVar{Name: "CK", Value: value, Enabled: true}).Error; err != nil {
			t.Fatalf("create env: %v", err)
		}
	}
	task := &model.Task{
		Name:     "conc-live-log",
		Command:  "task accountprobe conc CK",
		TaskType: model.TaskTypeManual,
		Status:   model.TaskStatusEnabled,
	}
	if err := database.DB.Create(task).Error; err != nil {
		t.Fatalf("create task: %v", err)
	}

	executor := NewTaskExecutor()
	req := &ExecutionRequest{TaskID: task.ID, Task: task}
	if err := executor.OnTaskExecuting(req); err != nil {
		t.Fatalf("OnTaskExecuting: %v", err)
	}
	if req.tinyLog == nil || GetTinyLogManager().FindByTaskID(task.ID) == nil {
		t.Fatal("conc 任务准备阶段就应建好实时日志")
	}
	if req.LogID == "" {
		t.Fatal("conc 任务应带上实时日志 ID")
	}
	taskLogID := req.TaskLogID
	executor.RunTask(req)

	var stored model.TaskLog
	if err := database.DB.First(&stored, taskLogID).Error; err != nil {
		t.Fatalf("reload task log: %v", err)
	}
	content, err := DecompressFromBase64(stored.Content)
	if err != nil {
		t.Fatalf("decompress task log: %v", err)
	}
	for _, want := range []string{"[按账号并发] CK 共 2 个账号", "[CK#1] acct:a1", "[CK#2] acct:a2", "[CK#1] 执行完成，退出码 0", "[CK#2] 执行完成，退出码 0"} {
		if !strings.Contains(content, want) {
			t.Fatalf("执行记录里应有 %q，实际：\n%s", want, content)
		}
	}
}
