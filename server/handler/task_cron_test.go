package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// postCronParse 直接调 CronParse，返回解析后的响应体
func postCronParse(t *testing.T, body string) map[string]interface{} {
	t.Helper()

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/tasks/cron/parse", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	NewTaskHandler().CronParse(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("响应不是合法 JSON：%v，原文 %s", err, rec.Body.String())
	}
	return payload
}

func cronNextRunCount(t *testing.T, payload map[string]interface{}) int {
	t.Helper()
	times, ok := payload["next_run_times"].([]interface{})
	if !ok {
		t.Fatalf("next_run_times 应为数组，实际 %#v", payload["next_run_times"])
	}
	return len(times)
}

// #197：不传 count 时保持老行为，固定返回 5 个（APP 和老前端依赖这一点）
func TestCronParseDefaultsToFiveTimes(t *testing.T) {
	payload := postCronParse(t, `{"expression":"0 */5 * * * *"}`)
	if payload["is_valid"] != true {
		t.Fatalf("表达式应合法，实际 %#v", payload)
	}
	if n := cronNextRunCount(t, payload); n != 5 {
		t.Fatalf("默认应返回 5 个执行时间，实际 %d", n)
	}

	// count ≤0 也按默认 5 个
	payload = postCronParse(t, `{"expression":"0 */5 * * * *","count":0}`)
	if n := cronNextRunCount(t, payload); n != 5 {
		t.Fatalf("count=0 应按默认 5 个，实际 %d", n)
	}
	payload = postCronParse(t, `{"expression":"0 */5 * * * *","count":-3}`)
	if n := cronNextRunCount(t, payload); n != 5 {
		t.Fatalf("count<0 应按默认 5 个，实际 %d", n)
	}
}

// #197：传 count 时按需返回，超过 100 截断到 100
func TestCronParseHonorsCountWithCap(t *testing.T) {
	payload := postCronParse(t, `{"expression":"0 */5 * * * *","count":20}`)
	if n := cronNextRunCount(t, payload); n != 20 {
		t.Fatalf("count=20 应返回 20 个，实际 %d", n)
	}

	payload = postCronParse(t, `{"expression":"*/5 * * * *","count":1000}`)
	if n := cronNextRunCount(t, payload); n != 100 {
		t.Fatalf("count=1000 应截断到 100 个，实际 %d", n)
	}
}

// 低频表达式凑不满也不报错；不依赖「一定凑满 N 个」，只要求合法且不超过请求数
func TestCronParseRareExpressionDoesNotExceedCount(t *testing.T) {
	payload := postCronParse(t, `{"expression":"0 0 29 2 *","count":10}`)
	if payload["is_valid"] != true {
		t.Fatalf("表达式应合法，实际 %#v", payload)
	}
	if n := cronNextRunCount(t, payload); n > 10 {
		t.Fatalf("返回条数不应超过请求数 10，实际 %d", n)
	}
}

// 非法表达式照旧返回 is_valid=false，带 count 也一样
func TestCronParseInvalidExpressionIgnoresCount(t *testing.T) {
	payload := postCronParse(t, `{"expression":"not a cron","count":20}`)
	if payload["is_valid"] != false {
		t.Fatalf("非法表达式应返回 is_valid=false，实际 %#v", payload)
	}
	if _, ok := payload["next_run_times"]; ok {
		t.Fatalf("非法表达式不应返回 next_run_times，实际 %#v", payload)
	}
}
