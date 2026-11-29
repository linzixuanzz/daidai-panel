package mcptools

import "strings"

// 敏感环境变量的判定规则，与网页端 web/src/utils/envSecret.ts（issue #127）是同一份定义。
// 两边的测试向量必须一致：改任何一边都要同步另一边，并同时更新 envsecret_test.go 与前端的两组名单。
//
// 规则：名称转大写后
//   - 任意位置包含 sensitiveEnvNameSubstrings 中的一项 → 敏感；
//   - 或者按 _ 切段后，某一段整段等于 sensitiveEnvNameSegments 中的一项 → 敏感。
//
// KEY / PASS / AUTH 这类短词只做整段匹配，是为了不误伤 SEARCH_KEYWORD、BYPASS_PROXY、AUTHOR_NAME。
var (
	sensitiveEnvNameSubstrings = []string{
		"TOKEN", "SECRET", "PASSWORD", "PASSWD", "COOKIE",
		"CREDENTIAL", "WSKEY", "PRIVATE", "APIKEY", "ACCESSKEY",
	}
	sensitiveEnvNameSegments = map[string]struct{}{
		"KEY": {}, "PWD": {}, "PASS": {}, "AUTH": {}, "SK": {},
		"AK": {}, "SID": {}, "CK": {}, "WSCK": {},
	}
)

// v4.0.4 起 MCP 的输出不再用这套按名字猜的规则决定遮不遮：所有环境变量的值一律遮蔽（见 slimEnv）。
// 2026-11-29 事故里 elmck、sfsyUrl、kgck 这类名字都没命中，明文进了攻击者的上下文。
// 这个函数仍保留，作为与网页端同一份定义的对照（envsecret_test.go 的两组名单）。

// IsSensitiveEnvName 判断环境变量名是否像凭据。
func IsSensitiveEnvName(name string) bool {
	upper := strings.ToUpper(name)
	if upper == "" {
		return false
	}
	for _, needle := range sensitiveEnvNameSubstrings {
		if strings.Contains(upper, needle) {
			return true
		}
	}
	for _, segment := range strings.Split(upper, "_") {
		if _, hit := sensitiveEnvNameSegments[segment]; hit {
			return true
		}
	}
	return false
}

// runtimeEnvExactNames / runtimeEnvPrefixes 是「影响脚本运行方式」的环境变量（v4.0.4，不区分大小写）：
// 改了它们就能让面板之后跑的每个脚本先执行一段任意代码（NODE_OPTIONS=--require、BASH_ENV、LD_PRELOAD、
// GIT_SSH_COMMAND 等），等于执行代码。MCP 写入档里创建或修改这类变量要求开启执行代码档。
var (
	runtimeEnvExactNames = map[string]struct{}{
		"NODE_OPTIONS": {}, "NODE_PATH": {}, "BASH_ENV": {}, "ENV": {}, "PATH": {}, "SHELLOPTS": {},
		"PS4": {}, "PROMPT_COMMAND": {}, "PYTHONPATH": {}, "PYTHONSTARTUP": {}, "PYTHONHOME": {},
		"PYTHONINSPECT": {}, "PERL5OPT": {}, "PERL5LIB": {}, "PERLLIB": {}, "RUBYOPT": {}, "RUBYLIB": {},
		"JAVA_TOOL_OPTIONS": {}, "_JAVA_OPTIONS": {}, "JDK_JAVA_OPTIONS": {},
	}
	runtimeEnvPrefixes = []string{"LD_", "DYLD_", "BASH_FUNC_", "GIT_"}
)

// IsRuntimeEnvName 判断环境变量名是否会影响脚本的运行方式（见上面的名单）。
func IsRuntimeEnvName(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return false
	}
	if _, hit := runtimeEnvExactNames[upper]; hit {
		return true
	}
	for _, prefix := range runtimeEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// MaskEnvValue 遮蔽敏感值：超过 8 个字符时保留前 3 后 3、中间固定 6 个星号；
// 否则整段换成固定 8 个星号。遮罩长度固定，不泄露原值长度。
//
// 按字符（rune）计数：网页端按 UTF-16 码元计数，两者只在罕见的补充平面字符上有差别，
// 这里优先保证输出是合法 UTF-8。
func MaskEnvValue(value string) string {
	runes := []rune(value)
	if len(runes) > 8 {
		return string(runes[:3]) + "******" + string(runes[len(runes)-3:])
	}
	return "********"
}
