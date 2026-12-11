package handler

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"daidai-panel/database"
	"daidai-panel/model"
	"daidai-panel/pkg/response"
	"daidai-panel/service"

	"github.com/gin-gonic/gin"
)

// 「执行日志批量下载」（issue #196）= 在 /logs 全部日志页勾选若干条执行记录，一次下载下来。
// 用户的原话是「准备一起发给 AI 分析」，所以除了 zip（每条一个文件）之外，
// 还提供 text 格式：把所有勾选的日志按时间顺序合并成一个 .txt，每条前面一行标题。
//
// 鉴权照抄同目录 log_raw_download.go / log_archive_download.go 的两步换票，不发明新范式：
//  1. `GET /logs/archive-ticket?ids=1,2,3&format=zip|text` 走 JWTAuth + RequireRole("viewer")，签一张短期票据；
//  2. `GET /logs/archive?ids=...&format=...&ticket=...` 只认票据（浏览器原生下载带不了 Authorization 头）。
//
// 路径必须是 `archive-ticket` → `archive`：issueRawLogTicket 靠去掉 `-ticket` 推导下载地址。
const (
	// 一次最多下载多少条。前端每页最多 100 条，这里给到 200 留出余量，
	// 同时挡住有人手搓一个几万个 id 的请求把数据库和磁盘一起拖慢。
	maxBatchLogArchiveIDs = 200

	batchLogArchiveFormatZip  = "zip"
	batchLogArchiveFormatText = "text"
)

// batchLogEntry 是一条待下载的执行日志：要么内容存在数据库里（已解压到 content），
// 要么是一个已经通过路径校验的磁盘文件（absPath）。
type batchLogEntry struct {
	taskLog model.TaskLog
	// inMemory 为 true 时用 content，否则用 absPath。
	inMemory bool
	content  string
	absPath  string
	size     int64
}

// ---------------------------------------------------------------------------
// 签票：GET /logs/archive-ticket
// ---------------------------------------------------------------------------

// BatchArchiveTicket 为勾选的若干条执行日志签发批量下载票据。
func (h *LogHandler) BatchArchiveTicket(c *gin.Context) {
	idsRaw, formatRaw := c.Query("ids"), c.Query("format")

	entries, totalBytes, format, ok := resolveBatchLogArchive(c, idsRaw, formatRaw)
	if !ok {
		return
	}

	// 下载 URL 必须原样带回 ids / format，否则下载端算出的资源标识对不上、验签必失败。
	extra := url.Values{}
	extra.Set("ids", idsRaw)
	if formatRaw != "" {
		extra.Set("format", formatRaw)
	}

	target := &rawLogTarget{
		downloadName: batchLogArchiveDownloadName(format),
		// 与任务打包下载同口径：size 是未压缩总字节（text 格式不含每条的标题行），只用于体积提示。
		size: totalBytes,
	}
	issueRawLogTicket(c, batchLogArchiveResource(idsRaw, formatRaw), target, extra, gin.H{
		"file_count": len(entries),
	})
}

// ---------------------------------------------------------------------------
// 下载：GET /logs/archive
// ---------------------------------------------------------------------------

// DownloadBatchArchive 把勾选的执行日志打成 zip 或合并成一个文本文件吐给浏览器。
// 只接受 BatchArchiveTicket 签发的票据，没有票据一律 401。
func (h *LogHandler) DownloadBatchArchive(c *gin.Context) {
	idsRaw, formatRaw := c.Query("ids"), c.Query("format")

	// 先验票再查库：资源标识里带的是请求里原样的 ids / format，
	// 改动其中任何一个都换不到同一张票，「顺手多下几条」的尝试在这里就被挡掉，
	// 也避免未授权调用方靠 404 / 400 的差异探测日志是否存在。
	if !verifyRawLogTicket(c, batchLogArchiveResource(idsRaw, formatRaw)) {
		return
	}

	// 票据 120 秒内可以重放，这期间日志可能被删、被清理，
	// 所以收集 + 上限校验要完整重跑一遍，不能沿用签票时的结果。
	entries, _, format, ok := resolveBatchLogArchive(c, idsRaw, formatRaw)
	if !ok {
		return
	}

	downloadName := batchLogArchiveDownloadName(format)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", attachmentContentDisposition(downloadName))

	if format == batchLogArchiveFormatText {
		c.Header("Content-Type", "text/plain; charset=utf-8")
		c.Status(http.StatusOK)

		for i, entry := range entries {
			// 条目之间空一行；标题行单独一行，方便 AI 和人一眼分清每条从哪开始。
			if i > 0 {
				if _, err := io.WriteString(c.Writer, "\n"); err != nil {
					return
				}
			}
			if _, err := io.WriteString(c.Writer, batchLogTextHeader(&entry.taskLog)+"\n"); err != nil {
				return
			}

			// 记下正文最后一个字节，正文没以换行结尾时补一个，保证下一条的空行和标题不会接在正文末尾。
			body := &lastByteWriter{w: c.Writer}
			if entry.inMemory {
				_, err := io.WriteString(body, entry.content)
				if err != nil {
					return
				}
			} else {
				file, err := os.Open(entry.absPath)
				if err != nil {
					// 收集列表到真正打开之间有真实窗口，日志清理随时可能删掉它：
					// 这条正文写一行说明继续，而不是让整份文本失败。
					placeholder := "（日志文件已被清理）\n"
					if !errors.Is(err, fs.ErrNotExist) {
						// 读不了但文件还在（权限之类），同样不让整份文本失败，只在这条里说明；
						// 说明要写成「读取失败」，不能说成「已被清理」误导用户以为文件没了。
						log.Printf("合并执行日志 #%d 时读取文件失败: %v", entry.taskLog.ID, err)
						placeholder = "（日志文件读取失败）\n"
					}
					if _, err := io.WriteString(body, placeholder); err != nil {
						return
					}
				} else {
					// io.Copy 走 32KB 缓冲，不会把整个文件读进内存。
					_, err = io.Copy(body, file)
					file.Close()
					if err != nil {
						// 响应头早就发出去了，改不了状态码，只能留日志；文本截断用户打开就能看出来。
						log.Printf("合并执行日志 #%d 时写出失败，中止本次下载: %v", entry.taskLog.ID, err)
						return
					}
				}
			}
			if body.n > 0 && body.last != '\n' {
				if _, err := io.WriteString(c.Writer, "\n"); err != nil {
					return
				}
			}
		}
		return
	}

	c.Header("Content-Type", "application/zip")
	// 刻意不设 Accept-Ranges：理由同 DownloadLogArchive（边压边发，算不出长度也没法定位偏移）。
	c.Status(http.StatusOK)

	zw := zip.NewWriter(c.Writer)
	skipped := 0
	for _, entry := range entries {
		name := batchLogArchiveEntryName(&entry.taskLog)

		var err error
		if entry.inMemory {
			// 数据库里的短日志没有磁盘文件，直接从内存写进 zip。
			var writer io.Writer
			writer, err = zw.CreateHeader(&zip.FileHeader{
				Name:     name,
				Method:   zip.Deflate,
				Modified: entry.taskLog.StartedAt,
			})
			if err == nil {
				_, err = io.WriteString(writer, entry.content)
			}
		} else {
			// 磁盘文件复用任务打包下载那份 writeArchiveEntry，
			// 「打开前就不在了 → errArchiveEntryMissing」的区分也一并沿用。
			err = writeArchiveEntry(zw, archiveEntry{
				relPath: name,
				absPath: entry.absPath,
				modTime: entry.taskLog.StartedAt,
			})
		}
		if err == nil {
			continue
		}

		// 情况一：文件在被打开之前就已经不在了 —— 良性竞态，跳过它继续打包后面的（此时 zip 里还没写这条的任何字节）。
		if errors.Is(err, errArchiveEntryMissing) {
			skipped++
			log.Printf("批量打包执行日志时跳过已被清理的日志 #%d", entry.taskLog.ID)
			continue
		}

		// 情况二：写到一半出错 —— 包已经写坏了，【不写中央目录】直接 return，
		// 让客户端拿到一个打不开的 zip，而不是一个结构完好却静默少文件的 zip。
		// 详细理由见 DownloadLogArchive 同一处的注释。
		log.Printf("批量打包执行日志 #%d 失败，中止本次打包（刻意不写中央目录，避免客户端拿到一个静默残缺的 zip）: %v",
			entry.taskLog.ID, err)
		return
	}

	if skipped > 0 {
		log.Printf("批量打包执行日志时共跳过 %d 条已被清理的日志", skipped)
	}

	if err := zw.Close(); err != nil {
		log.Printf("关闭执行日志批量压缩包失败: %v", err)
	}
}

// lastByteWriter 透传写入，同时记下写了多少字节、最后一个字节是什么。
type lastByteWriter struct {
	w    io.Writer
	n    int64
	last byte
}

func (l *lastByteWriter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if n > 0 {
		l.n += int64(n)
		l.last = p[n-1]
	}
	return n, err
}

// ---------------------------------------------------------------------------
// 资源标识
// ---------------------------------------------------------------------------

// batchLogArchiveResource 与其它下载票据同口径：用请求里【原样】的 ids / format，
// 这样下载接口可以在查库之前先验签。
func batchLogArchiveResource(idsRaw, formatRaw string) string {
	return fmt.Sprintf("task-log-batch:%s:%s", formatRaw, idsRaw)
}

// ---------------------------------------------------------------------------
// 参数解析 + 收集 + 校验（必须在写第一个字节之前全部做完）
// ---------------------------------------------------------------------------

// resolveBatchLogArchive 解析参数、收集待下载日志并做上限校验。
// 返回 false 时响应已经写好，调用方直接 return 即可。
func resolveBatchLogArchive(c *gin.Context, idsRaw, formatRaw string) ([]batchLogEntry, int64, string, bool) {
	format := strings.TrimSpace(formatRaw)
	if format == "" {
		format = batchLogArchiveFormatZip
	}
	if format != batchLogArchiveFormatZip && format != batchLogArchiveFormatText {
		response.BadRequest(c, "不支持的下载格式，只能是 zip 或 text")
		return nil, 0, "", false
	}

	// ids：逗号分隔、去空白、去重；任何一段不是正整数都当作非法，不悄悄丢掉。
	ids := make([]uint, 0)
	seen := make(map[uint]bool)
	for _, part := range strings.Split(idsRaw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseUint(part, 10, 32)
		if err != nil || id == 0 {
			response.BadRequest(c, "请选择要下载的日志")
			return nil, 0, "", false
		}
		if seen[uint(id)] {
			continue
		}
		seen[uint(id)] = true
		ids = append(ids, uint(id))
	}
	if len(ids) == 0 {
		response.BadRequest(c, "请选择要下载的日志")
		return nil, 0, "", false
	}
	if len(ids) > maxBatchLogArchiveIDs {
		response.BadRequest(c, fmt.Sprintf("一次最多下载 %d 条日志", maxBatchLogArchiveIDs))
		return nil, 0, "", false
	}

	// 按开始时间、ID 升序：给 AI 看的合并文本必须按时间顺序，zip 里的顺序也跟着一致。
	var taskLogs []model.TaskLog
	if err := database.DB.Preload("Task").Where("id IN ?", ids).Order("started_at ASC, id ASC").Find(&taskLogs).Error; err != nil {
		response.InternalError(c, "查询日志失败")
		return nil, 0, "", false
	}

	entries := make([]batchLogEntry, 0, len(taskLogs))
	var totalBytes int64
	for _, taskLog := range taskLogs {
		// 内容口径与详情接口 LogHandler.Detail 一致：Content 非空优先，否则看 LogPath。
		if taskLog.Content != "" {
			content, err := service.DecompressFromBase64(taskLog.Content)
			if err != nil {
				// 详情接口解压失败时也是不给内容，这里同样跳过这条。
				continue
			}
			entries = append(entries, batchLogEntry{taskLog: taskLog, inMemory: true, content: content, size: int64(len(content))})
			totalBytes += int64(len(content))
			continue
		}
		if taskLog.LogPath == nil || strings.TrimSpace(*taskLog.LogPath) == "" {
			continue
		}

		// LogPath 来自数据库而非请求，但历史数据 / 备份恢复都可能写进异常值：
		// 一律经单文件下载那条路已有的路径穿越防护，一行都不重写；读不到就跳过这条。
		absPath, size, err := statRawLogFileWithinLogDir(*taskLog.LogPath)
		if err != nil {
			continue
		}
		entries = append(entries, batchLogEntry{taskLog: taskLog, absPath: absPath, size: size})
		totalBytes += size
	}

	if len(entries) == 0 {
		response.NotFound(c, "所选日志都没有可下载的内容")
		return nil, 0, "", false
	}
	if totalBytes > maxArchiveBytes {
		// 文案给出路：用户看到超限之后要知道该少选一些。
		response.BadRequest(c, fmt.Sprintf(
			"所选 %d 条日志共 %s，超过下载上限 %s，请少选一些后分批下载",
			len(entries), humanizeArchiveBytes(totalBytes), humanizeArchiveBytes(maxArchiveBytes)))
		return nil, 0, "", false
	}

	return entries, totalBytes, format, true
}

// ---------------------------------------------------------------------------
// 文件名与标题行
// ---------------------------------------------------------------------------

// batchLogArchiveDownloadName 生成 `执行日志-<YYYYMMDD-HHMMSS>.zip` / `.txt`。
func batchLogArchiveDownloadName(format string) string {
	ext := "zip"
	if format == batchLogArchiveFormatText {
		ext = "txt"
	}
	return sanitizeDownloadFilename(fmt.Sprintf("执行日志-%s.%s", time.Now().Format("20060102-150405"), ext))
}

// batchLogTaskName 取任务名，任务已被删除或名字为空时退回 task_<任务ID>。
func batchLogTaskName(taskLog *model.TaskLog) string {
	name := ""
	if taskLog.Task != nil {
		name = strings.TrimSpace(taskLog.Task.Name)
	}
	if name == "" {
		name = fmt.Sprintf("task_%d", taskLog.TaskID)
	}
	return name
}

// batchLogArchiveEntryName 生成 zip 内的文件名 `<YYYYMMDD-HHMMSS>_<任务名>_#<日志ID>.log`（本地时区）。
// 平铺不分目录；带上日志 ID，同一任务同一秒跑了两次也不会撞名。
// sanitizeDownloadFilename 会把 \/:*?"<>| 与控制字符换成 _，任务名里的 / 不会在 zip 里变成目录。
func batchLogArchiveEntryName(taskLog *model.TaskLog) string {
	return sanitizeDownloadFilename(fmt.Sprintf("%s_%s_#%d.log",
		taskLog.StartedAt.Local().Format("20060102-150405"), batchLogTaskName(taskLog), taskLog.ID))
}

// batchLogTextHeader 生成合并文本里每条日志前的标题行：
// `===== <任务名>（任务 #<任务ID>）· 日志 #<ID> · 开始 2026-12-11 03:10:53 · 成功 · 耗时 12.3 秒 =====`
func batchLogTextHeader(taskLog *model.TaskLog) string {
	status := "未知"
	if taskLog.Status != nil {
		switch *taskLog.Status {
		case model.LogStatusSuccess:
			status = "成功"
		case model.LogStatusFailed:
			status = "失败"
		case model.LogStatusRunning:
			status = "运行中"
		case model.LogStatusAborted:
			status = "已终止"
		}
	}

	header := fmt.Sprintf("===== %s（任务 #%d）· 日志 #%d · 开始 %s · %s",
		batchLogTaskName(taskLog), taskLog.TaskID, taskLog.ID,
		taskLog.StartedAt.Local().Format("2006-01-02 15:04:05"), status)
	// 运行中或历史数据可能没有耗时，此时整段不写，不写成「耗时 0 秒」误导人。
	if taskLog.Duration != nil {
		header += fmt.Sprintf(" · 耗时 %.1f 秒", *taskLog.Duration)
	}
	return header + " ====="
}
