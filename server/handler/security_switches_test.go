package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"daidai-panel/database"
	"daidai-panel/model"
	"daidai-panel/service"
	"daidai-panel/testutil"

	"github.com/gin-gonic/gin"
)

// v4.0.4（R4 / R5）：四个安全开关只能经 PUT /system/security-switches 修改，开启要验证密码（开了 2FA 还要验证码）。

const securitySwitchTestPassword = "Switch-pass-123"

func newSecuritySwitchTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	engine := gin.New()
	api := engine.Group("/api/v1")
	NewConsoleHandler().RegisterRoutes(api)
	NewConfigHandler().RegisterRoutes(api)
	return engine
}

func mustSecuritySwitchAdmin(t *testing.T, username string) (*model.User, string) {
	t.Helper()
	user := testutil.MustCreateLoginUser(t, username, "admin", securitySwitchTestPassword)
	return user, testutil.MustCreateAccessToken(t, user.Username, user.Role)
}

func putSecuritySwitches(t *testing.T, engine *gin.Engine, token string, body map[string]any) (int, map[string]interface{}) {
	t.Helper()
	rec := consoleRequest(t, engine, http.MethodPut, "/api/v1/system/security-switches", token, body)
	return rec.Code, decodeConsoleJSON(t, rec)
}

func assertSwitchError(t *testing.T, label string, code int, payload map[string]interface{}, wantStatus int, wantCode, wantMessage string) {
	t.Helper()
	if code != wantStatus || payload["code"] != wantCode || payload["error"] != wantMessage {
		t.Fatalf("%s: 期望 %d %s %q，实际 %d %v", label, wantStatus, wantCode, wantMessage, code, payload)
	}
}

func TestSecuritySwitchesOpenRequiresPasswordAndCloseCascades(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	_, token := mustSecuritySwitchAdmin(t, "switch-admin")

	code, payload := putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true})
	assertSwitchError(t, "开启不带密码", code, payload, http.StatusBadRequest, "password_required", "请输入当前登录密码")
	code, payload = putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true, "password": "wrong-pass-1"})
	assertSwitchError(t, "密码错误", code, payload, http.StatusBadRequest, "invalid_password", "密码错误")
	if model.GetRegisteredConfigBool(model.MCPEnabledConfigKey) {
		t.Fatal("验证失败时不应写入任何开关")
	}

	code, payload = putSecuritySwitches(t, engine, token, map[string]any{
		"mcp_enabled": true, "mcp_allow_mutations": true, "mcp_allow_exec": true, "password": securitySwitchTestPassword,
	})
	if code != http.StatusOK || payload["message"] != "已保存" {
		t.Fatalf("密码正确时应当保存，实际 %d %v", code, payload)
	}
	data, _ := payload["data"].(map[string]interface{})
	if data["mcp_enabled"] != true || data["mcp_allow_mutations"] != true || data["mcp_allow_exec"] != true || data["console_enabled"] != false {
		t.Fatalf("应当返回最终状态，实际 %v", data)
	}
	audits := auditRowsInternal(t, service.AuditSecuritySwitchUpdate)
	if len(audits) != 3 || audits[0].Detail != "开启了 MCP 服务" || audits[0].Username != "switch-admin" {
		t.Fatalf("每项变化应当记一条审计，实际 %+v", audits)
	}

	// 只关不开不需要任何验证；关 MCP 时写入、执行一并关掉。
	code, payload = putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": false})
	if code != http.StatusOK {
		t.Fatalf("关闭不需要验证，实际 %d %v", code, payload)
	}
	for _, key := range []string{model.MCPEnabledConfigKey, model.MCPAllowMutationsConfigKey, model.MCPAllowExecConfigKey} {
		if model.GetRegisteredConfigBool(key) {
			t.Errorf("关闭 MCP 后 %s 应当一并关闭", key)
		}
	}
	if audits := auditRowsInternal(t, service.AuditSecuritySwitchUpdate); len(audits) != 6 || audits[5].Detail != "关闭了 MCP 允许执行代码类工具" {
		t.Fatalf("关闭的三项也要各记一条审计，实际 %+v", audits)
	}
}

func TestSecuritySwitchesRejectInvalidCombos(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	_, token := mustSecuritySwitchAdmin(t, "switch-combo-admin")

	code, payload := putSecuritySwitches(t, engine, token, map[string]any{"mcp_allow_mutations": true, "password": securitySwitchTestPassword})
	assertSwitchError(t, "没开 MCP 就开写入", code, payload, http.StatusBadRequest, "invalid_switch_combo", "请先开启 MCP 服务")
	code, payload = putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true, "mcp_allow_exec": true, "password": securitySwitchTestPassword})
	assertSwitchError(t, "没开写入就开执行", code, payload, http.StatusBadRequest, "invalid_switch_combo", "请先开启允许写入")
	if model.GetRegisteredConfigBool(model.MCPEnabledConfigKey) {
		t.Fatal("组合不合法时整个请求都不应写入")
	}

	// 关写入 = 执行也关
	for key, value := range map[string]string{model.MCPEnabledConfigKey: "true", model.MCPAllowMutationsConfigKey: "true", model.MCPAllowExecConfigKey: "true"} {
		if err := model.SetConfig(key, value); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}
	if code, payload := putSecuritySwitches(t, engine, token, map[string]any{"mcp_allow_mutations": false}); code != http.StatusOK {
		t.Fatalf("关写入不需要验证，实际 %d %v", code, payload)
	}
	if !model.GetRegisteredConfigBool(model.MCPEnabledConfigKey) || model.GetRegisteredConfigBool(model.MCPAllowExecConfigKey) {
		t.Fatal("关写入时执行档应当一并关闭、MCP 总开关保持开启")
	}
}

// 打开父开关时，请求里没提到的子开关一并置为关闭：老版本关 MCP 不会顺带关写入，升级后的库里可能留着
// mcp_enabled=false、mcp_allow_mutations=true，只发 {mcp_enabled:true} 不能让写入档 / 执行档悄悄生效。
func TestSecuritySwitchesOpenParentResetsUnmentionedChildren(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	_, token := mustSecuritySwitchAdmin(t, "switch-stale-admin")

	seed := func(enabled, mutations, exec string) {
		t.Helper()
		for key, value := range map[string]string{model.MCPEnabledConfigKey: enabled, model.MCPAllowMutationsConfigKey: mutations, model.MCPAllowExecConfigKey: exec} {
			if err := model.SetConfig(key, value); err != nil {
				t.Fatalf("seed %s: %v", key, err)
			}
		}
	}
	// 响应里的 data 必须与库里的最终状态一致，且等于期望值
	assertFinal := func(label string, code int, payload map[string]interface{}, enabled, mutations, exec bool) {
		t.Helper()
		if code != http.StatusOK {
			t.Fatalf("%s: 应当保存成功，实际 %d %v", label, code, payload)
		}
		want := map[string]bool{model.MCPEnabledConfigKey: enabled, model.MCPAllowMutationsConfigKey: mutations, model.MCPAllowExecConfigKey: exec}
		data, _ := payload["data"].(map[string]interface{})
		for key, value := range want {
			if got := model.GetRegisteredConfigBool(key); got != value {
				t.Errorf("%s: 库里 %s 应为 %v，实际 %v", label, key, value, got)
			}
			if data[key] != value {
				t.Errorf("%s: 响应 data.%s 应为 %v，实际 %v", label, key, value, data[key])
			}
		}
	}

	// 1. 只开 MCP：残留的写入、执行都被置为关闭，审计里也如实记下这两项被关
	seed("false", "true", "true")
	code, payload := putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true, "password": securitySwitchTestPassword})
	assertFinal("只开 MCP", code, payload, true, false, false)
	audits := auditRowsInternal(t, service.AuditSecuritySwitchUpdate)
	if len(audits) != 3 || audits[0].Detail != "开启了 MCP 服务" || audits[1].Detail != "关闭了 MCP 允许写入" || audits[2].Detail != "关闭了 MCP 允许执行代码类工具" {
		t.Fatalf("三项变化应当各记一条审计，实际 %+v", audits)
	}

	// 2. MCP 已开、只开写入：残留的执行档被置为关闭
	seed("true", "false", "true")
	code, payload = putSecuritySwitches(t, engine, token, map[string]any{"mcp_allow_mutations": true, "password": securitySwitchTestPassword})
	assertFinal("只开写入", code, payload, true, true, false)

	// 3. 同时开 MCP 与写入、没提执行：库里残留的写入=true 不算「已生效」，执行档照样置为关闭
	seed("false", "true", "true")
	code, payload = putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true, "mcp_allow_mutations": true, "password": securitySwitchTestPassword})
	assertFinal("开 MCP 与写入", code, payload, true, true, false)

	// 4. 显式带了子开关时按请求来
	seed("false", "true", "true")
	code, payload = putSecuritySwitches(t, engine, token, map[string]any{
		"mcp_enabled": true, "mcp_allow_mutations": true, "mcp_allow_exec": true, "password": securitySwitchTestPassword,
	})
	assertFinal("三项都显式开", code, payload, true, true, true)

	// 5. 显式要开执行、写入却被置为关闭：依赖校验照旧回 400，什么都不写
	seed("false", "true", "true")
	code, payload = putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true, "mcp_allow_exec": true, "password": securitySwitchTestPassword})
	assertSwitchError(t, "开 MCP 与执行、没提写入", code, payload, http.StatusBadRequest, "invalid_switch_combo", "请先开启允许写入")
	if model.GetRegisteredConfigBool(model.MCPEnabledConfigKey) || !model.GetRegisteredConfigBool(model.MCPAllowMutationsConfigKey) {
		t.Fatal("组合不合法时整个请求都不应写入")
	}
}

func TestSecuritySwitchesRequireTOTPWhenTwoFactorEnabled(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	user, token := mustSecuritySwitchAdmin(t, "switch-2fa-admin")
	secret, _, err := service.SetupTwoFactor(user.ID)
	if err != nil {
		t.Fatalf("setup 2fa: %v", err)
	}
	if err := database.DB.Model(&model.TwoFactorAuth{}).Where("user_id = ?", user.ID).Update("enabled", true).Error; err != nil {
		t.Fatalf("enable 2fa: %v", err)
	}
	invalid := ""
	for i := 0; i < 32 && invalid == ""; i++ {
		if candidate := fmt.Sprintf("%06d", 100000+i); !service.ValidateTOTP(secret, candidate) {
			invalid = candidate
		}
	}

	body := map[string]any{"console_enabled": true, "password": securitySwitchTestPassword}
	code, payload := putSecuritySwitches(t, engine, token, body)
	assertSwitchError(t, "缺验证码", code, payload, http.StatusBadRequest, "two_factor_required", "请输入两步验证码")
	body["totp_code"] = invalid
	code, payload = putSecuritySwitches(t, engine, token, body)
	assertSwitchError(t, "验证码错误", code, payload, http.StatusBadRequest, "invalid_totp", "两步验证码错误")
	body["totp_code"] = service.GenerateCurrentTOTPForTest(secret)
	if code, payload = putSecuritySwitches(t, engine, token, body); code != http.StatusOK || !model.GetRegisteredConfigBool(model.ConsoleEnabledConfigKey) {
		t.Fatalf("密码与验证码都对时应当保存，实际 %d %v", code, payload)
	}
}

func TestSecuritySwitchesLockAfterFiveFailures(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	_, token := mustSecuritySwitchAdmin(t, "switch-lock-admin")

	for i := 1; i <= 5; i++ {
		code, payload := putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true, "password": "wrong-pass"})
		assertSwitchError(t, fmt.Sprintf("第 %d 次错误", i), code, payload, http.StatusBadRequest, "invalid_password", "密码错误")
	}
	code, payload := putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true, "password": securitySwitchTestPassword})
	assertSwitchError(t, "锁定后密码对了也不行", code, payload, http.StatusTooManyRequests, "too_many_attempts", "验证失败次数过多，请 15 分钟后再试")
	if model.GetRegisteredConfigBool(model.MCPEnabledConfigKey) {
		t.Fatal("锁定期间不应写入")
	}
	// 锁定不影响关闭（止血要快）
	if code, payload := putSecuritySwitches(t, engine, token, map[string]any{"console_enabled": false}); code != http.StatusOK {
		t.Fatalf("锁定期间关闭仍应可用，实际 %d %v", code, payload)
	}

	// 锁到期后恢复（把锁定时间拨回去模拟 15 分钟已过）
	securitySwitchAttempts.Lock()
	attempt := securitySwitchAttempts.byUser["switch-lock-admin"]
	attempt.lockedUntil = time.Now().Add(-time.Second)
	attempt.windowStart = time.Now().Add(-securitySwitchLockWindow - time.Minute)
	securitySwitchAttempts.Unlock()
	if code, payload := putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": true, "password": securitySwitchTestPassword}); code != http.StatusOK {
		t.Fatalf("锁到期后应当恢复，实际 %d %v", code, payload)
	}
}

// 并发猜密码也只能有 5 次机会：bcrypt 很慢，验证不串行时一批并发请求会在第一次失败记账前全部越过锁定判断。
func TestSecuritySwitchesLockHoldsUnderConcurrentGuesses(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	_, token := mustSecuritySwitchAdmin(t, "switch-race-admin")

	const attempts = 12
	body, _ := json.Marshal(map[string]any{"mcp_enabled": true, "password": "wrong-pass"})
	codes := make(chan int, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPut, "/api/v1/system/security-switches", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			codes <- rec.Code
		}()
	}
	wg.Wait()
	close(codes)
	counts := map[int]int{}
	for code := range codes {
		counts[code]++
	}
	if counts[http.StatusBadRequest] != securitySwitchMaxFailures || counts[http.StatusTooManyRequests] != attempts-securitySwitchMaxFailures {
		t.Fatalf("并发 %d 次错误密码应当恰好 %d 次 400、其余 429，实际 %v", attempts, securitySwitchMaxFailures, counts)
	}
}

func TestSecuritySwitchesRejectAppAndNonAdminTokens(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	operator := testutil.MustCreateUser(t, "switch-operator", "operator")
	for name, token := range map[string]string{
		"应用令牌":     testutil.MustCreateAppToken(t, "switch-app", "*,mcp"),
		"operator": testutil.MustCreateAccessToken(t, operator.Username, operator.Role),
	} {
		if code, payload := putSecuritySwitches(t, engine, token, map[string]any{"mcp_enabled": false}); code != http.StatusForbidden {
			t.Errorf("%s 应当 403，实际 %d %v", name, code, payload)
		}
	}
}

// R4.2：通用配置接口不能再改这四个键；值与当前相同就忽略这一项、照常保存其它项。
func TestGenericConfigAPIProtectsSecuritySwitches(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	_, token := mustSecuritySwitchAdmin(t, "switch-config-admin")
	const protected = "MCP 与系统命令行的开关请在系统设置对应卡片里修改（需要验证密码）"

	for _, key := range model.SecuritySwitchConfigKeys {
		rec := consoleRequest(t, engine, http.MethodPost, "/api/v1/configs", token, map[string]string{"key": key, "value": "true"})
		assertSwitchError(t, "POST "+key, rec.Code, decodeConsoleJSON(t, rec), http.StatusBadRequest, "security_switch_protected", protected)
		rec = consoleRequest(t, engine, http.MethodDelete, "/api/v1/configs/"+key, token, nil)
		assertSwitchError(t, "DELETE "+key, rec.Code, decodeConsoleJSON(t, rec), http.StatusBadRequest, "security_switch_protected", protected)
	}
	if rec := consoleRequest(t, engine, http.MethodPost, "/api/v1/configs", token, map[string]string{"key": model.MCPEnabledConfigKey, "value": "false"}); rec.Code != http.StatusOK {
		t.Fatalf("值与当前相同的单项保存应当照常成功，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 整组保存：带着没动过的开关照常保存其它项
	rec := consoleRequest(t, engine, http.MethodPut, "/api/v1/configs/batch", token, map[string]any{"configs": map[string]string{
		"panel_title": "批量保存的标题", model.MCPEnabledConfigKey: "false", model.ConsoleEnabledConfigKey: "false",
	}})
	if rec.Code != http.StatusOK || model.GetRegisteredConfig("panel_title") != "批量保存的标题" {
		t.Fatalf("开关值没变时其它项应当照常保存，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 开关值要变：整个请求 400，什么都不写
	rec = consoleRequest(t, engine, http.MethodPut, "/api/v1/configs/batch", token, map[string]any{"configs": map[string]string{
		"panel_title": "不该写进去", model.MCPAllowExecConfigKey: "true",
	}})
	assertSwitchError(t, "batch 改开关", rec.Code, decodeConsoleJSON(t, rec), http.StatusBadRequest, "security_switch_protected", protected)
	if model.GetRegisteredConfig("panel_title") != "批量保存的标题" || model.GetRegisteredConfigBool(model.MCPAllowExecConfigKey) {
		t.Fatal("被拦下的整组保存不应写入任何一项")
	}
}

// R5：命令行总开关关着时 run 回 403，meta 带 enabled；关掉开关时正在跑的命令立即停掉。
func TestConsoleSwitchGatesRunAndStopsRunningCommands(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newSecuritySwitchTestEngine(t)
	_, token := mustSecuritySwitchAdmin(t, "switch-console-admin")

	rec := consoleRequest(t, engine, http.MethodGet, "/api/v1/system/console/meta", token, nil)
	if rec.Code != http.StatusOK || decodeConsoleJSON(t, rec)["enabled"] != false {
		t.Fatalf("默认关闭时 meta 照常 200 且 enabled=false，实际 %d %s", rec.Code, rec.Body.String())
	}
	rec = consoleRequest(t, engine, http.MethodPost, "/api/v1/system/console/run", token, map[string]string{"command": "echo hi"})
	assertSwitchError(t, "关着时运行", rec.Code, decodeConsoleJSON(t, rec), http.StatusForbidden, "console_disabled",
		"系统命令行未开启，请到「系统设置 → 任务运行」开启（需要验证密码）")

	requireBash(t)
	if code, payload := putSecuritySwitches(t, engine, token, map[string]any{"console_enabled": true, "password": securitySwitchTestPassword}); code != http.StatusOK {
		t.Fatalf("开启命令行应当成功，实际 %d %v", code, payload)
	}
	runID := mustStartConsoleCommand(t, engine, token, "sleep 30")
	if code, payload := putSecuritySwitches(t, engine, token, map[string]any{"console_enabled": false}); code != http.StatusOK {
		t.Fatalf("关闭命令行应当成功，实际 %d %v", code, payload)
	}
	data := awaitConsoleRunDone(t, engine, token, runID)
	if data["status"] != "stopped" {
		t.Fatalf("关掉开关时在跑的命令应当被停掉，实际 %v", data)
	}
}

func auditRowsInternal(t *testing.T, action string) []model.SecurityAudit {
	t.Helper()
	var rows []model.SecurityAudit
	if err := database.DB.Where("action = ?", action).Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("query security audits: %v", err)
	}
	return rows
}
