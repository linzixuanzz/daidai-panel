package handler

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"daidai-panel/model"
	"daidai-panel/service"
	"daidai-panel/testutil"
)

// setupForceReinstallTest 搭一个假的托管 venv（pip 只把参数记进日志），里面有一个登记了 PIL/__init__.py 的 pillow。
// 返回 site-packages 目录，以及读取「实际执行过的 pip 参数」的函数。
func setupForceReinstallTest(t *testing.T) (string, func() []string) {
	t.Helper()
	// installDependency 会建 /tmp，在 Windows 上就是当前盘根下的一个空 tmp 目录：原来没有的话用完清掉。
	// os.Remove 只删得掉空目录；Linux 上 /tmp 本来就在，不进这个分支。
	if _, err := os.Stat("/tmp"); os.IsNotExist(err) {
		t.Cleanup(func() { _ = os.Remove("/tmp") })
	}
	testutil.SetupTestEnv(t)
	t.Setenv("DAIDAI_PYTHON_RUNTIME_MODE", "single")
	t.Setenv("DAIDAI_PYTHON_VERSION", "3.12")
	oldSnapshot := dependencySnapshotFunc
	t.Cleanup(func() { dependencySnapshotFunc = oldSnapshot })
	dependencySnapshotFunc = func() {}

	venvDir := service.ManagedPythonVenvDir("3.12")
	pipLog := filepath.Join(t.TempDir(), "pip.log")
	files := map[string]string{
		"bin/python": "#!/bin/sh\necho 3.12\n",
		"bin/pip3":   "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'pip 24.0 from test'; exit 0; fi\necho \"$*\" >> '" + pipLog + "'\n",
	}
	if runtime.GOOS == "windows" {
		files = map[string]string{
			"Scripts/python.cmd": "@echo off\r\necho 3.12\r\n",
			"Scripts/pip3.cmd":   "@echo off\r\nif \"%1\"==\"--version\" (echo pip 24.0 from test& exit /b 0)\r\n>>\"" + pipLog + "\" echo %*\r\n",
		}
	}
	files["lib/python3.12/site-packages/PIL/__init__.py"] = ""
	files["lib/python3.12/site-packages/pillow-13.0.0.dist-info/RECORD"] = "PIL/__init__.py,sha256=test,0\npillow-13.0.0.dist-info/RECORD,,\n"
	for rel, content := range files {
		path := filepath.Join(venvDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	return filepath.Join(venvDir, "lib", "python3.12", "site-packages"), func() []string {
		data, err := os.ReadFile(pipLog)
		if err != nil {
			t.Fatalf("read pip log: %v", err)
		}
		return strings.Split(strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n")), "\n")
	}
}

// waitDependencyReinstalled 等后台重装跑完：记录变成 installed，且「这次是重装」的标记已经清掉。
func waitDependencyReinstalled(t *testing.T, id uint) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		dep := reloadDependency(t, id)
		_, marked := dependencyReinstallIDs.Load(id)
		if dep.Status == model.DepStatusInstalled && !marked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待重装结束超时：status=%s，标记残留=%v，日志：\n%s", dep.Status, marked, dep.Log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 点「重装」按当前版本强制重装（文件齐全也一样），再接一步普通安装补依赖；标记用完就清，下一次普通安装不会被当成重装。
func TestReinstallPythonDependencyForcesReinstall(t *testing.T) {
	_, pipCalls := setupForceReinstallTest(t)
	// 标记清掉之前状态已经是 installed，所以预先记成 failed，免得等待函数在重装开始前就返回。
	dep := mustCreateDependency(t, model.Dependency{Type: model.DepTypePython, Name: "pillow", PythonVersion: "3.12", Status: model.DepStatusFailed})
	token := testutil.MustCreateAccessToken(t, "admin", "admin")

	rec := performDepsJSONRequest(newDepsTestRouter(), http.MethodPut, fmt.Sprintf("/api/v1/deps/%d/reinstall", dep.ID), nil, map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	waitDependencyReinstalled(t, dep.ID)

	want := []string{"install --force-reinstall --no-deps pillow==13.0.0", "install pillow"}
	if got := pipCalls(); !slices.Equal(got, want) {
		t.Fatalf("期望 pip 参数 %q，实际 %q", want, got)
	}

	installDependency(dep.ID, dep.Type, dep.Name)
	want = append(want, "install pillow")
	if got := pipCalls(); !slices.Equal(got, want) {
		t.Fatalf("同一个 ID 再普通安装不应强制重装，期望 %q，实际 %q", want, got)
	}
}

// 没装过的包（例如上次安装失败后点重装）没有可强制的，仍是一条普通安装。
func TestReinstallNotInstalledPythonDependencyUsesPlainInstall(t *testing.T) {
	_, pipCalls := setupForceReinstallTest(t)
	dep := mustCreateDependency(t, model.Dependency{Type: model.DepTypePython, Name: "requests", PythonVersion: "3.12", Status: model.DepStatusFailed})
	token := testutil.MustCreateAccessToken(t, "admin", "admin")

	rec := performDepsJSONRequest(newDepsTestRouter(), http.MethodPut, fmt.Sprintf("/api/v1/deps/%d/reinstall", dep.ID), nil, map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	waitDependencyReinstalled(t, dep.ID)

	want := []string{"install requests"}
	if got := pipCalls(); !slices.Equal(got, want) {
		t.Fatalf("期望 pip 参数 %q，实际 %q", want, got)
	}
}

// 批量重装：装过的按当前版本强制重装，没装过的（httpx）仍是一条普通安装。
func TestBatchReinstallPythonDependenciesForcesReinstall(t *testing.T) {
	_, pipCalls := setupForceReinstallTest(t)
	first := mustCreateDependency(t, model.Dependency{Type: model.DepTypePython, Name: "pillow", PythonVersion: "3.12", Status: model.DepStatusFailed})
	second := mustCreateDependency(t, model.Dependency{Type: model.DepTypePython, Name: "httpx[http2]", PythonVersion: "3.12", Status: model.DepStatusFailed})
	token := testutil.MustCreateAccessToken(t, "admin", "admin")

	rec := performDepsJSONRequest(newDepsTestRouter(), http.MethodPost, "/api/v1/deps/batch-reinstall", map[string]any{"ids": []uint{first.ID, second.ID}}, map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	waitDependencyReinstalled(t, first.ID)
	waitDependencyReinstalled(t, second.ID)

	want := []string{
		"install --force-reinstall --no-deps pillow==13.0.0", "install pillow",
		"install httpx[http2]",
	}
	if got := pipCalls(); !slices.Equal(got, want) {
		t.Fatalf("期望 pip 参数 %q，实际 %q", want, got)
	}
}

// 普通安装：文件齐全时命令与以前完全一致；「显示已安装、文件却不在」时才强制重装。
func TestInstallPythonDependencyForcesReinstallOnlyWhenFilesMissing(t *testing.T) {
	sitePackages, pipCalls := setupForceReinstallTest(t)
	dep := mustCreateDependency(t, model.Dependency{Type: model.DepTypePython, Name: "pillow", PythonVersion: "3.12", Status: model.DepStatusInstalling})

	installDependency(dep.ID, dep.Type, dep.Name)
	want := []string{"install pillow"}
	if got := pipCalls(); !slices.Equal(got, want) {
		t.Fatalf("文件齐全时期望 pip 参数 %q，实际 %q", want, got)
	}

	if err := os.RemoveAll(filepath.Join(sitePackages, "PIL")); err != nil {
		t.Fatalf("remove PIL: %v", err)
	}
	installDependency(dep.ID, dep.Type, dep.Name)
	want = append(want, "install --force-reinstall --no-deps pillow==13.0.0", "install pillow")
	if got := pipCalls(); !slices.Equal(got, want) {
		t.Fatalf("缺文件时期望 pip 参数 %q，实际 %q", want, got)
	}
}

// playwright 原有的浏览器下载步骤保留，排在补依赖那一步之后。
func TestReinstallPlaywrightDownloadsBrowserAfterDependencies(t *testing.T) {
	sitePackages, pipCalls := setupForceReinstallTest(t)
	// 装过的包才会强制重装，这里放一份 playwright 的 dist-info。
	if err := os.MkdirAll(filepath.Join(sitePackages, "playwright-1.50.0.dist-info"), 0o755); err != nil {
		t.Fatalf("mkdir playwright dist-info: %v", err)
	}
	oldApplies, oldCommand := playwrightBrowserDownloadAppliesFunc, playwrightBrowserInstallCommandFunc
	t.Cleanup(func() {
		playwrightBrowserDownloadAppliesFunc, playwrightBrowserInstallCommandFunc = oldApplies, oldCommand
	})
	playwrightBrowserDownloadAppliesFunc = func(string) bool { return true }
	callsBeforeDownload := 0
	playwrightBrowserInstallCommandFunc = func(string) (*exec.Cmd, string, error) {
		callsBeforeDownload = len(pipCalls())
		return testShellCommand("echo download-ok"), "/data/deps/ms-playwright", nil
	}
	dep := mustCreateDependency(t, model.Dependency{Type: model.DepTypePython, Name: "playwright", PythonVersion: "3.12", Status: model.DepStatusInstalling})

	dependencyReinstallIDs.Store(dep.ID, true)
	defer dependencyReinstallIDs.Delete(dep.ID)
	installDependency(dep.ID, dep.Type, dep.Name)

	if callsBeforeDownload != 2 {
		t.Fatalf("浏览器下载应排在强制重装与补依赖两步之后，实际下载前跑了 %d 条 pip 命令：%q", callsBeforeDownload, pipCalls())
	}
	if got := reloadDependency(t, dep.ID); got.Status != model.DepStatusInstalled || !strings.Contains(got.Log, "download-ok") {
		t.Fatalf("应下载完浏览器并记为 installed，实际 %s：\n%s", got.Status, got.Log)
	}
}
