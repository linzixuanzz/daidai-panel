package service

import (
	"strings"
	"sync"
	"time"

	"daidai-panel/database"
	"daidai-panel/middleware"
	"daidai-panel/model"
)

// #187：任务按账号拆分（conc / desi）时，每个账号进程只拿到自己那几个账号，
// 但脚本带着 DAIDAI_TOKEN 调 GET /envs 能把全部账号重新读回来（青龙脚本常这么干），三个进程就都跑成了账号 1。
// 所以按账号拆分时给每个进程另签一枚「派生脚本令牌」，并在进程内登记它能看到这个变量名下的哪几行：
// 面板的环境变量只读接口按 jti 查到登记，就把该变量名下不在名单里的行藏掉。
//
// 这只是让脚本「读回来的账号」与分到的一致，不是沙箱：脚本与面板同一系统用户运行，仍能直接读库。

// ScriptTokenAccountScope 是一枚派生脚本令牌的「拆分范围」：变量名 + 允许看到的 env 行 ID。
type ScriptTokenAccountScope struct {
	EnvName    string
	AllowedIDs []uint
}

// scriptTokenAccountScopeEntry 额外记下令牌本身，关停兜底吊销时要用到期时间。
type scriptTokenAccountScopeEntry struct {
	scope ScriptTokenAccountScope
	token *ScriptTokenInfo
}

var (
	scriptTokenAccountScopesMu sync.Mutex
	// 按 jti 登记。只在内存里：面板重启后表是空的，但进程结束、面板关停时派生令牌都已吊销（见 revokeAllAccountScopedScriptTokens）；
	// 只有 kill -9 / 断电时没机会吊销，那时它与本次运行的脚本令牌一样只能等有效期过去。
	scriptTokenAccountScopes = map[string]scriptTokenAccountScopeEntry{}
)

// LookupScriptTokenAccountScope 按 jti 取派生令牌的拆分范围；不是派生令牌（或已吊销）返回 nil。
// 返回副本，调用方随便改不影响登记表。
func LookupScriptTokenAccountScope(jti string) *ScriptTokenAccountScope {
	jti = strings.TrimSpace(jti)
	if jti == "" {
		return nil
	}
	scriptTokenAccountScopesMu.Lock()
	entry, ok := scriptTokenAccountScopes[jti]
	scriptTokenAccountScopesMu.Unlock()
	if !ok {
		return nil
	}
	scope := entry.scope
	scope.AllowedIDs = append([]uint{}, entry.scope.AllowedIDs...)
	return &scope
}

// IssueAccountScopedScriptToken 给一个账号进程签派生脚本令牌，并把 processEnv 里携带本次运行脚本令牌的变量换成它。
// processEnv 必须是这个进程自己的那份环境（conc / desi 都已经 clone 过），这里原地改写。
// accountValues 是这个进程分到的账号值（conc 一个、desi 选中的几个）。
//
// 不派生、原样返回 nil 的情况：环境里没有脚本令牌、令牌解析不了 / 已过期、不是面板签给脚本的那枚、
// 是 notify-only 令牌（任务限定了可用环境变量，#168，它本来就读不了 /envs，保持现状）。
// 返回非 nil 时调用方必须在进程结束后（含启动失败、被停止、超时）调 revokeAccountScopedScriptToken。
func IssueAccountScopedScriptToken(processEnv map[string]string, envName string, accountValues []string) (*ScriptTokenInfo, error) {
	envName = strings.TrimSpace(envName)
	if processEnv == nil || envName == "" || database.DB == nil {
		return nil, nil
	}
	// DAIDAI_TOKEN 与 DAIDAI_NOTIFY_TOKEN 是同一枚（见 BuildNotifyHelperEnv），哪个在就以哪个为准
	parentToken := strings.TrimSpace(processEnv["DAIDAI_TOKEN"])
	if parentToken == "" {
		parentToken = strings.TrimSpace(processEnv["DAIDAI_NOTIFY_TOKEN"])
	}
	if parentToken == "" {
		return nil, nil
	}
	claims, err := middleware.ParseToken(parentToken)
	if err != nil || claims.TokenType != "access" || claims.Username != middleware.ScriptTokenUsername || claims.NotifyOnly || claims.ExpiresAt == nil {
		return nil, nil
	}
	// 与本次运行的脚本令牌同用户名 / 角色 / 有效期
	ttl := time.Until(claims.ExpiresAt.Time)
	if ttl <= 0 {
		return nil, nil
	}

	// 签令牌时就查库算好允许的行 ID，接口里直接按 ID 过滤，分页和总数才对。
	// 允许的行 = 该变量名下的已启用行里，整行值就是分到的账号、或按 & 拆开后含分到的账号的那些。
	// 一行里拼了多个账号的整行放行（值不裁剪，已知限制，写在 docs/script-api.md）。
	wanted := make(map[string]bool, len(accountValues))
	for _, value := range accountValues {
		wanted[value] = true
	}
	var rows []model.EnvVar
	if err := database.DB.Select("id", "value").Where("name = ? AND enabled = ?", envName, true).
		Order("sort_order DESC, position ASC, created_at ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	allowedIDs := make([]uint, 0, len(accountValues))
	for _, row := range rows {
		matched := wanted[row.Value]
		if !matched {
			for _, part := range splitTaskEnvValues(row.Value) {
				if wanted[part] {
					matched = true
					break
				}
			}
		}
		if matched {
			allowedIDs = append(allowedIDs, row.ID)
		}
	}

	// 有效期在签名前一刻重算：中间那次查库若慢（SQLite 忙等），用早先算的 ttl 会让派生令牌比原令牌晚过期。
	ttl = time.Until(claims.ExpiresAt.Time)
	if ttl <= 0 {
		return nil, nil
	}
	tokenInfo, err := middleware.GenerateTemporaryAccessTokenInfo(claims.Username, claims.Role, ttl)
	if err != nil {
		return nil, err
	}
	// 只换「值就是本次运行脚本令牌」的那几个变量（DAIDAI_TOKEN、DAIDAI_NOTIFY_TOKEN），
	// 以实际注入的为准，以后 BuildNotifyHelperEnv 多注入一个别名也会一并换掉。
	for key, value := range processEnv {
		if value == parentToken {
			processEnv[key] = tokenInfo.Token
		}
	}

	info := &ScriptTokenInfo{JTI: tokenInfo.JTI, ExpiresAt: tokenInfo.ExpiresAt}
	scriptTokenAccountScopesMu.Lock()
	scriptTokenAccountScopes[info.JTI] = scriptTokenAccountScopeEntry{
		scope: ScriptTokenAccountScope{EnvName: envName, AllowedIDs: allowedIDs},
		token: info,
	}
	scriptTokenAccountScopesMu.Unlock()
	return info, nil
}

// revokeAccountScopedScriptToken 吊销派生令牌并删掉它的拆分范围。info 为空时是 no-op，重复调用安全。
// 🔴 顺序不能反：必须先拉黑再删登记。反过来的话中间那一瞬间令牌还有效、却没了范围，就能读到全部账号。
func revokeAccountScopedScriptToken(info *ScriptTokenInfo) {
	if info == nil {
		return
	}
	RevokeScriptToken(info)
	scriptTokenAccountScopesMu.Lock()
	delete(scriptTokenAccountScopes, info.JTI)
	scriptTokenAccountScopesMu.Unlock()
}

// revokeAllAccountScopedScriptTokens 吊销登记表里的全部派生令牌，返回吊销了几枚。只给面板关停兜底用：
// 截止时还在跑的账号进程等不到自己那句吊销了。
func revokeAllAccountScopedScriptTokens() int {
	scriptTokenAccountScopesMu.Lock()
	tokens := make([]*ScriptTokenInfo, 0, len(scriptTokenAccountScopes))
	for _, entry := range scriptTokenAccountScopes {
		tokens = append(tokens, entry.token)
	}
	scriptTokenAccountScopesMu.Unlock()

	for _, token := range tokens {
		revokeAccountScopedScriptToken(token)
	}
	return len(tokens)
}
