package handler_test

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"daidai-panel/database"
	"daidai-panel/middleware"
	"daidai-panel/model"
	"daidai-panel/service"
	"daidai-panel/testutil"
)

// envIDsOf 取列表响应里每条的 name#id，排好序便于比较。
func envIDsOf(t *testing.T, items []interface{}) string {
	t.Helper()
	keys := make([]string, 0, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]interface{})
		keys = append(keys, fmt.Sprintf("%v#%v", item["name"], item["id"]))
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// #187：按账号拆分时账号进程拿的是派生脚本令牌，GET /envs（含 keyword、all=1、分页总数）、/envs/:id、
// export、export-all、export-files 都只看得到该变量名下分给它的行；其它变量名不受影响；一行拼多个账号的整行原样返回。
func TestEnvReadEndpointsHonorAccountScopedScriptToken(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newProtectedRouter()

	createEnv := func(name, value string, enabled bool, position float64) uint {
		t.Helper()
		row := model.EnvVar{Name: name, Value: value, Enabled: true, Position: position}
		if err := database.DB.Create(&row).Error; err != nil {
			t.Fatalf("create env: %v", err)
		}
		if !enabled {
			database.DB.Model(&row).Update("enabled", false)
		}
		return row.ID
	}
	id1 := createEnv("CK", "a1", true, 1000)
	id2 := createEnv("CK", "a2", true, 2000)
	id3 := createEnv("CK", "a3", true, 3000)
	idMulti := createEnv("CK", "a4&a5", true, 4000)
	idDisabled := createEnv("CK", "a2", false, 5000)
	idOther := createEnv("OTHER", "x1", true, 6000)

	parent, err := middleware.GenerateTemporaryAccessTokenInfo(middleware.ScriptTokenUsername, "operator", time.Hour)
	if err != nil {
		t.Fatalf("sign parent: %v", err)
	}
	derive := func(values ...string) map[string]string {
		t.Helper()
		env := map[string]string{"DAIDAI_TOKEN": parent.Token, "DAIDAI_NOTIFY_TOKEN": parent.Token}
		info, err := service.IssueAccountScopedScriptToken(env, "CK", values)
		if err != nil || info == nil {
			t.Fatalf("issue derived token: %v / %v", info, err)
		}
		return map[string]string{"Authorization": "Bearer " + env["DAIDAI_TOKEN"]}
	}
	scoped := derive("a2")
	parentHeaders := map[string]string{"Authorization": "Bearer " + parent.Token}

	list := func(headers map[string]string, query string) (string, float64) {
		t.Helper()
		rec := performRequest(engine, http.MethodGet, "/api/v1/envs"+query, headers)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /envs%s 应 200，实际 %d：%s", query, rec.Code, rec.Body.String())
		}
		payload := decodeJSONMap(t, rec)
		items, _ := payload["data"].([]interface{})
		total, _ := payload["total"].(float64)
		return envIDsOf(t, items), total
	}
	key := func(name string, id uint) string { return fmt.Sprintf("%s#%d", name, id) }
	join := func(keys ...string) string { sort.Strings(keys); return strings.Join(keys, ",") }

	// all=1：CK 只剩 a2 那一行（禁用的同值行不在名单里），OTHER 不受影响
	if got, total := list(scoped, "?all=1"); got != join(key("CK", id2), key("OTHER", idOther)) || total != 2 {
		t.Fatalf("all=1 过滤不对：%s total=%v", got, total)
	}
	// keyword 里带 OR：过滤条件必须和它是 AND 关系，不能被 OR 绕过去
	if got, total := list(scoped, "?keyword=a&all=1"); got != key("CK", id2) || total != 1 {
		t.Fatalf("keyword 过滤不对：%s total=%v", got, total)
	}
	// 分页：总数按过滤后的算
	if got, total := list(scoped, "?names=CK&page=1&page_size=1"); got != key("CK", id2) || total != 1 {
		t.Fatalf("分页过滤不对：%s total=%v", got, total)
	}
	// 本次运行的令牌（没有拆分范围）照旧看得到全部
	if _, total := list(parentHeaders, "?all=1"); total != 6 {
		t.Fatalf("没有拆分范围的令牌应看到全部 6 行，实际 %v", total)
	}

	// /envs/:id：看不见的回 404，其它变量名照常
	for _, tc := range []struct {
		id   uint
		want int
	}{{id1, http.StatusNotFound}, {id3, http.StatusNotFound}, {idMulti, http.StatusNotFound}, {idDisabled, http.StatusNotFound}, {id2, http.StatusOK}, {idOther, http.StatusOK}} {
		rec := performRequest(engine, http.MethodGet, fmt.Sprintf("/api/v1/envs/%d", tc.id), scoped)
		if rec.Code != tc.want {
			t.Fatalf("GET /envs/%d 应 %d，实际 %d：%s", tc.id, tc.want, rec.Code, rec.Body.String())
		}
	}

	// export-all
	exportAll := decodeJSONMap(t, performRequest(engine, http.MethodGet, "/api/v1/envs/export-all", scoped))
	items, _ := exportAll["data"].([]interface{})
	values := make([]string, 0, len(items))
	for _, raw := range items {
		item := raw.(map[string]interface{})
		values = append(values, fmt.Sprintf("%v=%v", item["name"], item["value"]))
	}
	sort.Strings(values)
	if strings.Join(values, ",") != "CK=a2,OTHER=x1" {
		t.Fatalf("export-all 过滤不对：%v", values)
	}

	// export（启用的按名字取值）
	exported := decodeJSONMap(t, performRequest(engine, http.MethodGet, "/api/v1/envs/export", scoped))
	data, _ := exported["data"].(map[string]interface{})
	if data["CK"] != "a2" || data["OTHER"] != "x1" {
		t.Fatalf("export 过滤不对：%v", data)
	}

	// export-files（按名字合并后生成脚本）
	filesRec := performJSONRequest(engine, http.MethodPost, "/api/v1/envs/export-files", `{"format":"shell"}`, scoped, "")
	shell := fmt.Sprint(decodeJSONMap(t, filesRec)["data"])
	if !strings.Contains(shell, "a2") || strings.Contains(shell, "a1") || strings.Contains(shell, "a3") || !strings.Contains(shell, "x1") {
		t.Fatalf("export-files 过滤不对：%s", shell)
	}

	// 一行拼多个账号的：分到 a5 就整行可见，值不裁剪
	multi := derive("a5")
	multiRec := performRequest(engine, http.MethodGet, fmt.Sprintf("/api/v1/envs/%d", idMulti), multi)
	if multiRec.Code != http.StatusOK {
		t.Fatalf("分到 a5 时 a4&a5 那一行应可见，实际 %d：%s", multiRec.Code, multiRec.Body.String())
	}
	if row, _ := decodeJSONMap(t, multiRec)["data"].(map[string]interface{}); row["value"] != "a4&a5" {
		t.Fatalf("一行拼多个账号的应整行原样返回，实际 %v", row)
	}
	if got, total := list(multi, "?names=CK&all=1"); got != key("CK", idMulti) || total != 1 {
		t.Fatalf("分到 a5 时 CK 只应剩 a4&a5 那一行：%s total=%v", got, total)
	}
}

// #187：带拆分范围的派生脚本令牌按 id 改动单行（PUT /:id 含空 body 回显、DELETE /:id、enable、disable、move-top、cancel-top）时，
// 范围外的行与不存在同样回 404 且库里不动；范围内的行、其它变量名、没有拆分范围的令牌行为不变。
func TestEnvWriteByIDEndpointsHonorAccountScopedScriptToken(t *testing.T) {
	testutil.SetupTestEnv(t)
	engine := newProtectedRouter()

	createEnv := func(name, value string, enabled bool, position float64) uint {
		t.Helper()
		row := model.EnvVar{Name: name, Value: value, Enabled: true, Position: position}
		if err := database.DB.Create(&row).Error; err != nil {
			t.Fatalf("create env: %v", err)
		}
		if !enabled {
			database.DB.Model(&row).Update("enabled", false)
		}
		return row.ID
	}
	id1 := createEnv("CK", "a1", true, 1000)
	id2 := createEnv("CK", "a2", true, 2000)
	id3 := createEnv("CK", "a3", false, 3000) // 禁用的范围外行：用来确认 enable 没有偷偷生效
	idOther := createEnv("OTHER", "x1", true, 4000)

	parent, err := middleware.GenerateTemporaryAccessTokenInfo(middleware.ScriptTokenUsername, "operator", time.Hour)
	if err != nil {
		t.Fatalf("sign parent: %v", err)
	}
	env := map[string]string{"DAIDAI_TOKEN": parent.Token, "DAIDAI_NOTIFY_TOKEN": parent.Token}
	if info, err := service.IssueAccountScopedScriptToken(env, "CK", []string{"a2"}); err != nil || info == nil {
		t.Fatalf("issue derived token: %v / %v", info, err)
	}
	scoped := map[string]string{"Authorization": "Bearer " + env["DAIDAI_TOKEN"]}
	parentHeaders := map[string]string{"Authorization": "Bearer " + parent.Token}

	// snapshot 取一行的关键字段；行不存在时返回 "missing"
	snapshot := func(id uint) string {
		t.Helper()
		var row model.EnvVar
		if err := database.DB.First(&row, id).Error; err != nil {
			return "missing"
		}
		return fmt.Sprintf("%s|%s|%s|%v|%v|%v", row.Name, row.Value, row.Remarks, row.Enabled, row.SortOrder, row.Position)
	}
	type call struct{ method, path, body string }
	callsFor := func(id uint) []call {
		return []call{
			{http.MethodPut, fmt.Sprintf("/api/v1/envs/%d", id), `{"value":"hacked","remarks":"hacked","enabled":true}`},
			{http.MethodPut, fmt.Sprintf("/api/v1/envs/%d", id), `{}`}, // 空 body 会原样回显整行
			{http.MethodPut, fmt.Sprintf("/api/v1/envs/%d/enable", id), ``},
			{http.MethodPut, fmt.Sprintf("/api/v1/envs/%d/disable", id), ``},
			{http.MethodPut, fmt.Sprintf("/api/v1/envs/%d/move-top", id), ``},
			{http.MethodPut, fmt.Sprintf("/api/v1/envs/%d/cancel-top", id), ``},
			{http.MethodDelete, fmt.Sprintf("/api/v1/envs/%d", id), ``},
		}
	}
	do := func(headers map[string]string, c call) (int, string) {
		t.Helper()
		rec := performJSONRequest(engine, c.method, c.path, c.body, headers, "")
		return rec.Code, rec.Body.String()
	}

	// 1. 范围外的行：每个接口都 404，响应里不带它的值，库里一点没动
	for _, id := range []uint{id1, id3} {
		before := snapshot(id)
		for _, c := range callsFor(id) {
			code, body := do(scoped, c)
			if code != http.StatusNotFound || strings.Contains(body, "a1") || strings.Contains(body, "a3") {
				t.Fatalf("%s %s 范围外的行应 404 且不回显，实际 %d：%s", c.method, c.path, code, body)
			}
		}
		if after := snapshot(id); after != before {
			t.Fatalf("范围外的行 %d 不应被改动：%s → %s", id, before, after)
		}
	}
	// 不存在的 id 对派生令牌同样 404（不然能借 200 / 404 的差别探出范围外的行在不在）
	if code, body := do(scoped, call{http.MethodDelete, "/api/v1/envs/999999", ``}); code != http.StatusNotFound {
		t.Fatalf("派生令牌删除不存在的 id 应 404，实际 %d：%s", code, body)
	}

	// 2. 范围内的行照常成功
	expectOK := func(headers map[string]string, c call) map[string]interface{} {
		t.Helper()
		rec := performJSONRequest(engine, c.method, c.path, c.body, headers, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s 应 200，实际 %d：%s", c.method, c.path, rec.Code, rec.Body.String())
		}
		return decodeJSONMap(t, rec)
	}
	path2 := fmt.Sprintf("/api/v1/envs/%d", id2)
	expectOK(scoped, call{http.MethodPut, path2, `{"remarks":"范围内"}`})
	if row, _ := expectOK(scoped, call{http.MethodPut, path2, `{}`})["data"].(map[string]interface{}); row["value"] != "a2" || row["remarks"] != "范围内" {
		t.Fatalf("范围内的行空 body 应原样回显，实际 %v", row)
	}
	expectOK(scoped, call{http.MethodPut, path2 + "/disable", ``})
	if snapshot(id2) != "CK|a2|范围内|false|0|2000" {
		t.Fatalf("范围内的行应已禁用：%s", snapshot(id2))
	}
	expectOK(scoped, call{http.MethodPut, path2 + "/enable", ``})
	expectOK(scoped, call{http.MethodPut, path2 + "/move-top", ``})
	// 置顶后 sort_order=1（position 会挪到置顶区末尾，具体值不关心）
	if !strings.HasPrefix(snapshot(id2), "CK|a2|范围内|true|1|") {
		t.Fatalf("范围内的行应已置顶：%s", snapshot(id2))
	}
	expectOK(scoped, call{http.MethodPut, path2 + "/cancel-top", ``})
	expectOK(scoped, call{http.MethodDelete, path2, ``})
	if snapshot(id2) != "missing" {
		t.Fatal("范围内的行应已删除")
	}
	// 其它变量名不受拆分范围影响
	expectOK(scoped, call{http.MethodPut, fmt.Sprintf("/api/v1/envs/%d/disable", idOther), ``})
	if snapshot(idOther) != "OTHER|x1||false|0|4000" {
		t.Fatalf("其它变量名应照常可改：%s", snapshot(idOther))
	}

	// 3. 没有拆分范围的令牌（本次运行的令牌）：同样那几行照常可改，删除不存在的 id 照旧回 200
	path1 := fmt.Sprintf("/api/v1/envs/%d", id1)
	expectOK(parentHeaders, call{http.MethodPut, path1, `{"remarks":"父令牌"}`})
	expectOK(parentHeaders, call{http.MethodPut, path1, `{}`})
	expectOK(parentHeaders, call{http.MethodPut, path1 + "/disable", ``})
	expectOK(parentHeaders, call{http.MethodPut, path1 + "/enable", ``})
	expectOK(parentHeaders, call{http.MethodPut, path1 + "/move-top", ``})
	expectOK(parentHeaders, call{http.MethodPut, path1 + "/cancel-top", ``})
	expectOK(parentHeaders, call{http.MethodPut, fmt.Sprintf("/api/v1/envs/%d/enable", id3), ``})
	if !strings.HasPrefix(snapshot(id1), "CK|a1|父令牌|true|0|") || !strings.HasPrefix(snapshot(id3), "CK|a3||true|") {
		t.Fatalf("没有拆分范围的令牌应照常改动：%s / %s", snapshot(id1), snapshot(id3))
	}
	expectOK(parentHeaders, call{http.MethodDelete, path1, ``})
	expectOK(parentHeaders, call{http.MethodDelete, "/api/v1/envs/999999", ``})
	if snapshot(id1) != "missing" {
		t.Fatal("没有拆分范围的令牌应能删除")
	}
}
