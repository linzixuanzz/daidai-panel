//go:build linux

package service

import (
	"strings"
	"testing"

	"daidai-panel/testutil"
)

// 用户自报的「[安装失败: 未知错误]」：任务变量里有一条超过 MAX_ARG_STRLEN（单条 128 KiB）的值时，
// 以前自动安装把全部任务变量塞进 pip / go 的进程环境，execve 直接 E2BIG，一行输出都没有。
// 依赖管理里手动安装不带任务变量，所以手动装正常。这里用假 pip3 / go 复现：变量 200 KiB，安装必须成功。
func TestInstallAutoDependencySucceedsWithOversizedTaskVariable(t *testing.T) {
	testutil.SetupTestEnv(t)
	dir := isolatePythonProbePath(t)
	envVars := map[string]string{"DAIDAI_HUGE_COOKIE": strings.Repeat("x", 200*1024)}

	// pip：走托管 venv 的 pip3（与 issue #154 的任务级用例同一套假可执行文件）。
	venvBin := resolveManagedVenvBin(ManagedPythonVenvDir("3.12"))
	writeFakeExecutable(t, venvBin, "python", []string{"echo 3.12"})
	writeFakeExecutable(t, venvBin, "pip3", []string{
		`if [ "$1" = "--version" ]; then echo "pip 24.0 from test"; exit 0; fi`,
		`echo "Successfully installed pillow-11.0.0"`,
		`exit 0`,
	})
	pipResult := InstallAutoDependency(&AutoInstallCandidate{
		Manager:       "python",
		RequestedName: "PIL",
		PackageName:   "pillow",
		DisplayName:   "PIL -> pillow",
		WorkDir:       t.TempDir(),
	}, envVars)
	if !pipResult.Success {
		t.Fatalf("任务变量超大时 pip 自动安装应成功，实际 %#v", pipResult)
	}

	// go：PATH 上的假 go。
	writeFakeExecutable(t, dir, "go", []string{`exit 0`})
	goResult := InstallAutoDependency(&AutoInstallCandidate{
		Manager:     "go",
		PackageName: "example.com/demo",
		WorkDir:     t.TempDir(),
	}, envVars)
	if !goResult.Success {
		t.Fatalf("任务变量超大时 go 自动安装应成功，实际 %#v", goResult)
	}
}
