package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"daidai-panel/testutil"
)

// 自动安装的进程环境与「依赖管理」手动安装同口径：不带任务变量。
// 以前用 os.Environ() + 任务全部变量当 go / pip / npm 的进程环境，变量一大 execve 就 E2BIG（见 Linux 用例）。
// 这里用假的 go 把自己收到的环境写进文件，断言任务专有的键不在里面。
func TestInstallAutoDependencyDoesNotPassTaskVariablesToInstaller(t *testing.T) {
	testutil.SetupTestEnv(t)
	dir := isolatePythonProbePath(t)

	envFile := filepath.Join(t.TempDir(), "env.txt")
	// PATH 被换成了只有假 go 的临时目录，外部的 env 命令找不到，所以用 sh 内建的 export -p。
	lines := []string{`export -p > "` + envFile + `"`, `exit 0`}
	if runtime.GOOS == "windows" {
		lines = []string{`set > "` + envFile + `"`, `exit /b 0`}
	}
	writeFakeExecutable(t, dir, "go", lines)

	result := InstallAutoDependency(&AutoInstallCandidate{
		Manager:     "go",
		PackageName: "example.com/demo",
		WorkDir:     t.TempDir(),
	}, map[string]string{"DAIDAI_TASK_ONLY_VAR": "task-secret"})
	if !result.Success {
		t.Fatalf("假 go 应安装成功，实际 %#v", result)
	}

	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("假 go 没写出环境文件: %v", err)
	}
	if strings.Contains(string(data), "DAIDAI_TASK_ONLY_VAR") {
		// 不打印整份环境：失败时会把宿主机 / CI 的环境变量全倒进日志。
		t.Fatalf("安装进程的环境里不应带任务变量 DAIDAI_TASK_ONLY_VAR")
	}
}

// go get 没有手动安装兜底，环境变量页配的 GOPROXY 这类 Go 工具链键要透传给安装进程；其它任务变量照旧不带。
func TestInstallAutoDependencyPassesGoToolchainVariablesToGoGet(t *testing.T) {
	testutil.SetupTestEnv(t)
	dir := isolatePythonProbePath(t)

	envFile := filepath.Join(t.TempDir(), "env.txt")
	lines := []string{`export -p > "` + envFile + `"`, `exit 0`}
	if runtime.GOOS == "windows" {
		lines = []string{`set > "` + envFile + `"`, `exit /b 0`}
	}
	writeFakeExecutable(t, dir, "go", lines)

	// 用一个宿主机不可能有的值，避免外部本来就设了 GOPROXY 造成误判。
	const proxyValue = "https://daidai-goproxy-probe.invalid"
	result := InstallAutoDependency(&AutoInstallCandidate{
		Manager:     "go",
		PackageName: "example.com/demo",
		WorkDir:     t.TempDir(),
	}, map[string]string{"GOPROXY": proxyValue, "DAIDAI_UNRELATED_VAR": "task-secret"})
	if !result.Success {
		t.Fatalf("假 go 应安装成功，实际 %#v", result)
	}

	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("假 go 没写出环境文件: %v", err)
	}
	if !strings.Contains(string(data), "GOPROXY") || !strings.Contains(string(data), proxyValue) {
		t.Fatalf("安装进程的环境里应带任务变量里的 GOPROXY=%s", proxyValue)
	}
	if strings.Contains(string(data), "DAIDAI_UNRELATED_VAR") {
		t.Fatalf("安装进程的环境里不应带无关任务变量 DAIDAI_UNRELATED_VAR")
	}
}

// 安装命令一行输出都没有就失败时，错误文本要带上 err 原文，不能是空的（调用方会把空串换成「未知错误」）。
func TestInstallAutoDependencyReportsErrWhenInstallerPrintsNothing(t *testing.T) {
	testutil.SetupTestEnv(t)

	// 1. 命令根本没跑起来：PATH 上没有 go。
	isolatePythonProbePath(t)
	result := InstallAutoDependency(&AutoInstallCandidate{
		Manager:     "go",
		PackageName: "example.com/demo",
		WorkDir:     t.TempDir(),
	}, nil)
	if result.Success {
		t.Fatalf("PATH 上没有 go，不应安装成功：%#v", result)
	}
	if !strings.HasPrefix(result.Error, "安装命令未能运行：") || !strings.Contains(result.Error, "go") {
		t.Fatalf("没跑起来时应说明「安装命令未能运行」并带 err 原文，实际 %q", result.Error)
	}

	// 2. 跑起来了但什么都不打印、以 1 退出。
	dir := isolatePythonProbePath(t)
	lines := []string{`exit 1`}
	if runtime.GOOS == "windows" {
		lines = []string{`exit /b 1`}
	}
	writeFakeExecutable(t, dir, "go", lines)
	result = InstallAutoDependency(&AutoInstallCandidate{
		Manager:     "go",
		PackageName: "example.com/demo",
		WorkDir:     t.TempDir(),
	}, nil)
	if result.Success {
		t.Fatalf("假 go 以 1 退出，不应安装成功：%#v", result)
	}
	if !strings.Contains(result.Error, "安装命令没有任何输出就退出了") || !strings.Contains(result.Error, "exit status 1") {
		t.Fatalf("无输出退出时应带退出码原文，实际 %q", result.Error)
	}
}
