package handler_test

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"daidai-panel/database"
	"daidai-panel/model"
	"daidai-panel/testutil"
)

// issue #196：/logs 全部日志页勾选批量下载。
// 两种内容来源都要进包：短日志压缩后存在 task_logs.content 里（没有磁盘文件），
// 长日志落在日志目录的 .log 文件里。zip 里每条一个文件，名字 <开始时间>_<任务名>_#<日志ID>.log。
func TestLogBatchArchiveZipPacksDBAndDiskLogs(t *testing.T) {
	testutil.SetupTestEnv(t)

	engine := newProtectedRouter()
	user := testutil.MustCreateUser(t, "batch-archive-viewer", "viewer")
	token := testutil.MustCreateAccessToken(t, user.Username, user.Role)

	task := mustCreateRawLogTask(t, "京东签到/任务")

	dbStarted := time.Date(2026, 12, 11, 3, 10, 53, 0, time.Local)
	dbLog := mustCreateBatchTaskLog(t, task.ID, dbStarted, "数据库里的短日志\n", nil)

	diskStarted := time.Date(2026, 12, 11, 4, 0, 0, 0, time.Local)
	relPath := fmt.Sprintf("task_%d_京东签到_任务/2026-12-11-04-00-00-000.log", task.ID)
	writeRawLogFile(t, relPath, rawLogFixture)
	diskLog := mustCreateBatchTaskLog(t, task.ID, diskStarted, "", &relPath)

	idsRaw := fmt.Sprintf("%d,%d", diskLog.ID, dbLog.ID)
	payload := requestRawTicket(t, engine, token, "/api/v1/logs/archive-ticket?ids="+url.QueryEscape(idsRaw))

	if got := payload["file_count"]; got != float64(2) {
		t.Fatalf("expected file_count 2, got %#v", got)
	}
	if got, want := payload["size"], float64(len("数据库里的短日志\n")+len(rawLogFixture)); got != want {
		t.Fatalf("expected size %v (uncompressed total), got %#v", want, got)
	}
	filename, _ := payload["filename"].(string)
	if !strings.HasPrefix(filename, "执行日志-") || !strings.HasSuffix(filename, ".zip") {
		t.Fatalf("unexpected archive filename: %q", filename)
	}
	downloadURL, _ := payload["url"].(string)
	if !strings.HasPrefix(downloadURL, "/api/v1/logs/archive?") {
		t.Fatalf("unexpected download url: %q", downloadURL)
	}
	// format 没传时下载 URL 也不带，ids 原样带回。
	parsed, err := url.Parse(downloadURL)
	if err != nil {
		t.Fatalf("parse download url: %v", err)
	}
	if got := parsed.Query().Get("ids"); got != idsRaw {
		t.Fatalf("expected download url to carry ids %q verbatim, got %q", idsRaw, got)
	}
	if parsed.Query().Has("format") {
		t.Fatalf("download url must not invent a format param, got %q", downloadURL)
	}

	// 走浏览器原生下载：只有 URL 上的票据，没有 Authorization 头。
	rec := performRequest(engine, http.MethodGet, downloadURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/zip" {
		t.Fatalf("expected application/zip, got %q", got)
	}
	assertAttachmentDisposition(t, rec.Header().Get("Content-Disposition"))

	body := rec.Body.Bytes()
	reader, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("read back the archive: %v", err)
	}
	// 按开始时间升序：数据库那条（03:10）在前，磁盘那条（04:00）在后。
	wantNames := []string{
		fmt.Sprintf("20261211-031053_京东签到_任务_#%d.log", dbLog.ID),
		fmt.Sprintf("20261211-040000_京东签到_任务_#%d.log", diskLog.ID),
	}
	wantContents := []string{"数据库里的短日志\n", rawLogFixture}
	if len(reader.File) != len(wantNames) {
		t.Fatalf("expected %d entries, got %d", len(wantNames), len(reader.File))
	}
	for i, entry := range reader.File {
		if entry.Name != wantNames[i] {
			t.Fatalf("entry %d: expected name %q, got %q", i, wantNames[i], entry.Name)
		}
		rc, err := entry.Open()
		if err != nil {
			t.Fatalf("open zip entry %q: %v", entry.Name, err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %q: %v", entry.Name, err)
		}
		if !bytes.Equal(got, []byte(wantContents[i])) {
			t.Fatalf("zip entry %q content mismatch, got %q", entry.Name, string(got))
		}
	}
}

// text 格式：合并成一个 .txt，按开始时间顺序，每条前一行标题，条目之间空一行。
func TestLogBatchArchiveTextMergesInTimeOrderWithHeaders(t *testing.T) {
	testutil.SetupTestEnv(t)

	engine := newProtectedRouter()
	user := testutil.MustCreateUser(t, "batch-text-viewer", "viewer")
	token := testutil.MustCreateAccessToken(t, user.Username, user.Role)

	task := mustCreateRawLogTask(t, "签到任务")

	// 先建的那条开始时间更晚：合并顺序必须看 started_at，而不是 id。
	later := mustCreateBatchTaskLog(t, task.ID, time.Date(2026, 12, 11, 5, 0, 0, 0, time.Local), "第二次运行\n", nil)
	relPath := fmt.Sprintf("task_%d/2026-12-11-03-10-53-000.log", task.ID)
	// 正文不以换行结尾：合并时要补一个换行，下一条的空行和标题不能接在它末尾。
	writeRawLogFile(t, relPath, "第一次运行没有换行")
	earlier := mustCreateBatchTaskLog(t, task.ID, time.Date(2026, 12, 11, 3, 10, 53, 0, time.Local), "", &relPath)

	failed := model.LogStatusFailed
	if err := database.DB.Model(&model.TaskLog{}).Where("id = ?", later.ID).Updates(map[string]interface{}{"status": failed, "duration": nil}).Error; err != nil {
		t.Fatalf("update log status: %v", err)
	}

	payload := requestRawTicket(t, engine, token,
		fmt.Sprintf("/api/v1/logs/archive-ticket?ids=%d,%d&format=text", later.ID, earlier.ID))
	filename, _ := payload["filename"].(string)
	if !strings.HasPrefix(filename, "执行日志-") || !strings.HasSuffix(filename, ".txt") {
		t.Fatalf("unexpected text filename: %q", filename)
	}

	downloadURL, _ := payload["url"].(string)
	rec := performRequest(engine, http.MethodGet, downloadURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("expected text/plain utf-8, got %q", got)
	}
	assertAttachmentDisposition(t, rec.Header().Get("Content-Disposition"))

	want := fmt.Sprintf("===== 签到任务（任务 #%d）· 日志 #%d · 开始 2026-12-11 03:10:53 · 成功 · 耗时 12.3 秒 =====\n", task.ID, earlier.ID) +
		"第一次运行没有换行\n" +
		"\n" +
		fmt.Sprintf("===== 签到任务（任务 #%d）· 日志 #%d · 开始 2026-12-11 05:00:00 · 失败 =====\n", task.ID, later.ID) +
		"第二次运行\n"
	if got := rec.Body.String(); got != want {
		t.Fatalf("merged text mismatch\nwant:\n%q\ngot:\n%q", want, got)
	}
}

// 票据绑定原样的 ids / format：改掉任何一个都换不到同一张票，一律 401。
func TestLogBatchArchiveTicketIsBoundToIDsAndFormat(t *testing.T) {
	testutil.SetupTestEnv(t)

	engine := newProtectedRouter()
	user := testutil.MustCreateUser(t, "batch-ticket-viewer", "viewer")
	token := testutil.MustCreateAccessToken(t, user.Username, user.Role)

	task := mustCreateRawLogTask(t, "签到任务")
	first := mustCreateBatchTaskLog(t, task.ID, time.Now(), "一\n", nil)
	second := mustCreateBatchTaskLog(t, task.ID, time.Now(), "二\n", nil)

	payload := requestRawTicket(t, engine, token, fmt.Sprintf("/api/v1/logs/archive-ticket?ids=%d", first.ID))
	downloadURL, _ := payload["url"].(string)
	parsed, err := url.Parse(downloadURL)
	if err != nil {
		t.Fatalf("parse download url: %v", err)
	}
	ticket := parsed.Query().Get("ticket")

	tampered := []string{
		fmt.Sprintf("/api/v1/logs/archive?ids=%d,%d&ticket=%s", first.ID, second.ID, url.QueryEscape(ticket)),
		fmt.Sprintf("/api/v1/logs/archive?ids=%d&ticket=%s", second.ID, url.QueryEscape(ticket)),
		fmt.Sprintf("/api/v1/logs/archive?ids=%d&format=text&ticket=%s", first.ID, url.QueryEscape(ticket)),
		fmt.Sprintf("/api/v1/logs/archive?ids=%d", first.ID),
	}
	for _, path := range tampered {
		rec := performRequest(engine, http.MethodGet, path, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for %s, got %d, body=%s", path, rec.Code, rec.Body.String())
		}
	}

	// 原样的 URL 仍然能下。
	rec := performRequest(engine, http.MethodGet, downloadURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected the untouched url to work, got %d, body=%s", rec.Code, rec.Body.String())
	}
}

// 参数校验：ids 空 / 非法 / 超量、format 非法都是 400；全都没有内容是 404。
func TestLogBatchArchiveTicketRejectsBadRequests(t *testing.T) {
	testutil.SetupTestEnv(t)

	engine := newProtectedRouter()
	user := testutil.MustCreateUser(t, "batch-bad-viewer", "viewer")
	token := testutil.MustCreateAccessToken(t, user.Username, user.Role)
	auth := map[string]string{"Authorization": "Bearer " + token}

	task := mustCreateRawLogTask(t, "签到任务")
	okLog := mustCreateBatchTaskLog(t, task.ID, time.Now(), "有内容\n", nil)

	tooMany := make([]string, 0, 201)
	for i := 1; i <= 201; i++ {
		tooMany = append(tooMany, fmt.Sprintf("%d", i))
	}

	badRequests := map[string]string{
		"/api/v1/logs/archive-ticket":                                          "请选择要下载的日志",
		"/api/v1/logs/archive-ticket?ids=":                                     "请选择要下载的日志",
		"/api/v1/logs/archive-ticket?ids=" + url.QueryEscape(" , ,"):           "请选择要下载的日志",
		"/api/v1/logs/archive-ticket?ids=1,abc":                                "请选择要下载的日志",
		"/api/v1/logs/archive-ticket?ids=" + strings.Join(tooMany, ","):        "一次最多下载 200 条日志",
		fmt.Sprintf("/api/v1/logs/archive-ticket?ids=%d&format=pdf", okLog.ID): "zip 或 text",
	}
	for path, wantMessage := range badRequests {
		rec := performRequest(engine, http.MethodGet, path, auth)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d, body=%s", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), wantMessage) {
			t.Fatalf("expected %s to explain %q, got %s", path, wantMessage, rec.Body.String())
		}
	}

	// 重复的 id 去重后只算一条：200 个不同 id 加一个重复的不算超量。
	dup := append(append([]string{}, tooMany[:200]...), "1")
	rec := performRequest(engine, http.MethodGet, "/api/v1/logs/archive-ticket?ids="+strings.Join(dup, ","), auth)
	if rec.Code == http.StatusBadRequest {
		t.Fatalf("duplicated ids must be counted once, got 400: %s", rec.Body.String())
	}

	// 没有内容的记录：Content 为空、LogPath 为空，或者 LogPath 指向的文件已经不在了。
	emptyLog := mustCreateBatchTaskLog(t, task.ID, time.Now(), "", nil)
	missingPath := fmt.Sprintf("task_%d/gone.log", task.ID)
	missingLog := mustCreateBatchTaskLog(t, task.ID, time.Now(), "", &missingPath)
	rec = performRequest(engine, http.MethodGet,
		fmt.Sprintf("/api/v1/logs/archive-ticket?ids=%d,%d,999999", emptyLog.ID, missingLog.ID), auth)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when none of the logs has content, got %d, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "所选日志都没有可下载的内容") {
		t.Fatalf("unexpected 404 message: %s", rec.Body.String())
	}

	// 混着几条没内容的也照样能下，没内容的那几条直接跳过。
	payload := requestRawTicket(t, engine, token,
		fmt.Sprintf("/api/v1/logs/archive-ticket?ids=%d,%d,%d", emptyLog.ID, okLog.ID, missingLog.ID))
	if got := payload["file_count"]; got != float64(1) {
		t.Fatalf("expected only the log with content to be counted, got %#v", got)
	}
}

// 签票之后、下载之前磁盘文件被清理掉：下载端重跑收集，这条直接跳过，剩下的照常下。
func TestLogBatchArchiveDownloadRecollectsAfterCleanup(t *testing.T) {
	testutil.SetupTestEnv(t)

	engine := newProtectedRouter()
	user := testutil.MustCreateUser(t, "batch-clean-viewer", "viewer")
	token := testutil.MustCreateAccessToken(t, user.Username, user.Role)

	task := mustCreateRawLogTask(t, "签到任务")
	relPath := fmt.Sprintf("task_%d/2026-12-11-03-10-53-000.log", task.ID)
	fullPath := writeRawLogFile(t, relPath, rawLogFixture)
	diskLog := mustCreateBatchTaskLog(t, task.ID, time.Now().Add(-time.Minute), "", &relPath)
	dbLog := mustCreateBatchTaskLog(t, task.ID, time.Now(), "留下来的那条\n", nil)

	payload := requestRawTicket(t, engine, token,
		fmt.Sprintf("/api/v1/logs/archive-ticket?ids=%d,%d", diskLog.ID, dbLog.ID))
	if got := payload["file_count"]; got != float64(2) {
		t.Fatalf("expected file_count 2 before cleanup, got %#v", got)
	}

	if err := os.Remove(fullPath); err != nil {
		t.Fatalf("remove log file: %v", err)
	}

	downloadURL, _ := payload["url"].(string)
	rec := performRequest(engine, http.MethodGet, downloadURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.Bytes()
	reader, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("read back the archive: %v", err)
	}
	if len(reader.File) != 1 || !strings.HasSuffix(reader.File[0].Name, fmt.Sprintf("_#%d.log", dbLog.ID)) {
		names := make([]string, 0, len(reader.File))
		for _, f := range reader.File {
			names = append(names, f.Name)
		}
		t.Fatalf("expected only the surviving log in the archive, got %v", names)
	}
}

// mustCreateBatchTaskLog 建一条执行记录：content 非空时按面板的存法（zlib + base64）写进 task_logs.content。
func mustCreateBatchTaskLog(t *testing.T, taskID uint, startedAt time.Time, content string, relPath *string) *model.TaskLog {
	t.Helper()

	encoded := ""
	if content != "" {
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("compress log content: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("compress log content: %v", err)
		}
		encoded = base64.StdEncoding.EncodeToString(buf.Bytes())
	}

	status := model.LogStatusSuccess
	duration := 12.3
	taskLog := &model.TaskLog{
		TaskID:    taskID,
		Content:   encoded,
		Status:    &status,
		Duration:  &duration,
		LogPath:   relPath,
		StartedAt: startedAt,
	}
	if err := database.DB.Create(taskLog).Error; err != nil {
		t.Fatalf("create task log: %v", err)
	}
	return taskLog
}
