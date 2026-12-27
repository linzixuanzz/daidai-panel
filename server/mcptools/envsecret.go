package mcptools

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"
)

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

// EnvValueSource 返回环境变量页里全部变量（含禁用的）的原始值，供 maskEnvValuesInText 替换用。
// 本包按设计不碰数据库，所以和 ServerVersion 一样由调用方在启动时写入（handler.NewMCPHandler 与 cmd/ddp 的 runMCP）。
// 每次工具调用现取、不做缓存：变量刚改完，下一次调用就要按新值替换。为 nil 时不做任何替换。
var EnvValueSource func() []string

// minMaskedEnvValueRunes 是参与替换的最短长度（按字符数）。
// 再短的值（1、true、python3）在正常日志里到处都是，替换了日志就没法看了。
const minMaskedEnvValueRunes = 8

// maskEnvValuesInText 把日志正文 / 运行输出里出现的环境变量值换成固定的 ******（#205），第二个返回值表示有没有换过。
//
// 起因：list_envs 早就遮蔽了值，但 AI 写一段打印变量的代码跑一下、或者看一眼任务日志，明文照样进它的上下文。
// 这只防「正常干活时顺带看到」，防不住故意绕过：脚本把值倒序、编码、拆开再输出就认不出来了。
//
// 只给日志正文与运行输出用，不要挪到 renderOutput 做成统一过滤：脚本内容、任务命令、订阅地址是
// 「读出来改一改再写回去」的字段，打了码再被 AI 原样保存，真实内容就被星号覆盖了。
// 调用方必须先替换、再 tailText 截断：反过来的话，跨在截断点上的值会露出后半截。
func maskEnvValuesInText(text string) (string, bool) {
	if EnvValueSource == nil {
		return text, false
	}
	seen := map[string]bool{}
	var needles []string
	for _, value := range EnvValueSource() {
		// 整段之外还要认其中一段：conc / desi 按 & 分账号，脚本拿到、打印的往往只是一段；多行值同理按行认。
		segments := append([]string{value}, strings.Split(value, "&")...)
		// 面板分账号还认 && 分隔和 JSON 字符串数组（service.splitTaskEnvValues），脚本拿到的是其中一项，也要认。
		segments = append(segments, strings.Split(value, "&&")...)
		var accounts []string
		if json.Unmarshal([]byte(value), &accounts) == nil {
			segments = append(segments, accounts...)
		}
		for _, segment := range segments {
			for _, piece := range append([]string{segment}, strings.Split(segment, "\n")...) {
				piece = strings.TrimSpace(piece)
				if utf8.RuneCountInString(piece) < minMaskedEnvValueRunes || seen[piece] {
					continue
				}
				seen[piece] = true
				needles = append(needles, piece)
				// 同名多条合并注入时，值里的 \ 会被写成 \\（service.escapeTaskEnvValue），脚本打印出来的是转义后的样子。
				if strings.Contains(piece, `\`) {
					needles = append(needles, strings.ReplaceAll(piece, `\`, `\\`))
				}
			}
		}
	}
	// 长的先换：一个值是另一个的前缀时，先换短的会留下长值的尾巴。
	sort.Slice(needles, func(i, j int) bool { return len(needles[i]) > len(needles[j]) })
	masked := text
	for _, needle := range needles {
		masked = strings.ReplaceAll(masked, needle, "******")
	}
	return masked, masked != text
}
