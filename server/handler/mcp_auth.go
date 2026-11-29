package handler

import (
	"crypto/subtle"
	"strings"
	"time"

	"daidai-panel/database"
	"daidai-panel/mcptools"
	"daidai-panel/middleware"
	"daidai-panel/model"
	"daidai-panel/pkg/response"

	"github.com/gin-gonic/gin"
)

// mcpDispatchTokenTTL 是 Basic 凭据现铸的应用令牌有效期。这枚令牌只在本次 HTTP 请求内部回放接口时使用，
// 从不下发给客户端；给 10 分钟只是为了盖住 run_script 最长约 50 秒的等待。
const mcpDispatchTokenTTL = 10 * time.Minute

// v4.0.4 起 MCP 只认开放 API 应用身份（2026-11-29 事故：攻击者用泄露的密码登录后，
// 直接拿网页登录令牌以管理员身份调 MCP，而调用审计只记应用令牌，一条记录都没留下）。
const (
	mcpLoginTokenForbiddenMessage = "MCP 只接受开放 API 应用凭据（Basic app_key:app_secret 或应用令牌），不接受登录令牌"
	mcpScopeForbiddenMessage      = "该应用未授权 MCP：请在「开放 API」中为它勾选「MCP 接入」"
)

// authenticateMCPRequest 校验 MCP 请求的凭据，返回回放接口时要带的 Authorization 头。
//
// 只支持两种写法（v4.0.4）：
//   - Authorization: Basic base64(app_key:app_secret)：直接用应用凭据，省去客户端先换令牌这一步；
//   - Authorization: Bearer <应用令牌>：POST /open-api/token 换来的、username 以 app: 开头的令牌。
//
// 登录令牌、脚本令牌（含 notify-only）一律 403。应用还必须在 scopes 里显式勾了 mcp（* 不算）。
// 失败时这里已写好 401 / 403（响应里不带任何工具信息），调用方直接 return。
func authenticateMCPRequest(c *gin.Context) (string, bool) {
	if appKey, appSecret, ok := c.Request.BasicAuth(); ok {
		return authenticateMCPBasic(c, appKey, appSecret)
	}

	tokenStr := middleware.ExtractBearerToken(c.GetHeader("Authorization"))
	if tokenStr == "" {
		response.Unauthorized(c, "缺少授权凭据：请使用 Authorization: Basic base64(app_key:app_secret)，或 Bearer <开放 API 应用令牌>")
		return "", false
	}
	return authenticateMCPBearer(c, tokenStr)
}

func authenticateMCPBasic(c *gin.Context, appKey, appSecret string) (string, bool) {
	appKey = strings.TrimSpace(appKey)

	var app model.OpenApp
	found := appKey != "" && database.DB.Where("app_key = ?", appKey).First(&app).Error == nil
	expected := app.AppSecret
	if !found {
		// 查不到应用时也做一次比较，不让「这个 key 存不存在」从响应耗时上看出来。
		expected = strings.Repeat("0", 64)
	}
	secretMatches := subtle.ConstantTimeCompare([]byte(expected), []byte(appSecret)) == 1
	if !found || !secretMatches {
		response.Unauthorized(c, "应用凭据无效")
		return "", false
	}
	if !app.Enabled {
		response.Unauthorized(c, "应用已被禁用")
		return "", false
	}
	// mcp 必须单独勾选：「全部（*）」不包含它，老应用升级后不会悄悄获得 MCP 能力。
	if !mcptools.ScopesAllowMCP(app.Scopes) {
		response.Forbidden(c, mcpScopeForbiddenMessage)
		return "", false
	}

	// 与 POST /open-api/token 签发的应用令牌同一形态（username=app:<key>，role=app:<scopes>），
	// 回放时照常经过 JWTAuth + OpenAPIAccess，scope、限流、审计都记在这个应用名下。
	token, err := middleware.GenerateTemporaryAccessToken("app:"+app.AppKey, "app:"+app.Scopes, mcpDispatchTokenTTL)
	if err != nil {
		response.InternalError(c, "生成令牌失败")
		return "", false
	}
	return "Bearer " + token, true
}

func authenticateMCPBearer(c *gin.Context, tokenStr string) (string, bool) {
	// 与 middleware.JWTAuth 同一套判定。这里没法直接挂 JWTAuth：Basic 凭据要走另一条路。
	claims, err := middleware.ParseToken(tokenStr)
	if err != nil {
		response.Unauthorized(c, "令牌无效或已过期")
		return "", false
	}
	if claims.TokenType != "access" {
		response.Unauthorized(c, "令牌类型错误")
		return "", false
	}
	// 与 JWTAuth 同一个撤销判定：只按 jti 查的话，被撤销会话续期出的登录令牌还能在这里列出工具清单
	if middleware.AccessTokenRevoked(claims) {
		response.Unauthorized(c, "令牌已被撤销")
		return "", false
	}
	// 只认应用令牌（username 以 app: 开头）。登录令牌、脚本令牌（含只能发通知的 notify-only，#168）
	// 一律 403：它们代表的是「某个人」而不是「一个单独授权过的应用」，被盗后拿来调 MCP 也不进调用审计。
	// notify-only 令牌的 username 是用户名，同样落在这一支里。
	if claims.NotifyOnly || !strings.HasPrefix(claims.Username, "app:") {
		response.Forbidden(c, mcpLoginTokenForbiddenMessage)
		return "", false
	}

	// 应用令牌固定 24 小时有效、没有 jti 没法单条吊销，禁用应用是唯一的止血手段。
	// 回放时 OpenAPIAccess 也会拦，但这里要提前拦：否则被禁用应用的旧令牌还能列出工具清单。
	var app model.OpenApp
	appKey := strings.TrimPrefix(claims.Username, "app:")
	if database.DB.Where("app_key = ?", appKey).First(&app).Error != nil || !app.Enabled {
		response.Unauthorized(c, "应用不存在或已被禁用")
		return "", false
	}
	// 按数据库里应用当前的 scopes 判定（不看令牌里签发时的 role）：管理员去掉 mcp 后旧令牌立即失效。
	if !mcptools.ScopesAllowMCP(app.Scopes) {
		response.Forbidden(c, mcpScopeForbiddenMessage)
		return "", false
	}
	return "Bearer " + tokenStr, true
}
