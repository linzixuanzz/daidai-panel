package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"daidai-panel/database"
	"daidai-panel/model"
	"daidai-panel/pkg/response"
	"daidai-panel/service"

	"github.com/gin-gonic/gin"
)

// 上传更新包（#189，v4.0.5）：二进制部署的机器连不上 GitHub 的下载地址时，
// 用户在别处下载好 Release 里本机平台的更新包，再从系统设置上传，面板核对无误后照常替换并重启。
//
// 安全边界：
//   - 只给二进制部署用（Docker / Magisk 各有自己的更新方式）；
//   - 上传后要再验证一次登录密码（开了两步验证还要验证码），与安全开关共用同一套验证和失败锁定；
//   - 只认与最新 Release 里本机平台附件 SHA-256 完全一致的包 —— 更新包会直接替换面板程序，
//     不接受任何「自己打的包」或旧版本包。拿不到 Release 信息（包括限流）就不执行。

// panelUpdateUploadMaxBytes 是更新包的大小上限。现有各平台的包都只有几十 MB，留足余量。
const panelUpdateUploadMaxBytes int64 = 300 << 20

// UploadPanelUpdate 是 POST /system/update/upload（multipart：file、password、totp_code）。
//
// 先把整个请求体收完（边写盘边算哈希）再做各项检查：提前拒绝而不读完请求体时，
// 浏览器还在发送就被断开连接，前端只能看到「网络错误」，看不到为什么被拒。
func (h *SystemHandler) UploadPanelUpdate(c *gin.Context) {
	// 多留 1 MiB 给表单里的密码、验证码和 multipart 分隔行。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, panelUpdateUploadMaxBytes+(1<<20))

	reader, err := c.Request.MultipartReader()
	if err != nil {
		response.BadRequest(c, "请用 multipart/form-data 上传更新包")
		return
	}

	baseDir := resolveBinaryUpdateBaseDir()
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		response.InternalError(c, "创建更新目录失败")
		return
	}

	// uploadPath 是收下的临时文件；accepted 为 false 时（任何一步被拒或出错）在返回前删掉。
	uploadPath := ""
	accepted := false
	defer func() {
		if !accepted && uploadPath != "" {
			_ = os.Remove(uploadPath)
		}
	}()

	password := ""
	totpCode := ""
	actualSHA256 := ""
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			respondPanelUpdateUploadReadError(c, err)
			return
		}

		switch part.FormName() {
		case "password", "totp_code":
			// 文本字段只读一小段，防止有人往这里塞大块内容。
			raw, err := io.ReadAll(io.LimitReader(part, 4096))
			if err != nil {
				part.Close()
				respondPanelUpdateUploadReadError(c, err)
				return
			}
			if part.FormName() == "password" {
				password = string(raw)
			} else {
				totpCode = string(raw)
			}
		case "file":
			if uploadPath != "" {
				part.Close()
				response.BadRequest(c, "一次只能上传一个更新包")
				return
			}
			file, err := os.CreateTemp(baseDir, ".panel-update-upload-*.part")
			if err != nil {
				part.Close()
				response.InternalError(c, "创建更新包临时文件失败")
				return
			}
			uploadPath = file.Name()
			hasher := sha256.New()
			_, copyErr := io.Copy(io.MultiWriter(file, hasher), part)
			closeErr := file.Close()
			if copyErr != nil {
				part.Close()
				respondPanelUpdateUploadReadError(c, copyErr)
				return
			}
			if closeErr != nil {
				part.Close()
				response.InternalError(c, "保存更新包失败")
				return
			}
			actualSHA256 = hex.EncodeToString(hasher.Sum(nil))
		default:
			// 不认识的字段直接跳过。
			_, _ = io.Copy(io.Discard, part)
		}
		part.Close()
	}

	if uploadPath == "" {
		response.BadRequest(c, "请选择更新包文件")
		return
	}

	// 1. 身份验证：密码（开了两步验证还要验证码），失败时已写好响应（400 / 429 带 code）。
	username := c.GetString("username")
	var user model.User
	if err := database.DB.Where("username = ?", username).First(&user).Error; err != nil {
		response.NotFound(c, "用户不存在")
		return
	}
	if !verifySecuritySwitchIdentity(c, &user, password, totpCode) {
		return
	}

	// 2. 部署形态：明确不是二进制部署的先拦下，不必去连 GitHub。
	if currentWatchtowerRuntimeConfig().Managed || shouldRequireDockerPanelUpdate() {
		response.BadRequest(c, panelUpdateUploadUnsupportedMessage(panelUpdateDeploymentDocker))
		return
	}
	if isMagiskPanelUpdateRuntime() {
		response.BadRequest(c, panelUpdateUploadUnsupportedMessage(panelUpdateDeploymentMagisk))
		return
	}

	// 3. 取最新 Release（会带上设置里的 GitHub Token），用它构建与在线更新同一份更新方案。
	release, err := fetchLatestPanelRelease()
	if err != nil {
		message := fmt.Sprintf("获取最新版本信息失败（%s），无法核对上传的更新包，已拒绝", err.Error())
		if !strings.Contains(err.Error(), "GitHub Token") {
			message += "；如果是 GitHub 访问受限，可在「系统设置 → 网络」填写 GitHub Token 后重试"
		}
		response.BadRequest(c, message)
		return
	}
	plan, err := buildPanelUpdatePlanForRelease(release)
	if err != nil {
		response.BadRequest(c, "当前环境无法使用二进制更新："+err.Error())
		return
	}
	if plan.DeploymentType != panelUpdateDeploymentBinary {
		response.BadRequest(c, panelUpdateUploadUnsupportedMessage(plan.DeploymentType))
		return
	}

	// 4. 校验值：必须与最新 Release 里本机平台附件的 SHA-256 一致。
	expectedSHA256, err := parseReleaseAssetSHA256(plan.AssetDigest)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	if actualSHA256 != expectedSHA256 {
		response.BadRequest(c, fmt.Sprintf("上传的文件与最新版 v%s 的 %s 校验值不一致，请从 Release 页下载 %s 后重新上传", plan.ReleaseVersion, plan.AssetName, plan.AssetName))
		return
	}

	// 5. 与在线更新共用同一把更新锁，防止两次更新同时进行。
	if err := panelUpdater.begin(plan); err != nil {
		respondUpdateConflict(c, err.Error())
		return
	}
	panelUpdater.setRunning("preparing", fmt.Sprintf("已收到上传的更新包 %s（校验值与 v%s 一致），正在准备更新", plan.AssetName, plan.ReleaseVersion))

	// 从这里开始临时文件交给后台更新流程收尾。
	accepted = true
	// 先记审计再起更新协程：更新完会退出进程，放到后面可能来不及写。
	recordAudit(c, service.AuditSystemUpdate, fmt.Sprintf("上传更新包触发面板更新（目标版本 v%s，%s）", plan.ReleaseVersion, plan.AssetName))
	go executeUploadedBinaryPanelUpdate(plan, uploadPath)

	response.Success(c, gin.H{
		"message": "更新包校验通过，开始更新",
		"data":    panelUpdater.snapshotCopy(),
	})
}

// respondPanelUpdateUploadReadError 区分「超过大小上限」与其它读取失败。
func respondPanelUpdateUploadReadError(c *gin.Context, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		response.Error(c, http.StatusRequestEntityTooLarge, fmt.Sprintf("更新包过大，上限 %d MB", panelUpdateUploadMaxBytes>>20))
		return
	}
	response.BadRequest(c, "读取上传的更新包失败："+err.Error())
}

// panelUpdateUploadUnsupportedMessage 是非二进制部署调用上传接口时的说明，告诉用户该用哪种方式更新。
func panelUpdateUploadUnsupportedMessage(deploymentType string) string {
	if deploymentType == panelUpdateDeploymentMagisk {
		return "Magisk 模块版不支持上传更新包；请用「立即更新」在线升级，或在 Magisk / KernelSU / APatch 管理器里刷入新版模块 ZIP"
	}
	return "Docker 部署不支持上传更新包；请用「立即更新」/ Watchtower 更新，或在宿主机执行 docker compose pull && docker compose up -d"
}
