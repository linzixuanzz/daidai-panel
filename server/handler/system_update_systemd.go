package handler

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// 二进制部署由 systemd 托管时的在线更新（#195）。
//
// 以前的做法是起一个 helper 子进程替换文件、面板自己以 0 退出。systemd 托管时这条路走不通：
// helper 和面板在同一个服务 cgroup 里，面板一退出 systemd 就按 KillMode=control-group 把 helper 一起杀掉；
// 退出码 0 + Restart=on-failure 也不会被拉起，面板直接离线。
// 所以面板是某个 systemd 服务的主进程时，改为在本进程里替换文件，再按单元的 Restart 策略选退出码退出，由 systemd 拉起新版。

// panelSystemdService 是检测到的「托管面板的 systemd 服务」。
type panelSystemdService struct {
	Unit    string // 单元名，例如 daidai-panel.service
	User    bool   // 是否是用户级实例（systemctl --user）
	Restart string // 单元的 Restart= 策略
}

// panelSystemdRestartError：面板由 systemd 托管、但单元的 Restart 策略拉不起面板时的报错。
// 单独成一个类型，是为了让 buildPanelUpdatePlanForRelease 认出它并原样抛给用户，不再在前面拼上 Docker 那句。
// 文案由构造方一次写好，Error() 原样返回，不做任何加工。
type panelSystemdRestartError struct {
	message string
}

func (e *panelSystemdRestartError) Error() string {
	return e.message
}

// detectPanelSystemdService 返回托管当前进程的 systemd 服务；不是某个服务的主进程（或查询失败）时返回 nil。
// 做成变量是为了测试里替换。
var detectPanelSystemdService = defaultDetectPanelSystemdService

func defaultDetectPanelSystemdService() *panelSystemdService {
	// 只有 Linux 有 systemd；其它平台直接当作未托管，走原来的 helper 路径。
	if runtime.GOOS != "linux" {
		return nil
	}
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil
	}
	unit, user, ok := parsePanelSystemdUnitFromCgroup(string(raw))
	if !ok {
		return nil
	}

	args := []string{"show", unit, "--property=MainPID,Restart"}
	if user {
		args = append([]string{"--user"}, args...)
	}
	// systemctl 卡住（例如 D-Bus 不通）时最多等 3 秒，超时就当作未托管，不影响点更新。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "systemctl", args...).Output()
	if err != nil {
		log.Printf("[panel-update] 进程位于 systemd 服务 %s 的 cgroup，但查询单元失败，按未托管处理: %v", unit, err)
		return nil
	}
	mainPID, restart := parseSystemctlShowMainPIDRestart(string(output))
	// 只有 MainPID 就是本进程才算托管：没装 pam_systemd 的 NAS 上，ssh 里手动拉起的面板会落在 sshd.service 的 cgroup 里，
	// 那时退出面板并不会让 sshd 去拉起它。
	if mainPID != os.Getpid() {
		return nil
	}
	return &panelSystemdService{Unit: unit, User: user, Restart: restart}
}

// parsePanelSystemdUnitFromCgroup 从 /proc/self/cgroup 的内容里取出当前进程所在的 systemd 服务。
// 优先看 cgroup v2 的 "0::" 行，拿不到再看 v1 的 "name=systemd" 行；只认叶子段以 .service 结尾的
// （session-3.scope、"0::/"、容器里的路径一律不算）。叶子之前出现 user@*.service 段说明是用户级实例。
func parsePanelSystemdUnitFromCgroup(content string) (unit string, user bool, ok bool) {
	v2Path, v1Path := "", ""
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		// 每行格式：层级号:控制器列表:路径。路径里理论上也可能有冒号，所以只切前两刀。
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[0] == "0" && parts[1] == "":
			v2Path = parts[2]
		case parts[1] == "name=systemd":
			v1Path = parts[2]
		}
	}

	// 混合模式 / 老内核下 v2 那行可能只是 "0::/"，此时退回 v1 的 name=systemd 行。
	for _, path := range []string{v2Path, v1Path} {
		segments := strings.Split(strings.Trim(path, "/"), "/")
		leaf := segments[len(segments)-1]
		if !strings.HasSuffix(leaf, ".service") || leaf == ".service" {
			continue
		}
		for _, segment := range segments[:len(segments)-1] {
			if strings.HasPrefix(segment, "user@") && strings.HasSuffix(segment, ".service") {
				user = true
				break
			}
		}
		return leaf, user, true
	}
	return "", false, false
}

// parseSystemctlShowMainPIDRestart 解析 `systemctl show --property=MainPID,Restart` 的 KEY=VALUE 输出。
// MainPID 读不出来时返回 0（不会等于任何真实进程号，调用方据此当作未托管）。
func parseSystemctlShowMainPIDRestart(output string) (mainPID int, restart string) {
	for _, line := range strings.Split(output, "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		switch key {
		case "MainPID":
			if pid, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
				mainPID = pid
			}
		case "Restart":
			restart = strings.TrimSpace(value)
		}
	}
	return mainPID, restart
}

// panelSystemdRestartExitCode 按单元的 Restart 策略选面板退出码，保证 systemd 会把新版拉起来：
// always / on-failure → 1（与「重启面板」一致）；on-success → 0。
// 其它策略（no、on-abnormal、on-watchdog、on-abort、未知）用普通退出码都拉不起来，返回 ok=false，由调用方提前报错。
func panelSystemdRestartExitCode(restart string) (code int, ok bool) {
	switch strings.ToLower(strings.TrimSpace(restart)) {
	case "always", "on-failure":
		return 1, true
	case "on-success":
		return 0, true
	default:
		return 0, false
	}
}

// installBinaryUpdateInPlace 在面板进程里把更新包装进安装目录（systemd 托管时用，见文件顶部说明）。顺序：
//  1. 先把包里的程序写成 <目标>.new —— 写不进去说明安装目录不可写，此时什么都还没动；
//  2. 遍历包根，跳过保护项和包里的程序本身：web 整目录原子替换，其它文件保留权限位覆盖，其它目录叠加复制，软链跳过；
//  3. 最后把 <目标>.new 改名覆盖目标（Linux 允许 rename 覆盖正在运行的程序）。
//
// 任何一步失败都删掉 .new 并返回错误，面板继续以旧版运行，用户可以重试。
// 包里的程序只会装到实际运行的路径上，不会在安装目录里另外生成一份 daidai-linux-<arch>。
func installBinaryUpdateInPlace(plan *panelUpdatePlan, packageRoot string) (err error) {
	target := strings.TrimSpace(plan.TargetExecutable)
	if target == "" {
		return fmt.Errorf("未识别到当前面板程序路径，无法在线替换；请手动下载更新包升级")
	}
	installDir := plan.InstallDir
	if strings.TrimSpace(installDir) == "" {
		installDir = filepath.Dir(target)
	}

	data, err := os.ReadFile(filepath.Join(packageRoot, plan.BinaryName))
	if err != nil {
		return fmt.Errorf("读取更新包里的面板程序 %s 失败: %w", plan.BinaryName, err)
	}
	stagedPath := target + ".new"
	// 上次失败可能留下半截的 .new，先清掉再写。
	os.Remove(stagedPath)
	defer func() {
		if err != nil {
			os.Remove(stagedPath)
		}
	}()
	if err := os.WriteFile(stagedPath, data, 0o755); err != nil {
		return fmt.Errorf("安装目录 %s 不可写，无法替换面板程序（%v）；请确认运行面板的用户对该目录有写权限（例如 sudo chown -R <运行用户> %s）后重试", filepath.Dir(target), err, filepath.Dir(target))
	}
	// WriteFile 的权限受 umask 影响，这里补一次确保可执行。
	if err := os.Chmod(stagedPath, 0o755); err != nil {
		return fmt.Errorf("设置新面板程序的执行权限失败: %w", err)
	}

	entries, err := os.ReadDir(packageRoot)
	if err != nil {
		return fmt.Errorf("读取更新包目录失败: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		protected := name == plan.BinaryName
		for _, item := range binaryUpdateProtectedItems {
			if name == item {
				protected = true
			}
		}
		// 保护项（本地配置与数据）不覆盖；包里的程序最后单独装到实际运行的路径上。
		// 软链不跟随：更新包里不应该有，出现了也不该带进安装目录。
		if protected || entry.Type()&os.ModeSymlink != 0 {
			continue
		}

		source := filepath.Join(packageRoot, name)
		destination := filepath.Join(installDir, name)
		switch {
		case name == "web" && entry.IsDir():
			// 整目录替换，避免 Vite 的 hash 文件名越积越多。
			if err := replaceDirAtomically(source, destination); err != nil {
				return fmt.Errorf("替换前端目录 %s 失败: %w", destination, err)
			}
		case entry.IsDir():
			if err := copyDirRecursive(source, destination); err != nil {
				return fmt.Errorf("复制目录 %s 失败: %w", destination, err)
			}
		default:
			info, err := entry.Info()
			if err != nil {
				return fmt.Errorf("读取更新包文件 %s 失败: %w", name, err)
			}
			if err := copyFilePreservingMode(source, destination, info.Mode().Perm()); err != nil {
				return fmt.Errorf("复制文件 %s 失败: %w", destination, err)
			}
		}
	}

	if err := os.Rename(stagedPath, target); err != nil {
		return fmt.Errorf("替换面板程序 %s 失败: %w", target, err)
	}
	return nil
}
