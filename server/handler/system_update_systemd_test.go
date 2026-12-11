package handler

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"daidai-panel/service"
	"daidai-panel/testutil"
)

// #195：只有叶子段是 .service 的才算 systemd 服务；user@*.service 之下的是用户级实例。
func TestParsePanelSystemdUnitFromCgroup(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		wantUnit string
		wantUser bool
		wantOK   bool
	}{
		{"cgroup v2 系统服务", "0::/system.slice/daidai-panel.service\n", "daidai-panel.service", false, true},
		{"cgroup v2 用户服务", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/daidai-panel.service\n", "daidai-panel.service", true, true},
		{"cgroup v1 name=systemd（v2 行只有根）", "12:pids:/system.slice/daidai-panel.service\n1:name=systemd:/system.slice/daidai-panel.service\n0::/\n", "daidai-panel.service", false, true},
		{"cgroup v1 没有 v2 行", "3:cpu,cpuacct:/system.slice/foo.service\n1:name=systemd:/system.slice/foo.service\n", "foo.service", false, true},
		{"登录会话 scope", "0::/user.slice/user-1000.slice/session-3.scope\n", "", false, false},
		{"根 cgroup（容器内常见）", "0::/\n", "", false, false},
		{"user@ 下的终端 scope", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-org.gnome.Terminal.slice/vte-spawn-1.scope\n", "", false, false},
		{"Docker 容器路径", "0::/docker/0123456789abcdef\n", "", false, false},
		{"空内容", "", "", false, false},
		{"CRLF 也能解析", "0::/system.slice/daidai-panel.service\r\n", "daidai-panel.service", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit, user, ok := parsePanelSystemdUnitFromCgroup(tc.content)
			if unit != tc.wantUnit || user != tc.wantUser || ok != tc.wantOK {
				t.Fatalf("got (%q, %v, %v), want (%q, %v, %v)", unit, user, ok, tc.wantUnit, tc.wantUser, tc.wantOK)
			}
		})
	}
}

func TestParseSystemctlShowMainPIDRestart(t *testing.T) {
	cases := []struct {
		output      string
		wantPID     int
		wantRestart string
	}{
		{"MainPID=1234\nRestart=on-failure\n", 1234, "on-failure"},
		{"Restart=always\nMainPID=42\n", 42, "always"},
		{"MainPID=0\nRestart=no\n", 0, "no"},
		{"MainPID=abc\nRestart=on-success\r\n", 0, "on-success"},
		{"", 0, ""},
	}
	for _, tc := range cases {
		pid, restart := parseSystemctlShowMainPIDRestart(tc.output)
		if pid != tc.wantPID || restart != tc.wantRestart {
			t.Fatalf("parse %q: got (%d, %q), want (%d, %q)", tc.output, pid, restart, tc.wantPID, tc.wantRestart)
		}
	}
}

func TestPanelSystemdRestartExitCode(t *testing.T) {
	cases := []struct {
		restart  string
		wantCode int
		wantOK   bool
	}{
		{"always", 1, true},
		{"on-failure", 1, true},
		{"on-success", 0, true},
		{"no", 0, false},
		{"on-abnormal", 0, false},
		{"on-watchdog", 0, false},
		{"on-abort", 0, false},
		{"", 0, false},
		{"whatever", 0, false},
	}
	for _, tc := range cases {
		code, ok := panelSystemdRestartExitCode(tc.restart)
		if code != tc.wantCode || ok != tc.wantOK {
			t.Fatalf("Restart=%q: got (%d, %v), want (%d, %v)", tc.restart, code, ok, tc.wantCode, tc.wantOK)
		}
	}
}

// 替换掉检测函数，核对构建方案时 Restart 策略的映射与报错，以及 CLI 进程不做检测、不填目标。
func TestBuildBinaryPanelUpdatePlanSystemd(t *testing.T) {
	testutil.SetupTestEnv(t)
	assetName, _, err := resolveBinaryReleaseTarget(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("平台 %s/%s 没有二进制更新包: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	release := &panelReleaseInfo{TagName: "v9.9.9", Assets: []panelReleaseAsset{{Name: assetName, BrowserDownloadURL: "https://example.com/a", Digest: "sha256:" + strings.Repeat("ab", 32)}}}
	executablePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	previousServer, previousDetect := panelServerProcess, detectPanelSystemdService
	t.Cleanup(func() {
		panelServerProcess, detectPanelSystemdService = previousServer, previousDetect
	})
	var detected *panelSystemdService
	detectCalls := 0
	detectPanelSystemdService = func() *panelSystemdService {
		detectCalls++
		return detected
	}

	// CLI（ddp update）：不检测、不填目标，与以前完全一致。
	panelServerProcess = false
	detected = &panelSystemdService{Unit: "daidai-panel.service", Restart: "on-failure"}
	plan, err := buildBinaryPanelUpdatePlan(release)
	if err != nil {
		t.Fatalf("CLI build plan: %v", err)
	}
	if detectCalls != 0 || plan.TargetExecutable != "" || plan.SystemdUnit != "" || plan.SystemdExitCode != 0 {
		t.Fatalf("CLI 进程不该检测 systemd 也不该填目标，detectCalls=%d plan=%+v", detectCalls, plan)
	}

	panelServerProcess = true

	// 面板进程、未托管：只在非 Windows 填目标，走 helper 路径。
	detected = nil
	plan, err = buildBinaryPanelUpdatePlan(release)
	if err != nil {
		t.Fatalf("unmanaged build plan: %v", err)
	}
	wantTarget := executablePath
	if runtime.GOOS == "windows" {
		wantTarget = ""
	}
	if plan.SystemdUnit != "" || plan.TargetExecutable != wantTarget {
		t.Fatalf("未托管时应走 helper 路径，TargetExecutable 期望 %q，实际 plan=%+v", wantTarget, plan)
	}

	// Restart=on-failure / always → 1，on-success → 0，字段都填好。
	for _, tc := range []struct {
		restart  string
		user     bool
		wantCode int
	}{
		{"on-failure", false, 1},
		{"always", true, 1},
		{"on-success", false, 0},
	} {
		detected = &panelSystemdService{Unit: "daidai-panel.service", User: tc.user, Restart: tc.restart}
		plan, err = buildBinaryPanelUpdatePlan(release)
		if err != nil {
			t.Fatalf("Restart=%s build plan: %v", tc.restart, err)
		}
		if plan.SystemdUnit != "daidai-panel.service" || plan.SystemdUser != tc.user || plan.SystemdExitCode != tc.wantCode || plan.TargetExecutable != executablePath {
			t.Fatalf("Restart=%s 时字段不对: %+v", tc.restart, plan)
		}
	}

	// Restart=no：点更新前就报错，并给出改法。
	detected = &panelSystemdService{Unit: "daidai-panel.service", Restart: "no"}
	if _, err := buildBinaryPanelUpdatePlan(release); err == nil ||
		!strings.Contains(err.Error(), "Restart=no") ||
		!strings.Contains(err.Error(), "sudo systemctl edit daidai-panel.service") ||
		!strings.Contains(err.Error(), "Restart=on-failure") {
		t.Fatalf("Restart=no 应当提前报错并给出改法，实际 err=%v", err)
	}
	// 用户级实例：改法里换成 systemctl --user。
	detected = &panelSystemdService{Unit: "daidai-panel.service", User: true, Restart: "on-abnormal"}
	if _, err := buildBinaryPanelUpdatePlan(release); err == nil ||
		!strings.Contains(err.Error(), "systemctl --user edit daidai-panel.service") ||
		strings.Contains(err.Error(), "sudo") {
		t.Fatalf("用户级实例的改法应当是 systemctl --user，实际 err=%v", err)
	}
}

// 走完整的方案选择：systemd 的 Restart 策略报错要原样给用户，前面不能拼上 Docker 那句（#195）。
func TestBuildPanelUpdatePlanForReleaseKeepsSystemdRestartErrorVerbatim(t *testing.T) {
	testutil.SetupTestEnv(t)
	// 别让外部环境变量把方案选择带进 Watchtower 分支。
	t.Setenv("PANEL_UPDATE_MANAGER", "")
	// 在容器里跑测试时只会返回 Docker 的报错，走不到二进制方案，这条用例没有意义。
	if shouldRequireDockerPanelUpdate() {
		t.Skip("当前在容器内运行，方案选择不会走到二进制更新")
	}
	assetName, _, err := resolveBinaryReleaseTarget(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("平台 %s/%s 没有二进制更新包: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	release := &panelReleaseInfo{TagName: "v9.9.9", Assets: []panelReleaseAsset{{Name: assetName, BrowserDownloadURL: "https://example.com/a", Digest: "sha256:" + strings.Repeat("ab", 32)}}}

	previousServer, previousDetect := panelServerProcess, detectPanelSystemdService
	t.Cleanup(func() {
		panelServerProcess, detectPanelSystemdService = previousServer, previousDetect
	})
	panelServerProcess = true
	detectPanelSystemdService = func() *panelSystemdService {
		return &panelSystemdService{Unit: "daidai-panel.service", Restart: "no"}
	}

	_, err = buildPanelUpdatePlanForRelease(release)
	if err == nil {
		t.Fatalf("Restart=no 时应当报错")
	}
	if !strings.HasPrefix(err.Error(), "面板由 systemd 服务") || strings.Contains(err.Error(), "二进制后台更新也不可用") {
		t.Fatalf("systemd 的报错应当原样返回、不拼 Docker 的报错，实际 err=%v", err)
	}
}

// 就地安装：改名的目标被替换、不多出包名程序、web 旧哈希文件消失、config.yaml 与数据目录不动、ddp 更新。
func TestInstallBinaryUpdateInPlace(t *testing.T) {
	installDir := t.TempDir()
	packageRoot := t.TempDir()
	const binaryName = "daidai-linux-amd64"

	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "daidai-server"), "old-binary", 0o755)
	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "ddp"), "old-ddp", 0o755)
	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "config.yaml"), "local-config", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "data", "panel.db"), "local-db", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "web", "index.html"), "old-index", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "web", "assets", "index-OLD.js"), "old-js", 0o644)

	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, binaryName), "new-binary", 0o755)
	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, "ddp"), "new-ddp", 0o755)
	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, "config.yaml"), "package-config", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, "data", "panel.db"), "package-db", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, "web", "index.html"), "new-index", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, "web", "assets", "index-NEW.js"), "new-js", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, "README.md"), "readme", 0o644)

	plan := &panelUpdatePlan{
		InstallDir:       installDir,
		BinaryName:       binaryName,
		TargetExecutable: filepath.Join(installDir, "daidai-server"),
		SystemdUnit:      "daidai-panel.service",
		SystemdExitCode:  1,
	}
	if err := installBinaryUpdateInPlace(plan, packageRoot); err != nil {
		t.Fatalf("installBinaryUpdateInPlace: %v", err)
	}

	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "daidai-server"), "new-binary")
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "ddp"), "new-ddp")
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "config.yaml"), "local-config")
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "data", "panel.db"), "local-db")
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "web", "index.html"), "new-index")
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "web", "assets", "index-NEW.js"), "new-js")
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "README.md"), "readme")
	for _, name := range []string{binaryName, "daidai-server.new", filepath.Join("web", "assets", "index-OLD.js"), "web.new", "web.old"} {
		if _, err := os.Stat(filepath.Join(installDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s 不应存在，stat err=%v", name, err)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(installDir, "daidai-server"))
		if err != nil || info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("替换后的面板程序应当可执行，mode=%v err=%v", info, err)
		}
	}
}

// 中途失败：删掉 .new、返回错误，面板程序保持旧版。
func TestInstallBinaryUpdateInPlaceFailureKeepsOldBinary(t *testing.T) {
	installDir := t.TempDir()
	packageRoot := t.TempDir()
	const binaryName = "daidai-linux-amd64"

	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "daidai-server"), "old-binary", 0o755)
	// 安装目录里 ddp 是个非空目录，包里的 ddp 文件改名覆盖不上去，用它造一个中途失败。
	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "ddp", "keep"), "x", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, binaryName), "new-binary", 0o755)
	writeInPlaceUpdateTestFile(t, filepath.Join(packageRoot, "ddp"), "new-ddp", 0o755)

	plan := &panelUpdatePlan{InstallDir: installDir, BinaryName: binaryName, TargetExecutable: filepath.Join(installDir, "daidai-server")}
	if err := installBinaryUpdateInPlace(plan, packageRoot); err == nil {
		t.Fatalf("ddp 覆盖不上去时应当返回错误")
	}
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "daidai-server"), "old-binary")
	if _, err := os.Stat(filepath.Join(installDir, "daidai-server.new")); !os.IsNotExist(err) {
		t.Fatalf("失败后应当删掉 daidai-server.new，stat err=%v", err)
	}

	// 包里缺程序：什么都不动，直接报错。
	missing := &panelUpdatePlan{InstallDir: installDir, BinaryName: "not-exist", TargetExecutable: filepath.Join(installDir, "daidai-server")}
	if err := installBinaryUpdateInPlace(missing, packageRoot); err == nil {
		t.Fatalf("包里没有程序时应当返回错误")
	}
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "daidai-server"), "old-binary")
}

// CLI（TargetExecutable 为空）与「没改名」时，Unix 替换脚本与改动前逐字一致。
func TestUnixBinaryUpdateHelperScriptUnchangedForCLI(t *testing.T) {
	// 让 systemd 起停块也参与比对。
	t.Setenv("PANEL_SERVICE_MANAGER", "systemd")
	t.Setenv("PANEL_SERVICE_NAME", "daidai-panel")
	workDir := t.TempDir()
	sourceRoot := "/var/lib/daidai/updates/panel-v9/extract/daidai-linux-amd64"

	for _, target := range []string{"", filepath.Join("/opt/daidai-panel", "daidai-linux-amd64")} {
		plan := &panelUpdatePlan{
			InstallDir:       "/opt/daidai-panel",
			BinaryName:       "daidai-linux-amd64",
			CurrentPID:       1234,
			ServerPID:        5678,
			TargetExecutable: target,
		}
		scriptPath, err := writeUnixBinaryUpdateHelperScript(plan, sourceRoot, workDir)
		if err != nil {
			t.Fatalf("write script: %v", err)
		}
		raw, err := os.ReadFile(scriptPath)
		if err != nil {
			t.Fatalf("read script: %v", err)
		}
		want := legacyUnixBinaryUpdateHelperScriptBody(plan, sourceRoot, filepath.Join(workDir, "binary-update.log"))
		if string(raw) != want {
			t.Fatalf("TargetExecutable=%q 时脚本应与改动前逐字一致\n--- got ---\n%s\n--- want ---\n%s", target, raw, want)
		}
	}
}

// 程序改过名（systemd 模板里的 daidai-server）时：循环跳过包里的程序，循环后装到目标路径并启动目标路径。
func TestUnixBinaryUpdateHelperScriptInstallsRenamedTarget(t *testing.T) {
	workDir := t.TempDir()
	plan := &panelUpdatePlan{
		InstallDir:       "/opt/daidai-panel",
		BinaryName:       "daidai-linux-amd64",
		CurrentPID:       1234,
		TargetExecutable: "/opt/daidai-panel/daidai-server",
	}
	scriptPath, err := writeUnixBinaryUpdateHelperScript(plan, "/tmp/src", workDir)
	if err != nil {
		t.Fatalf("write script: %v", err)
	}
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read script: %v", err)
	}
	script := string(raw)

	skipIdx := strings.Index(script, `if [ "$name" = "$BINARY" ]; then`)
	copyIdx := strings.Index(script, `cp -R "$item" "$DEST/"`)
	installIdx := strings.Index(script, `if ! cp "$SRC/$BINARY" "$TARGET.new"; then`)
	moveIdx := strings.Index(script, `if ! mv -f "$TARGET.new" "$TARGET"; then`)
	launchIdx := strings.Index(script, `nohup "$TARGET" >/dev/null 2>&1 &`)
	if !strings.Contains(script, "TARGET='/opt/daidai-panel/daidai-server'") {
		t.Fatalf("脚本应当记下目标路径，got:\n%s", script)
	}
	if skipIdx < 0 || copyIdx < 0 || skipIdx > copyIdx {
		t.Fatalf("复制循环里应当先跳过包里的程序，got:\n%s", script)
	}
	if installIdx < copyIdx || moveIdx < installIdx || launchIdx < moveIdx {
		t.Fatalf("应当在循环后 cp 到 .new → mv -f 到目标 → nohup 目标，got:\n%s", script)
	}
	if strings.Contains(script, `nohup "./$BINARY"`) {
		t.Fatalf("改名后不应再启动包名程序，got:\n%s", script)
	}
	// cp / mv 失败要先留日志再退出。
	for _, want := range []string{"log \"copy $BINARY to $TARGET.new failed\"\n  rm -f \"$TARGET.new\"\n  exit 1", "log \"replace $TARGET failed\"\n  rm -f \"$TARGET.new\"\n  exit 1"} {
		if !strings.Contains(script, want) {
			t.Fatalf("缺少失败日志分支 %q，got:\n%s", want, script)
		}
	}
}

// 只在 Linux 上真跑一遍改名场景的脚本：目标被替换、没多出包名程序、config.yaml 不动、目标被启动。
func TestUnixBinaryUpdateHelperScriptRenamedTargetRunsOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("只在 Linux 上执行 /bin/sh 脚本")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("没有 /bin/sh")
	}
	t.Setenv("PANEL_SERVICE_MANAGER", "")
	installDir := t.TempDir()
	sourceRoot := t.TempDir()
	workDir := t.TempDir()
	const binaryName = "daidai-linux-amd64"
	marker := filepath.Join(installDir, "started")

	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "daidai-server"), "#!/bin/sh\nexit 0\n", 0o755)
	writeInPlaceUpdateTestFile(t, filepath.Join(installDir, "config.yaml"), "local-config", 0o644)
	// 新「程序」被启动时写一个标记文件，证明 nohup 的是目标路径。
	writeInPlaceUpdateTestFile(t, filepath.Join(sourceRoot, binaryName), fmt.Sprintf("#!/bin/sh\necho started > %s\n", shellQuote(marker)), 0o755)
	writeInPlaceUpdateTestFile(t, filepath.Join(sourceRoot, "config.yaml"), "package-config", 0o644)
	writeInPlaceUpdateTestFile(t, filepath.Join(sourceRoot, "ddp"), "new-ddp", 0o755)

	plan := &panelUpdatePlan{
		InstallDir:       installDir,
		BinaryName:       binaryName,
		CurrentPID:       999999999, // 不存在的进程，脚本不用等
		TargetExecutable: filepath.Join(installDir, "daidai-server"),
	}
	scriptPath, err := writeUnixBinaryUpdateHelperScript(plan, sourceRoot, workDir)
	if err != nil {
		t.Fatalf("write script: %v", err)
	}
	if output, err := exec.Command("/bin/sh", scriptPath).CombinedOutput(); err != nil {
		logRaw, _ := os.ReadFile(filepath.Join(workDir, "binary-update.log"))
		t.Fatalf("script failed: %v\n%s\nlog:\n%s", err, output, logRaw)
	}

	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "config.yaml"), "local-config")
	assertInPlaceUpdateTestFile(t, filepath.Join(installDir, "ddp"), "new-ddp")
	if raw, _ := os.ReadFile(filepath.Join(installDir, "daidai-server")); !strings.Contains(string(raw), "echo started") {
		t.Fatalf("daidai-server 应当被替换成新程序，实际 %q", raw)
	}
	for _, name := range []string{binaryName, "daidai-server.new"} {
		if _, err := os.Stat(filepath.Join(installDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s 不应存在，stat err=%v", name, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("目标路径没有被启动")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func writeInPlaceUpdateTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertInPlaceUpdateTestFile(t *testing.T, path, want string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(raw) != want {
		t.Fatalf("%s 内容期望 %q，实际 %q", path, want, raw)
	}
}

// legacyUnixBinaryUpdateHelperScriptBody 是 v4.0.7 的 Unix 替换脚本模板原样拷贝，
// 用来锁住「CLI / 没改名时生成的脚本与改动前逐字一致」。不要跟着新代码改它。
func legacyUnixBinaryUpdateHelperScriptBody(plan *panelUpdatePlan, sourceRoot, logPath string) string {
	serviceManager := service.ResolvePanelServiceManager()
	serviceName := service.ResolvePanelServiceName()
	systemdStopBlock := ""
	systemdStartBlock := ""
	if serviceManager == service.PanelServiceManagerSystemd && serviceName != "" {
		systemdStopBlock = fmt.Sprintf(`
if command -v systemctl >/dev/null 2>&1; then
  log "stop systemd service: %s"
  systemctl stop %s >/dev/null 2>&1 || true
fi
`, serviceName, shellQuote(serviceName))
		systemdStartBlock = fmt.Sprintf(`
if command -v systemctl >/dev/null 2>&1; then
  log "start systemd service: %s"
  systemctl start %s >/dev/null 2>&1 || true
  exit 0
fi
`, serviceName, shellQuote(serviceName))
	}
	return fmt.Sprintf(`#!/bin/sh
set -eu
PID=%d
SERVER_PID=%d
SRC=%s
DEST=%s
BINARY=%s
LOG=%s

log() {
  printf '%%s %%s\n' "$(date '+%%Y-%%m-%%d %%H:%%M:%%S')" "$1" >> "$LOG"
}

if [ -z "$DEST" ] || [ "$DEST" = "/" ]; then
  log "refuse to update unsafe install dir: $DEST"
  exit 1
fi
%s

if [ "$SERVER_PID" -gt 0 ] && [ "$SERVER_PID" != "$PID" ]; then
  kill -TERM "$SERVER_PID" 2>/dev/null || true
fi

while kill -0 "$PID" 2>/dev/null; do
  sleep 1
done

if [ "$SERVER_PID" -gt 0 ] && [ "$SERVER_PID" != "$PID" ]; then
  i=0
  while kill -0 "$SERVER_PID" 2>/dev/null && [ "$i" -lt 15 ]; do
    i=$((i + 1))
    sleep 1
  done
  if kill -0 "$SERVER_PID" 2>/dev/null; then
    kill -KILL "$SERVER_PID" 2>/dev/null || true
  fi
fi

log "copy update files from $SRC to $DEST"
for item in "$SRC"/* "$SRC"/.[!.]* "$SRC"/..?*; do
  [ -e "$item" ] || continue
  name=$(basename "$item")
  case "$name" in
    %s|Dumb-Panel|data|logs|backups|.env)
      log "skip protected item: $name"
      continue
      ;;
  esac
  if [ "$name" = "web" ] && [ -e "$DEST/web" ]; then
    rm -rf "$DEST/web"
  fi
  cp -R "$item" "$DEST/"
done

chmod +x "$DEST/$BINARY" 2>/dev/null || true
cd "$DEST"
if [ ! -x "./$BINARY" ]; then
  log "target binary is not executable: $DEST/$BINARY"
  exit 1
fi
%s

log "start new panel process: $BINARY"
nohup "./$BINARY" >/dev/null 2>&1 &
`, plan.CurrentPID, plan.ServerPID, shellQuote(sourceRoot), shellQuote(plan.InstallDir), shellQuote(plan.BinaryName), shellQuote(logPath), systemdStopBlock, binaryUpdateProtectedConfig, systemdStartBlock)
}
