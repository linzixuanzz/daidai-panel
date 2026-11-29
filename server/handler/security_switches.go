package handler

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"daidai-panel/database"
	"daidai-panel/middleware"
	"daidai-panel/model"
	"daidai-panel/pkg/crypto"
	"daidai-panel/pkg/response"
	"daidai-panel/service"

	"github.com/gin-gonic/gin"
)

// 安全开关（v4.0.4）：mcp_enabled、mcp_allow_mutations、mcp_allow_exec、console_enabled。
//
// 2026-11-29 事故：攻击者用泄露的密码登录（没开 2FA），在设置页一键打开 MCP，再用系统命令行以 root 跑了 35 条命令。
// 所以这四个开关改成只能走这个接口：
//   - 任意一项从关变开，都要再验证一次当前登录密码，开了 2FA 的账号还要验证码（自带防重放）；
//   - 只关不开不需要任何验证（止血要快）；
//   - 开启后往默认通知渠道推一条安全提醒，账号真被盗时本人能第一时间知道；
//   - 关掉系统命令行时立即停掉所有正在跑的命令。
//
// 路由挂在 ConsoleHandler.RegisterRoutes 里（关命令行要停掉它注册表里的进程，挂在同一个实例上最直接）。
// 错误一律不用 401：网页的请求拦截器会把 401 当成登录失效、直接踢回登录页。

const (
	securitySwitchMaxFailures = 5
	securitySwitchLockWindow  = 15 * time.Minute
)

// securitySwitchAttempt 记一个用户在这个接口上的验证失败情况（进程内计数，重启清零即可）。
type securitySwitchAttempt struct {
	failures    int
	windowStart time.Time
	lockedUntil time.Time
}

var securitySwitchAttempts = struct {
	sync.Mutex
	byUser map[string]*securitySwitchAttempt
}{byUser: map[string]*securitySwitchAttempt{}}

// securitySwitchLabels 是审计与通知里每个开关的中文名。
var securitySwitchLabels = map[string]string{
	model.MCPEnabledConfigKey:        "MCP 服务",
	model.MCPAllowMutationsConfigKey: "MCP 允许写入",
	model.MCPAllowExecConfigKey:      "MCP 允许执行代码类工具",
	model.ConsoleEnabledConfigKey:    "系统命令行",
}

func securitySwitchError(c *gin.Context, status int, message, code string) {
	c.JSON(status, gin.H{"error": message, "code": code})
}

// UpdateSecuritySwitches 是 PUT /system/security-switches。
func (h *ConsoleHandler) UpdateSecuritySwitches(c *gin.Context) {
	var req struct {
		MCPEnabled        *bool  `json:"mcp_enabled"`
		MCPAllowMutations *bool  `json:"mcp_allow_mutations"`
		MCPAllowExec      *bool  `json:"mcp_allow_exec"`
		ConsoleEnabled    *bool  `json:"console_enabled"`
		Password          string `json:"password"`
		TOTPCode          string `json:"totp_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}

	username := c.GetString("username")
	var user model.User
	if err := database.DB.Where("username = ?", username).First(&user).Error; err != nil {
		response.NotFound(c, "用户不存在")
		return
	}

	// 当前状态 → 套上请求里给了的字段（省略的不改）。
	current := map[string]bool{}
	for _, key := range model.SecuritySwitchConfigKeys {
		current[key] = model.GetRegisteredConfigBool(key)
	}
	final := map[string]bool{}
	for key, value := range current {
		final[key] = value
	}
	provided := map[string]*bool{
		model.MCPEnabledConfigKey:        req.MCPEnabled,
		model.MCPAllowMutationsConfigKey: req.MCPAllowMutations,
		model.MCPAllowExecConfigKey:      req.MCPAllowExec,
		model.ConsoleEnabledConfigKey:    req.ConsoleEnabled,
	}
	for key, value := range provided {
		if value != nil {
			final[key] = *value
		}
	}
	// 打开父开关时，请求里没提到的子开关一并置为关闭：老版本关 MCP 时不会顺带关写入，升级后的库里可能留着
	// mcp_enabled=false、mcp_allow_mutations=true，只发 {mcp_enabled:true} 会让写入档悄悄生效，
	// 而审计和安全提醒里只写了「MCP 服务」。请求里显式带了子开关时按请求来（下面的依赖校验照旧）。
	if !current[model.MCPEnabledConfigKey] && final[model.MCPEnabledConfigKey] && req.MCPAllowMutations == nil {
		final[model.MCPAllowMutationsConfigKey] = false
	}
	// 写入档按「实际生效」判断从关变开（MCP 与写入都开才算生效）：这样 {mcp_enabled:true, mcp_allow_mutations:true}
	// 遇上库里残留的 mcp_allow_mutations=true、mcp_allow_exec=true 时，执行档也不会被悄悄带开。
	mutationsWasEffective := current[model.MCPEnabledConfigKey] && current[model.MCPAllowMutationsConfigKey]
	mutationsNowEffective := final[model.MCPEnabledConfigKey] && final[model.MCPAllowMutationsConfigKey]
	if !mutationsWasEffective && mutationsNowEffective && req.MCPAllowExec == nil {
		final[model.MCPAllowExecConfigKey] = false
	}
	// 关掉父开关时，请求里没提到的子开关一并关掉（关 MCP = 三项全关；关写入 = 执行也关）。
	// 请求里显式要开子开关、父开关却是关的，留给下面的依赖校验回 400。
	if !final[model.MCPEnabledConfigKey] && req.MCPAllowMutations == nil {
		final[model.MCPAllowMutationsConfigKey] = false
	}
	if !final[model.MCPAllowMutationsConfigKey] && req.MCPAllowExec == nil {
		final[model.MCPAllowExecConfigKey] = false
	}
	if final[model.MCPAllowMutationsConfigKey] && !final[model.MCPEnabledConfigKey] {
		securitySwitchError(c, http.StatusBadRequest, "请先开启 MCP 服务", "invalid_switch_combo")
		return
	}
	if final[model.MCPAllowExecConfigKey] && !final[model.MCPAllowMutationsConfigKey] {
		securitySwitchError(c, http.StatusBadRequest, "请先开启允许写入", "invalid_switch_combo")
		return
	}

	// 有没有「从关变开」的项：有就必须验证身份。
	opened := make([]string, 0, len(model.SecuritySwitchConfigKeys))
	for _, key := range model.SecuritySwitchConfigKeys {
		if final[key] && !current[key] {
			opened = append(opened, key)
		}
	}
	if len(opened) > 0 && !verifySecuritySwitchIdentity(c, &user, req.Password, req.TOTPCode) {
		return
	}

	// 写库：只写真的变了的键，每项变化记一条安全审计。
	for _, key := range model.SecuritySwitchConfigKeys {
		if final[key] == current[key] {
			continue
		}
		value := "false"
		if final[key] {
			value = "true"
		}
		if err := model.SetConfig(key, value); err != nil {
			response.InternalError(c, "保存失败")
			return
		}
		action := "关闭了"
		if final[key] {
			action = "开启了"
		}
		// 「开启了 MCP 服务」「关闭了系统命令行」：中文接英文时留一个空格
		detail := action + securitySwitchLabels[key]
		if strings.HasPrefix(securitySwitchLabels[key], "MCP") {
			detail = action + " " + securitySwitchLabels[key]
		}
		recordAudit(c, service.AuditSecuritySwitchUpdate, detail)
	}

	// 关掉系统命令行：正在跑的命令立刻停掉，不留一个关不掉的 root shell。
	if current[model.ConsoleEnabledConfigKey] && !final[model.ConsoleEnabledConfigKey] {
		if stopped := h.stopAllConsoleRuns(); stopped > 0 {
			log.Printf("[系统命令行] 用户 %s 关闭了系统命令行，已停止 %d 条正在运行的命令", username, stopped)
		}
	}

	// 有开启项时推一条安全提醒到默认通知渠道（SendNotification 只发给「默认推送」渠道，各渠道异步发送，失败只打日志）。
	if len(opened) > 0 {
		labels := make([]string, 0, len(opened))
		for _, key := range opened {
			labels = append(labels, securitySwitchLabels[key])
		}
		content := fmt.Sprintf("账号：%s\n时间：%s\n来源 IP：%s\n开启了：%s\n\n如非本人操作，请立即修改密码并关闭这些开关。",
			username, time.Now().Format("2006-01-02 15:04:05"), middleware.ResolveClientIP(c), strings.Join(labels, "、"))
		service.SendNotification("呆呆面板安全提醒", content)
	}

	response.Success(c, gin.H{"message": "已保存", "data": gin.H{
		"mcp_enabled":         final[model.MCPEnabledConfigKey],
		"mcp_allow_mutations": final[model.MCPAllowMutationsConfigKey],
		"mcp_allow_exec":      final[model.MCPAllowExecConfigKey],
		"console_enabled":     final[model.ConsoleEnabledConfigKey],
	}})
}

// securitySwitchVerifyMu 让整个验证过程串行执行。
// bcrypt 校验一次要几十毫秒，不串行的话，一批并发请求会在第一次失败记账之前全部越过锁定判断，
// 「5 次锁定」就挡不住拿着被盗会话并发猜密码。这个接口很少调用，全局串行没有代价。
var securitySwitchVerifyMu sync.Mutex

// verifySecuritySwitchIdentity 验证当前登录用户的密码（开了 2FA 还要验证码），失败时已写好响应。
// 同一用户 15 分钟内连续 5 次密码或验证码错误后锁 15 分钟；验证通过清零。
func verifySecuritySwitchIdentity(c *gin.Context, user *model.User, password, totpCode string) bool {
	securitySwitchVerifyMu.Lock()
	defer securitySwitchVerifyMu.Unlock()

	now := time.Now()
	securitySwitchAttempts.Lock()
	attempt := securitySwitchAttempts.byUser[user.Username]
	locked := attempt != nil && now.Before(attempt.lockedUntil)
	securitySwitchAttempts.Unlock()
	if locked {
		securitySwitchError(c, http.StatusTooManyRequests, "验证失败次数过多，请 15 分钟后再试", "too_many_attempts")
		return false
	}

	if password == "" {
		securitySwitchError(c, http.StatusBadRequest, "请输入当前登录密码", "password_required")
		return false
	}
	if !crypto.CheckPassword(password, user.Password) {
		recordSecuritySwitchFailure(user.Username, now)
		securitySwitchError(c, http.StatusBadRequest, "密码错误", "invalid_password")
		return false
	}
	// 顺序与添加通行密钥一致：先密码、再验证码。没开 2FA 的账号不看 totp_code。
	if service.IsTwoFactorEnabled(user.ID) {
		code := strings.TrimSpace(totpCode)
		if code == "" {
			securitySwitchError(c, http.StatusBadRequest, "请输入两步验证码", "two_factor_required")
			return false
		}
		if !service.ValidateUserTOTP(user.ID, code) {
			recordSecuritySwitchFailure(user.Username, now)
			securitySwitchError(c, http.StatusBadRequest, "两步验证码错误", "invalid_totp")
			return false
		}
	}

	securitySwitchAttempts.Lock()
	delete(securitySwitchAttempts.byUser, user.Username)
	securitySwitchAttempts.Unlock()
	return true
}

// recordSecuritySwitchFailure 记一次验证失败：窗口过了就从头数，满 5 次锁 15 分钟。
func recordSecuritySwitchFailure(username string, now time.Time) {
	securitySwitchAttempts.Lock()
	defer securitySwitchAttempts.Unlock()
	attempt := securitySwitchAttempts.byUser[username]
	if attempt == nil || now.Sub(attempt.windowStart) > securitySwitchLockWindow {
		attempt = &securitySwitchAttempt{windowStart: now}
		securitySwitchAttempts.byUser[username] = attempt
	}
	attempt.failures++
	if attempt.failures >= securitySwitchMaxFailures {
		attempt.lockedUntil = now.Add(securitySwitchLockWindow)
	}
}

// stopAllConsoleRuns 停掉注册表里所有还在跑的命令，返回停掉的条数。
func (h *ConsoleHandler) stopAllConsoleRuns() int {
	h.mu.Lock()
	runs := make([]*debugRun, 0, len(h.runs))
	for _, run := range h.runs {
		runs = append(runs, run)
	}
	h.mu.Unlock()

	stopped := 0
	for _, run := range runs {
		if stopConsoleRun(run) {
			stopped++
		}
	}
	return stopped
}
