package handler

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"daidai-panel/config"
	"daidai-panel/model"
	"daidai-panel/service"
)

const (
	binaryUpdateProtectedConfig = "config.yaml"
)

// binaryUpdateProtectedItems：二进制更新时安装目录里绝不覆盖的项（本地配置、数据、日志、备份）。
// Unix 替换脚本的跳过分支和 systemd 托管时的进程内就地安装共用这一份，改一处两边一起生效。
var binaryUpdateProtectedItems = []string{binaryUpdateProtectedConfig, "Dumb-Panel", "data", "logs", "backups", ".env"}

// binaryUpdateDownloadStallTimeout：下载更新包连续这么久没收到新数据就中止。做成变量是为了测试里改短。
var binaryUpdateDownloadStallTimeout = 60 * time.Second

// stallResetReader 每读到数据就回调一次 onData，用来重置下载停滞计时。
type stallResetReader struct {
	reader io.Reader
	onData func()
}

func (r stallResetReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.onData()
	}
	return n, err
}

func buildBinaryPanelUpdatePlan(release *panelReleaseInfo) (*panelUpdatePlan, error) {
	if isMagiskPanelRuntime() {
		return nil, fmt.Errorf("Magisk 模块版请通过 Magisk / KernelSU / APatch 管理器更新模块")
	}

	assetName, binaryName, err := resolveBinaryReleaseTarget(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return nil, err
	}

	if release == nil {
		release, err = fetchLatestPanelRelease()
		if err != nil {
			return nil, err
		}
	}

	asset, ok := release.findAsset(assetName)
	if !ok || strings.TrimSpace(asset.BrowserDownloadURL) == "" {
		return nil, fmt.Errorf("当前 Release 未提供适配本机平台的二进制包 %s", assetName)
	}

	executablePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("无法识别当前面板程序路径: %w", err)
	}

	installDir, err := filepath.Abs(filepath.Dir(executablePath))
	if err != nil {
		return nil, fmt.Errorf("无法识别当前安装目录: %w", err)
	}

	serverPIDFile := resolvePanelServerPIDFile()
	serverPID := readPIDFileIfExists(serverPIDFile)

	plan := &panelUpdatePlan{
		DeploymentType: panelUpdateDeploymentBinary,
		ReleaseVersion: strings.TrimSpace(release.version()),
		AssetName:      asset.Name,
		AssetURL:       asset.BrowserDownloadURL,
		AssetDigest:    asset.Digest,
		InstallDir:     installDir,
		BinaryName:     binaryName,
		ExecutablePath: executablePath,
		CurrentPID:     os.Getpid(),
		ServerPID:      serverPID,
		ServerPIDFile:  serverPIDFile,
	}

	// 只有面板主程序进程才知道「要替换的就是自己」。`ddp update`（CLI）进程里 os.Executable() 是 ddp 自己，
	// 绝不能当成面板程序去替换，所以 CLI 下这几个字段全部留空、也不做 systemd 检测，行为与以前完全一致。
	if panelServerProcess {
		// Windows 的替换脚本不认这个字段，保持为空，Windows 行为不变。
		if runtime.GOOS != "windows" {
			plan.TargetExecutable = executablePath
		}
		// 面板是某个 systemd 服务的主进程时，改为进程内替换文件、按单元的 Restart 策略选退出码交给 systemd 拉起（#195）。
		// 检测函数非 Linux 直接返回 nil，这里不再判平台，方便测试替换检测函数覆盖下面的映射。
		if svc := detectPanelSystemdService(); svc != nil {
			exitCode, ok := panelSystemdRestartExitCode(svc.Restart)
			if !ok {
				// Restart=no 等策略下面板退出就不会被拉起，点更新前就把原因和改法告诉用户，别等面板离线了才发现。
				systemctlCmd := "sudo systemctl"
				if svc.User {
					systemctlCmd = "systemctl --user"
				}
				// 用专门的错误类型包一层（文案不变），上层据此原样抛给用户，不拼 Docker 的报错。
				return nil, &panelSystemdRestartError{message: fmt.Sprintf("面板由 systemd 服务 %s 托管，但它的 Restart=%s，在线更新后面板退出就不会被重新拉起。请执行 %s edit %s，加入 [Service] 和 Restart=on-failure 两行，再重新更新", svc.Unit, svc.Restart, systemctlCmd, svc.Unit)}
			}
			// 就地安装一定要知道替换哪个文件（实际只会发生在 Linux 上）。
			plan.TargetExecutable = executablePath
			plan.SystemdUnit = svc.Unit
			plan.SystemdUser = svc.User
			plan.SystemdExitCode = exitCode
		}
	}

	return plan, nil
}

func resolveBinaryReleaseTarget(goos, goarch string) (assetName, binaryName string, err error) {
	goos = strings.ToLower(strings.TrimSpace(goos))
	goarch = strings.ToLower(strings.TrimSpace(goarch))

	switch goos {
	case "windows":
		if goarch == "amd64" {
			return "daidai-windows-amd64.zip", "daidai-server.exe", nil
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "daidai-linux-amd64.tar.gz", "daidai-linux-amd64", nil
		case "arm64":
			return "daidai-linux-arm64.tar.gz", "daidai-linux-arm64", nil
		case "386":
			return "daidai-linux-386.tar.gz", "daidai-linux-386", nil
		case "arm":
			return "daidai-linux-armv7.tar.gz", "daidai-linux-armv7", nil
		}
	}

	return "", "", fmt.Errorf("当前平台 %s/%s 暂未提供二进制后台更新包", goos, goarch)
}

func isMagiskPanelRuntime() bool {
	for _, marker := range []string{
		"/data/adb/daidai-panel/ports.conf",
		"/data/adb/modules/daidai-panel/module.prop",
		"/data/adb/modules_update/daidai-panel/module.prop",
	} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}

func executeBinaryPanelUpdateWithOptions(plan *panelUpdatePlan, options panelUpdateExecutionOptions) {
	panelUpdater.setRunning("preparing", "正在准备二进制后台更新目录")

	workDir, err := createBinaryUpdateWorkDir(plan)
	if err != nil {
		failPanelBinaryUpdate(options, err)
		return
	}

	archivePath := filepath.Join(workDir, sanitizeUpdateFileName(plan.AssetName))
	panelUpdater.setRunning("downloading", fmt.Sprintf("正在下载二进制更新包 %s", plan.AssetName))
	if err := downloadBinaryUpdateAsset(resolveBinaryUpdateDownloadURL(plan.AssetURL), archivePath, plan.AssetDigest); err != nil {
		failPanelBinaryUpdate(options, err)
		return
	}

	applyBinaryPanelUpdateArchive(plan, workDir, archivePath, "更新包已下载完成，正在安全解压并校验内容", options)
}

// executeUploadedBinaryPanelUpdate 是「上传更新包」（#189）的入口：更新包已由接口收下并核对过 SHA-256，
// 这里跳过下载，把包挪进本次的工作目录后从解压开始，后面与在线更新走同一套流程。
// uploadedPath 由本函数负责收尾：任何一步失败都删掉，成功时它已被挪进工作目录。
func executeUploadedBinaryPanelUpdate(plan *panelUpdatePlan, uploadedPath string) {
	options := panelUpdateExecutionOptions{}
	panelUpdater.setRunning("preparing", "正在准备二进制后台更新目录")

	workDir, err := createBinaryUpdateWorkDir(plan)
	if err != nil {
		_ = os.Remove(uploadedPath)
		failPanelBinaryUpdate(options, err)
		return
	}

	// 上传的临时文件与工作目录都在数据目录下，同一个文件系统，直接改名即可，不用再拷一遍。
	archivePath := filepath.Join(workDir, sanitizeUpdateFileName(plan.AssetName))
	if err := os.Rename(uploadedPath, archivePath); err != nil {
		_ = os.Remove(uploadedPath)
		failPanelBinaryUpdate(options, fmt.Errorf("移动上传的更新包失败: %w", err))
		return
	}

	applyBinaryPanelUpdateArchive(plan, workDir, archivePath, "已收到上传的更新包，正在安全解压并校验内容", options)
}

// applyBinaryPanelUpdateArchive 从「更新包已在工作目录里」开始：解压校验 → 写替换脚本 → 启动脚本 → 退出本进程。
// 在线更新（下载完）和上传更新包共用这一段。
func applyBinaryPanelUpdateArchive(plan *panelUpdatePlan, workDir, archivePath, extractingMessage string, options panelUpdateExecutionOptions) {
	extractDir := filepath.Join(workDir, "extract")
	panelUpdater.setRunning("extracting", extractingMessage)
	if err := extractBinaryUpdateArchive(archivePath, extractDir); err != nil {
		failPanelBinaryUpdate(options, err)
		return
	}

	packageRoot, err := findBinaryUpdatePackageRoot(extractDir, plan.BinaryName)
	if err != nil {
		failPanelBinaryUpdate(options, err)
		return
	}

	// systemd 托管：helper 子进程和面板在同一个服务 cgroup 里，面板一退出它就会被 systemd 一起杀掉（#195），
	// 所以改为在本进程里替换文件，再按单元的 Restart 策略选退出码退出，由 systemd 拉起新版（与「重启面板」同一约定）。
	if plan.SystemdUnit != "" {
		panelUpdater.setRunning("scheduling", "正在替换面板程序与前端文件")
		log.Printf("[panel-update] systemd 服务 %s 托管，进程内替换面板程序 %s（安装目录 %s）", plan.SystemdUnit, plan.TargetExecutable, plan.InstallDir)
		if err := installBinaryUpdateInPlace(plan, packageRoot); err != nil {
			log.Printf("[panel-update] 进程内替换失败，面板继续以旧版运行: %v", err)
			failPanelBinaryUpdate(options, err)
			return
		}
		log.Printf("[panel-update] 已替换 %s，1.5 秒后以退出码 %d 退出，由 systemd 服务 %s 拉起新版", plan.TargetExecutable, plan.SystemdExitCode, plan.SystemdUnit)
		panelUpdater.setRestarting(fmt.Sprintf("已替换面板程序与前端，正在由 systemd 服务 %s 重启面板", plan.SystemdUnit))
		go func() {
			time.Sleep(1500 * time.Millisecond)
			// 同样只走 panelProcessExit：main 完整关停后按这个退出码退出，systemd 看到它才会重启服务。
			panelProcessExit(plan.SystemdExitCode)
		}()
		return
	}

	panelUpdater.setRunning("scheduling", "更新包已准备完成，正在启动后台替换脚本")
	scriptPath, err := writeBinaryUpdateHelperScript(plan, packageRoot, workDir)
	if err != nil {
		failPanelBinaryUpdate(options, err)
		return
	}

	if err := startBinaryUpdateHelper(scriptPath); err != nil {
		failPanelBinaryUpdate(options, err)
		return
	}

	panelUpdater.setRestarting("后台更新脚本已启动，将保留 config.yaml 与数据目录并重启面板")
	go func() {
		time.Sleep(1500 * time.Millisecond)
		// 面板进程里走主程序的完整关停再以 0 退出；helper 脚本会一直等到本进程退出才替换文件，不受多等几十毫秒影响。
		// `ddp update` 走这里时 panelProcessExit 没被接线，仍是直接 os.Exit（CLI 自己退出），行为不变。
		panelProcessExit(0)
	}()
}

func failPanelBinaryUpdate(options panelUpdateExecutionOptions, err error) {
	panelUpdater.fail(err)
	if options.AutoUpdate {
		notifyAutoUpdateFailure(options.TargetVersion, err)
	}
}

func createBinaryUpdateWorkDir(plan *panelUpdatePlan) (string, error) {
	baseDir := filepath.Join(resolveBinaryUpdateBaseDir(), "updates")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return "", fmt.Errorf("创建更新目录失败: %w", err)
	}

	// 清掉上一次留下的工作目录。每次更新会在这里解压出一份完整的二进制 + 前端（约 50MB），
	// 之前从没人清理，在 Magisk 模块版这种装在手机 /data 上的部署里尤其明显：
	// 每升一次涨 50MB，还会一起被算进重刷模块时的数据备份。
	// panelUpdater.begin() 保证同一时刻只有一个更新任务，删掉的一定是已经跑完的。
	if entries, err := os.ReadDir(baseDir); err == nil {
		for _, entry := range entries {
			os.RemoveAll(filepath.Join(baseDir, entry.Name()))
		}
	}

	versionPart := sanitizeUpdateFileName(plan.ReleaseVersion)
	if versionPart == "" {
		versionPart = time.Now().Format("20060102150405")
	}
	dir := filepath.Join(baseDir, "panel-"+versionPart+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建更新工作目录失败: %w", err)
	}
	return dir, nil
}

func resolveBinaryUpdateBaseDir() string {
	if config.C != nil && strings.TrimSpace(config.C.Data.Dir) != "" {
		return config.C.Data.Dir
	}
	return filepath.Join(os.TempDir(), "daidai-panel")
}

// parseReleaseAssetSHA256 从 GitHub 附件的 digest（"sha256:<hex>"）里取出十六进制校验值。
// 拿不到合法的 SHA-256 就不更新：更新包会直接替换面板程序，宁可让用户手动升级也不能装一个没核对过的包。
func parseReleaseAssetSHA256(digest string) (string, error) {
	digest = strings.ToLower(strings.TrimSpace(digest))
	if digest == "" {
		return "", fmt.Errorf("GitHub Release 没有提供更新包的 SHA-256 校验值，无法确认下载内容完整可信，已中止更新；请稍后重试或手动下载升级")
	}
	hexValue, ok := strings.CutPrefix(digest, "sha256:")
	if !ok {
		return "", fmt.Errorf("更新包校验值格式不受支持（%s），已中止更新；请手动下载升级", digest)
	}
	if len(hexValue) != sha256.Size*2 {
		return "", fmt.Errorf("更新包 SHA-256 校验值格式无效，已中止更新；请手动下载升级")
	}
	if _, err := hex.DecodeString(hexValue); err != nil {
		return "", fmt.Errorf("更新包 SHA-256 校验值格式无效，已中止更新；请手动下载升级")
	}
	return hexValue, nil
}

// downloadBinaryUpdateAsset 下载更新包并核对 SHA-256（expectedDigest 来自 GitHub Release 附件的 digest）。
// 校验值缺失或不一致时删掉已下载的文件并返回错误，调用方据此中止更新。
func downloadBinaryUpdateAsset(assetURL, archivePath, expectedDigest string) (err error) {
	assetURL = strings.TrimSpace(assetURL)
	if assetURL == "" {
		return fmt.Errorf("更新包下载地址为空")
	}
	// 先确认有校验值再下载，省得白下几十 MB。
	expectedSHA256, err := parseReleaseAssetSHA256(expectedDigest)
	if err != nil {
		return err
	}

	// 20 分钟总超时之外再加停滞检测：「慢而不断」的下载会一直占着更新锁，期间上传更新包会被 409 挡回（#189）。
	// 连续 binaryUpdateDownloadStallTimeout 没收到新数据就取消请求；每读到数据就重置计时（从发请求起算，连接卡住也算）。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stalled atomic.Bool
	stallTimer := time.AfterFunc(binaryUpdateDownloadStallTimeout, func() {
		stalled.Store(true)
		cancel()
	})
	defer stallTimer.Stop()
	stallErr := func() error {
		return fmt.Errorf("下载更新包超过 %d 秒没有收到数据，已中止；可在设置里配置「二进制更新加速源」后重试，或在「发现新版本」处改用「上传更新包」", int(binaryUpdateDownloadStallTimeout/time.Second))
	}

	client := service.NewHTTPClient(20 * time.Minute)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return fmt.Errorf("构建更新包下载请求失败: %w", err)
	}
	req.Header.Set("User-Agent", "daidai-panel-updater")

	resp, err := client.Do(req)
	if err != nil {
		if stalled.Load() {
			return stallErr()
		}
		return fmt.Errorf("下载二进制更新包失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("下载二进制更新包失败: HTTP %d", resp.StatusCode)
	}

	file, err := os.OpenFile(archivePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("创建更新包文件失败: %w", err)
	}
	// 任何一步失败都不留下半截或未通过校验的更新包，避免后续流程误用。
	defer func() {
		if err != nil {
			_ = os.Remove(archivePath)
		}
	}()

	hasher := sha256.New()
	// 每读到一段数据就把停滞计时重置；已经触发过（stalled）就不再续，交给下面按停滞报错。
	body := stallResetReader{reader: resp.Body, onData: func() {
		if !stalled.Load() {
			stallTimer.Reset(binaryUpdateDownloadStallTimeout)
		}
	}}
	_, copyErr := io.Copy(io.MultiWriter(file, hasher), body)
	closeErr := file.Close()
	if copyErr != nil {
		if stalled.Load() {
			return stallErr()
		}
		return fmt.Errorf("保存二进制更新包失败: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("保存二进制更新包失败: %w", closeErr)
	}

	actualSHA256 := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA256 != expectedSHA256 {
		return fmt.Errorf("更新包 SHA-256 校验失败（期望 %s，实际 %s），下载内容可能被篡改或加速代理返回了错误文件，已中止更新", expectedSHA256, actualSHA256)
	}
	return nil
}

func resolveBinaryUpdateDownloadURL(assetURL string) string {
	assetURL = strings.TrimSpace(assetURL)
	if assetURL == "" {
		return ""
	}

	proxyBase := strings.TrimSpace(model.GetRegisteredConfig("binary_update_proxy"))
	if proxyBase == "" {
		return assetURL
	}
	proxyBase = strings.TrimRight(proxyBase, "/") + "/"
	return proxyBase + assetURL
}

func extractBinaryUpdateArchive(archivePath, extractDir string) error {
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return fmt.Errorf("创建解压目录失败: %w", err)
	}

	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return extractZipArchive(archivePath, extractDir)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return extractTarGzArchive(archivePath, extractDir)
	default:
		return fmt.Errorf("不支持的二进制更新包格式: %s", filepath.Base(archivePath))
	}
}

func extractZipArchive(archivePath, extractDir string) error {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("打开 zip 更新包失败: %w", err)
	}
	defer reader.Close()

	for _, file := range reader.File {
		targetPath, err := safeArchiveTargetPath(extractDir, file.Name)
		if err != nil {
			return err
		}

		mode := file.FileInfo().Mode()
		if mode&os.ModeSymlink != 0 {
			continue
		}

		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return fmt.Errorf("创建目录失败: %w", err)
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return fmt.Errorf("创建目录失败: %w", err)
		}

		src, err := file.Open()
		if err != nil {
			return fmt.Errorf("读取 zip 文件失败: %w", err)
		}

		dst, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
		if err != nil {
			src.Close()
			return fmt.Errorf("写入解压文件失败: %w", err)
		}
		_, copyErr := io.Copy(dst, src)
		closeErr := dst.Close()
		src.Close()
		if copyErr != nil {
			return fmt.Errorf("解压 zip 文件失败: %w", copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("关闭解压文件失败: %w", closeErr)
		}
	}
	return nil
}

func extractTarGzArchive(archivePath, extractDir string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("打开 tar.gz 更新包失败: %w", err)
	}
	defer file.Close()

	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("读取 gzip 更新包失败: %w", err)
	}
	defer gzipReader.Close()

	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("读取 tar 更新包失败: %w", err)
		}

		targetPath, err := safeArchiveTargetPath(extractDir, header.Name)
		if err != nil {
			return err
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return fmt.Errorf("创建目录失败: %w", err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return fmt.Errorf("创建目录失败: %w", err)
			}
			mode := os.FileMode(header.Mode).Perm()
			if mode == 0 {
				mode = 0o644
			}
			dst, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return fmt.Errorf("写入解压文件失败: %w", err)
			}
			_, copyErr := io.Copy(dst, tarReader)
			closeErr := dst.Close()
			if copyErr != nil {
				return fmt.Errorf("解压 tar 文件失败: %w", copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("关闭解压文件失败: %w", closeErr)
			}
		default:
			continue
		}
	}
	return nil
}

func safeArchiveTargetPath(baseDir, name string) (string, error) {
	cleanName := filepath.Clean(filepath.FromSlash(strings.ReplaceAll(name, "\\", "/")))
	if cleanName == "." || strings.HasPrefix(cleanName, ".."+string(os.PathSeparator)) || filepath.IsAbs(cleanName) {
		return "", fmt.Errorf("更新包包含不安全路径: %s", name)
	}

	targetPath := filepath.Join(baseDir, cleanName)
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return "", err
	}
	if absTarget != absBase && !strings.HasPrefix(absTarget, absBase+string(os.PathSeparator)) {
		return "", fmt.Errorf("更新包包含越界路径: %s", name)
	}
	return targetPath, nil
}

func findBinaryUpdatePackageRoot(extractDir, binaryName string) (string, error) {
	candidates := []string{extractDir}
	entries, err := os.ReadDir(extractDir)
	if err != nil {
		return "", fmt.Errorf("读取解压目录失败: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			candidates = append(candidates, filepath.Join(extractDir, entry.Name()))
		}
	}

	for _, candidate := range candidates {
		if info, err := os.Stat(filepath.Join(candidate, binaryName)); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("更新包中未找到目标程序 %s", binaryName)
}

func writeBinaryUpdateHelperScript(plan *panelUpdatePlan, sourceRoot, workDir string) (string, error) {
	if runtime.GOOS == "windows" {
		return writeWindowsBinaryUpdateHelperScript(plan, sourceRoot, workDir)
	}
	return writeUnixBinaryUpdateHelperScript(plan, sourceRoot, workDir)
}

func writeUnixBinaryUpdateHelperScript(plan *panelUpdatePlan, sourceRoot, workDir string) (string, error) {
	scriptPath := filepath.Join(workDir, "apply-update.sh")
	logPath := filepath.Join(workDir, "binary-update.log")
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
	// 收尾：给新程序加执行权限并在安装目录里启动它。
	launchBlock := fmt.Sprintf(`
chmod +x "$DEST/$BINARY" 2>/dev/null || true
cd "$DEST"
if [ ! -x "./$BINARY" ]; then
  log "target binary is not executable: $DEST/$BINARY"
  exit 1
fi
%s

log "start new panel process: $BINARY"
nohup "./$BINARY" >/dev/null 2>&1 &
`, systemdStartBlock)
	skipPackagedBinaryBlock := ""
	// 面板程序被改过名（例如 systemd 模板里的 daidai-server）时，包里的 $BINARY 不再原样复制进安装目录，
	// 而是循环后以「cp 到 .new → chmod → mv -f」装到实际运行的程序路径，再启动那个路径（#195）。
	// TargetExecutable 为空（ddp update 等 CLI）或没改名时不进这里，生成的脚本与以前逐字一致。
	if plan.TargetExecutable != "" && plan.TargetExecutable != filepath.Join(plan.InstallDir, plan.BinaryName) {
		skipPackagedBinaryBlock = `
  if [ "$name" = "$BINARY" ]; then
    log "skip packaged binary, install it to the running program path later: $name"
    continue
  fi`
		launchBlock = fmt.Sprintf(`
TARGET=%s
log "install $BINARY to $TARGET"
if ! cp "$SRC/$BINARY" "$TARGET.new"; then
  log "copy $BINARY to $TARGET.new failed"
  rm -f "$TARGET.new"
  exit 1
fi
chmod +x "$TARGET.new" 2>/dev/null || true
if ! mv -f "$TARGET.new" "$TARGET"; then
  log "replace $TARGET failed"
  rm -f "$TARGET.new"
  exit 1
fi
cd "$DEST"
if [ ! -x "$TARGET" ]; then
  log "target binary is not executable: $TARGET"
  exit 1
fi
%s

log "start new panel process: $TARGET"
nohup "$TARGET" >/dev/null 2>&1 &
`, shellQuote(plan.TargetExecutable), systemdStartBlock)
	}
	body := fmt.Sprintf(`#!/bin/sh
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
    %s)
      log "skip protected item: $name"
      continue
      ;;
  esac%s
  if [ "$name" = "web" ] && [ -e "$DEST/web" ]; then
    rm -rf "$DEST/web"
  fi
  cp -R "$item" "$DEST/"
done
%s`, plan.CurrentPID, plan.ServerPID, shellQuote(sourceRoot), shellQuote(plan.InstallDir), shellQuote(plan.BinaryName), shellQuote(logPath), systemdStopBlock, strings.Join(binaryUpdateProtectedItems, "|"), skipPackagedBinaryBlock, launchBlock)

	if err := os.WriteFile(scriptPath, []byte(body), 0o755); err != nil {
		return "", fmt.Errorf("写入更新脚本失败: %w", err)
	}
	return scriptPath, nil
}

func writeWindowsBinaryUpdateHelperScript(plan *panelUpdatePlan, sourceRoot, workDir string) (string, error) {
	scriptPath := filepath.Join(workDir, "apply-update.ps1")
	logPath := filepath.Join(workDir, "binary-update.log")
	body := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$PidToWait = %d
$ServerPid = %d
$Source = %s
$Target = %s
$Binary = %s
$Log = %s

function Write-UpdateLog([string]$Text) {
  $Line = "$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss') $Text"
  Add-Content -LiteralPath $Log -Value $Line -Encoding UTF8
}

try {
  if ([string]::IsNullOrWhiteSpace($Target) -or $Target -eq '\') {
    throw "unsafe install dir: $Target"
  }

  if ($ServerPid -gt 0 -and $ServerPid -ne $PidToWait) {
    Stop-Process -Id $ServerPid -ErrorAction SilentlyContinue
  }

  while (Get-Process -Id $PidToWait -ErrorAction SilentlyContinue) {
    Start-Sleep -Milliseconds 500
  }

  if ($ServerPid -gt 0 -and $ServerPid -ne $PidToWait) {
    $deadline = (Get-Date).AddSeconds(15)
    while ((Get-Date) -lt $deadline -and (Get-Process -Id $ServerPid -ErrorAction SilentlyContinue)) {
      Start-Sleep -Milliseconds 500
    }
    Stop-Process -Id $ServerPid -Force -ErrorAction SilentlyContinue
  }

  Write-UpdateLog "copy update files from $Source to $Target"
  $Protected = @('%s', 'Dumb-Panel', 'data', 'logs', 'backups', '.env')
  Get-ChildItem -LiteralPath $Source -Force | ForEach-Object {
    if ($Protected -contains $_.Name) {
      Write-UpdateLog "skip protected item: $($_.Name)"
    } else {
      $Destination = Join-Path $Target $_.Name
      if ($_.PSIsContainer) {
        if ($_.Name -eq 'web' -and (Test-Path -LiteralPath $Destination)) {
          Remove-Item -LiteralPath $Destination -Recurse -Force
        }
        Copy-Item -LiteralPath $_.FullName -Destination $Target -Recurse -Force
      } else {
        Copy-Item -LiteralPath $_.FullName -Destination $Destination -Force
      }
    }
  }

  $StartBat = Join-Path $Target 'start.bat'
  $BinaryPath = Join-Path $Target $Binary
  if (Test-Path -LiteralPath $StartBat) {
    Write-UpdateLog "start panel with start.bat"
    Start-Process -FilePath $StartBat -WorkingDirectory $Target
  } elseif (Test-Path -LiteralPath $BinaryPath) {
    Write-UpdateLog "start panel with $Binary"
    Start-Process -FilePath $BinaryPath -WorkingDirectory $Target
  } else {
    throw "target binary not found: $BinaryPath"
  }
} catch {
  Write-UpdateLog "update failed: $($_.Exception.Message)"
  exit 1
}
`, plan.CurrentPID, plan.ServerPID, powerShellQuote(sourceRoot), powerShellQuote(plan.InstallDir), powerShellQuote(plan.BinaryName), powerShellQuote(logPath), binaryUpdateProtectedConfig)

	if err := os.WriteFile(scriptPath, []byte(body), 0o600); err != nil {
		return "", fmt.Errorf("写入更新脚本失败: %w", err)
	}
	return scriptPath, nil
}

func startBinaryUpdateHelper(scriptPath string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
	} else {
		cmd = exec.Command("/bin/sh", scriptPath)
	}
	cmd.Dir = filepath.Dir(scriptPath)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动后台更新脚本失败: %w", err)
	}
	return nil
}

func sanitizeUpdateFileName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	replacer := strings.NewReplacer(
		"\\", "_",
		"/", "_",
		":", "_",
		"*", "_",
		"?", "_",
		"\"", "_",
		"<", "_",
		">", "_",
		"|", "_",
	)
	return replacer.Replace(name)
}

func resolvePanelServerPIDFile() string {
	if config.C == nil || strings.TrimSpace(config.C.Data.Dir) == "" {
		return ""
	}
	return filepath.Join(config.C.Data.Dir, "run", "daidai-server.pid")
}

func readPIDFileIfExists(path string) int {
	if strings.TrimSpace(path) == "" {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func powerShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
