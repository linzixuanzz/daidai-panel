package service

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"daidai-panel/config"
	"daidai-panel/database"
	"daidai-panel/middleware"
	"daidai-panel/model"
	"daidai-panel/testutil"
)

// mustCreateScopeTestEnv 建一条环境变量；enabled=false 要单独更新（Enabled 带 default:true，零值写不进去）。
func mustCreateScopeTestEnv(t *testing.T, name, value string, enabled bool) uint {
	t.Helper()
	row := model.EnvVar{Name: name, Value: value, Enabled: true}
	if err := database.DB.Create(&row).Error; err != nil {
		t.Fatalf("create env %s: %v", name, err)
	}
	if !enabled {
		if err := database.DB.Model(&row).Update("enabled", false).Error; err != nil {
			t.Fatalf("disable env %s: %v", name, err)
		}
	}
	return row.ID
}

func sortedIDs(ids []uint) string {
	copied := append([]uint{}, ids...)
	sort.Slice(copied, func(i, j int) bool { return copied[i] < copied[j] })
	return fmt.Sprint(copied)
}

// #187：派生令牌与本次运行的令牌同用户名 / 角色 / 有效期，只替换携带令牌的变量；
// 允许的行 = 该变量名下的已启用行里，整行就是分到的账号、或拆开后含分到的账号的那些；吊销后拉黑且登记删除。
func TestIssueAccountScopedScriptTokenScopesRowsAndRevokes(t *testing.T) {
	testutil.SetupTestEnv(t)

	id1 := mustCreateScopeTestEnv(t, "CK", "a1", true)
	id2 := mustCreateScopeTestEnv(t, "CK", "a2", true)
	mustCreateScopeTestEnv(t, "CK", "a2", false) // 禁用的同值行不算
	idMulti := mustCreateScopeTestEnv(t, "CK", "a4&a5", true)
	mustCreateScopeTestEnv(t, "OTHER", "a2", true) // 其它变量名同值也不进名单

	parent, err := middleware.GenerateTemporaryAccessTokenInfo(middleware.ScriptTokenUsername, "operator", 2*time.Hour)
	if err != nil {
		t.Fatalf("sign parent: %v", err)
	}
	processEnv := map[string]string{
		"DAIDAI_TOKEN":        parent.Token,
		"DAIDAI_NOTIFY_TOKEN": parent.Token,
		"DAIDAI_API_BASE":     "http://127.0.0.1:5701/api/v1",
		"CK":                  "a2",
	}

	info, err := IssueAccountScopedScriptToken(processEnv, "CK", []string{"a2"})
	if err != nil || info == nil {
		t.Fatalf("expected derived token, got %v / %v", info, err)
	}
	if processEnv["DAIDAI_TOKEN"] == parent.Token || processEnv["DAIDAI_NOTIFY_TOKEN"] != processEnv["DAIDAI_TOKEN"] {
		t.Fatalf("DAIDAI_TOKEN 与 DAIDAI_NOTIFY_TOKEN 都应换成同一枚派生令牌：%#v", processEnv)
	}
	if processEnv["CK"] != "a2" || processEnv["DAIDAI_API_BASE"] != "http://127.0.0.1:5701/api/v1" {
		t.Fatalf("其它变量不应被改动：%#v", processEnv)
	}
	claims, err := middleware.ParseToken(processEnv["DAIDAI_TOKEN"])
	if err != nil {
		t.Fatalf("parse derived: %v", err)
	}
	if claims.ID != info.JTI || claims.ID == parent.JTI {
		t.Fatalf("派生令牌应有自己的 jti：derived=%s info=%s parent=%s", claims.ID, info.JTI, parent.JTI)
	}
	if claims.Username != middleware.ScriptTokenUsername || claims.Role != "operator" || claims.NotifyOnly {
		t.Fatalf("派生令牌的身份应与本次运行的令牌一致：%#v", claims)
	}
	if diff := claims.ExpiresAt.Time.Sub(parent.ExpiresAt); diff > 5*time.Second || diff < -5*time.Second {
		t.Fatalf("派生令牌的有效期应与本次运行的令牌一致：derived=%v parent=%v", claims.ExpiresAt.Time, parent.ExpiresAt)
	}

	scope := LookupScriptTokenAccountScope(info.JTI)
	if scope == nil || scope.EnvName != "CK" || sortedIDs(scope.AllowedIDs) != sortedIDs([]uint{id2}) {
		t.Fatalf("拆分范围应只有启用的 a2 那一行（%d），实际 %#v", id2, scope)
	}
	if LookupScriptTokenAccountScope(parent.JTI) != nil {
		t.Fatal("本次运行的令牌本身不该有拆分范围")
	}

	// desi 选中多个账号：一行里拼了多个账号的，含分到的账号就整行放行
	descEnv := map[string]string{"DAIDAI_TOKEN": parent.Token}
	multi, err := IssueAccountScopedScriptToken(descEnv, "CK", []string{"a1", "a5"})
	if err != nil || multi == nil {
		t.Fatalf("expected derived token for desi, got %v / %v", multi, err)
	}
	if got := LookupScriptTokenAccountScope(multi.JTI); got == nil || sortedIDs(got.AllowedIDs) != sortedIDs([]uint{id1, idMulti}) {
		t.Fatalf("desi 范围应是 a1 与 a4&a5 两行，实际 %#v", got)
	}

	revokeAccountScopedScriptToken(info)
	revokeAccountScopedScriptToken(multi)
	revokeAccountScopedScriptToken(nil) // 空值 no-op
	for _, jti := range []string{info.JTI, multi.JTI} {
		if !middleware.IsTokenBlocked(jti) {
			t.Fatalf("吊销后派生令牌 %s 应被拉黑", jti)
		}
		if LookupScriptTokenAccountScope(jti) != nil {
			t.Fatalf("吊销后拆分范围 %s 应被删除", jti)
		}
	}
	if middleware.IsTokenBlocked(parent.JTI) {
		t.Fatal("吊销派生令牌不应连带拉黑本次运行的令牌")
	}
}

// notify-only（任务限定了可用环境变量，#168）、没有脚本令牌、不是面板签给脚本的令牌：都不派生，环境原样。
func TestIssueAccountScopedScriptTokenSkipsNotifyOnlyAndForeignTokens(t *testing.T) {
	testutil.SetupTestEnv(t)
	mustCreateScopeTestEnv(t, "CK", "a1", true)

	notifyOnly, err := middleware.GenerateNotifyOnlyAccessTokenInfo(middleware.ScriptTokenUsername, "operator", time.Hour)
	if err != nil {
		t.Fatalf("sign notify-only: %v", err)
	}
	userToken, err := middleware.GenerateTemporaryAccessTokenInfo("alice", "admin", time.Hour)
	if err != nil {
		t.Fatalf("sign user token: %v", err)
	}

	cases := map[string]map[string]string{
		"notify-only": {"DAIDAI_TOKEN": notifyOnly.Token, "DAIDAI_NOTIFY_TOKEN": notifyOnly.Token},
		"无令牌":         {"CK": "a1"},
		"非脚本令牌":       {"DAIDAI_TOKEN": userToken.Token},
		"解析不了":        {"DAIDAI_TOKEN": "not-a-jwt"},
	}
	for name, env := range cases {
		before := fmt.Sprint(env)
		info, err := IssueAccountScopedScriptToken(env, "CK", []string{"a1"})
		if err != nil || info != nil {
			t.Fatalf("%s 不应派生，got %v / %v", name, info, err)
		}
		if fmt.Sprint(env) != before {
			t.Fatalf("%s 环境不应被改动：%v → %v", name, before, env)
		}
	}
}

// 关停兜底：登记表里还没吊销的派生令牌由 revokeUnsettledScriptTokens 一并吊销。
func TestRevokeUnsettledScriptTokensCoversAccountScopedTokens(t *testing.T) {
	testutil.SetupTestEnv(t)
	mustCreateScopeTestEnv(t, "CK", "a1", true)

	parent, err := middleware.GenerateTemporaryAccessTokenInfo(middleware.ScriptTokenUsername, "operator", time.Hour)
	if err != nil {
		t.Fatalf("sign parent: %v", err)
	}
	info, err := IssueAccountScopedScriptToken(map[string]string{"DAIDAI_TOKEN": parent.Token}, "CK", []string{"a1"})
	if err != nil || info == nil {
		t.Fatalf("expected derived token, got %v / %v", info, err)
	}

	if revoked := NewTaskExecutor().revokeUnsettledScriptTokens(); revoked < 1 {
		t.Fatalf("关停兜底应吊销派生令牌，revoked=%d", revoked)
	}
	if !middleware.IsTokenBlocked(info.JTI) || LookupScriptTokenAccountScope(info.JTI) != nil {
		t.Fatal("关停兜底后派生令牌应被拉黑且拆分范围删除")
	}
}

// 端到端：经 RunCommandWithPlan 真跑 conc / desi。conc 每个进程拿到不同的派生令牌、各自的范围只有自己那一行；
// desi 一枚派生令牌、范围是选中的几行；跑完全部吊销。进程运行期间的登记在 onProcessStart 里抓（此时令牌已登记、尚未吊销）。
func TestRunCommandIssuesAccountScopedTokensPerProcess(t *testing.T) {
	testutil.SetupTestEnv(t)

	ids := []uint{
		mustCreateScopeTestEnv(t, "CK", "a1", true),
		mustCreateScopeTestEnv(t, "CK", "a2", true),
		mustCreateScopeTestEnv(t, "CK", "a3", true),
	}

	pythonVersion := DefaultPythonVersion()
	venvBin := resolveManagedVenvBin(ManagedPythonVenvDir(pythonVersion))
	tokenEcho := "echo tok:$DAIDAI_TOKEN:$DAIDAI_NOTIFY_TOKEN:end"
	if runtime.GOOS == "windows" {
		tokenEcho = "echo tok:%DAIDAI_TOKEN%:%DAIDAI_NOTIFY_TOKEN%:end"
	}
	writeFakeExecutable(t, venvBin, "tokenprobe", []string{tokenEcho})

	parent, err := middleware.GenerateTemporaryAccessTokenInfo(middleware.ScriptTokenUsername, "operator", time.Hour)
	if err != nil {
		t.Fatalf("sign parent: %v", err)
	}
	envVars := map[string]string{
		"DAIDAI_PYTHON_VERSION": pythonVersion,
		"DAIDAI_TOKEN":          parent.Token,
		"DAIDAI_NOTIFY_TOKEN":   parent.Token,
		"CK":                    "a1&a2&a3",
	}
	tokenPattern := regexp.MustCompile(`tok:([A-Za-z0-9_\-.]+):([A-Za-z0-9_\-.]+):end`)

	run := func(command string) (string, map[string]ScriptTokenAccountScope) {
		t.Helper()
		plan, err := ParseCommandExecutionPlan(command, config.C.Data.ScriptsDir)
		if err != nil {
			t.Fatalf("parse %q: %v", command, err)
		}
		var output strings.Builder
		var seenMu sync.Mutex
		seen := map[string]ScriptTokenAccountScope{}
		onStart := func(_ *os.Process) {
			scriptTokenAccountScopesMu.Lock()
			defer scriptTokenAccountScopesMu.Unlock()
			seenMu.Lock()
			defer seenMu.Unlock()
			for jti, entry := range scriptTokenAccountScopes {
				seen[jti] = entry.scope
			}
		}
		result, _, err := RunCommandWithPlan(plan, 10, envVars, 1<<20, func(chunk string) { output.WriteString(chunk) }, onStart)
		if err != nil || result.ReturnCode != 0 {
			t.Fatalf("run %q: %v output=%s", command, err, output.String())
		}
		return output.String(), seen
	}

	assertDerived := func(token, notifyToken string) *middleware.Claims {
		t.Helper()
		if token == parent.Token || notifyToken != token {
			t.Fatalf("进程里的 DAIDAI_TOKEN / DAIDAI_NOTIFY_TOKEN 应是同一枚派生令牌，parent=%v token=%s notify=%s", token == parent.Token, token, notifyToken)
		}
		claims, err := middleware.ParseToken(token)
		if err != nil {
			t.Fatalf("parse derived: %v", err)
		}
		if !middleware.IsTokenBlocked(claims.ID) || LookupScriptTokenAccountScope(claims.ID) != nil {
			t.Fatalf("进程结束后派生令牌 %s 应已吊销且删掉范围", claims.ID)
		}
		return claims
	}

	// conc：每行 [CK#n] tok:... 对应一个进程
	concOutput, concSeen := run(`task tokenprobe conc CK 1-3`)
	jtis := map[string]bool{}
	for index := 1; index <= 3; index++ {
		var line string
		for _, candidate := range strings.Split(concOutput, "\n") {
			if strings.HasPrefix(candidate, fmt.Sprintf("[CK#%d] tok:", index)) {
				line = candidate
			}
		}
		match := tokenPattern.FindStringSubmatch(line)
		if match == nil {
			t.Fatalf("没找到 CK#%d 的令牌输出，output=%q", index, concOutput)
		}
		claims := assertDerived(match[1], match[2])
		jtis[claims.ID] = true
		scope, ok := concSeen[claims.ID]
		if !ok || scope.EnvName != "CK" || sortedIDs(scope.AllowedIDs) != sortedIDs([]uint{ids[index-1]}) {
			t.Fatalf("CK#%d 的拆分范围应只有第 %d 行（%d），实际 %#v", index, index, ids[index-1], scope)
		}
	}
	if len(jtis) != 3 {
		t.Fatalf("conc 三个进程应各拿一枚不同的派生令牌，实际 %v", jtis)
	}

	// desi：单进程，范围是选中的第 2、3 行
	desiOutput, desiSeen := run(`task tokenprobe desi CK 2-3`)
	match := tokenPattern.FindStringSubmatch(desiOutput)
	if match == nil {
		t.Fatalf("没找到 desi 的令牌输出，output=%q", desiOutput)
	}
	claims := assertDerived(match[1], match[2])
	if scope, ok := desiSeen[claims.ID]; !ok || sortedIDs(scope.AllowedIDs) != sortedIDs([]uint{ids[1], ids[2]}) {
		t.Fatalf("desi 的拆分范围应是第 2、3 行，实际 %#v", scope)
	}

	// normal：不派生，用的就是本次运行的令牌
	normalOutput, _ := run(`task tokenprobe`)
	if match := tokenPattern.FindStringSubmatch(normalOutput); match == nil || match[1] != parent.Token {
		t.Fatalf("normal 模式应原样使用本次运行的令牌，output=%q", normalOutput)
	}
	if middleware.IsTokenBlocked(parent.JTI) {
		t.Fatal("本次运行的令牌不该被 RunCommandWithPlan 吊销（它由执行器在结算时吊销）")
	}
}
