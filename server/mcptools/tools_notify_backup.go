package mcptools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 发送通知与系统备份（#139）。通知走 POST /notifications/send（权限 notifications），
// 备份走 GET /system/backups 与 POST /system/backup（权限 backup）。
// v4.0.4 起 MCP 只认应用身份，删除备份（DELETE /system/backup）与恢复备份（POST /system/restore）只允许
// 管理员账号本人、应用凭据永远调不到，所以 delete_backup / restore_backup 两个工具已经删掉。

func (t *toolset) registerNotifyBackupReadTools(s *mcp.Server) {
	addReadTool(s, "list_backups", "查询备份",
		"列出面板备份目录里的备份文件（name、size、created_at）。删除与恢复备份只能由管理员在面板网页端操作。",
		t.listBackups)
}

func (t *toolset) registerNotifyBackupWriteTools(s *mcp.Server) {
	addWriteTool(s, "send_notification", "发送通知",
		"通过面板配置好的通知渠道发一条消息。可用 channel_ids / channel_names / channel_types 指定渠道；都不传时发给全部已启用、设为「默认推送」的渠道。消息会真实发到外部服务，发出后无法撤回。",
		writeHints{openWorld: true}, t.sendNotification)
	addWriteTool(s, "create_backup", "创建备份",
		"在面板备份目录生成一个备份文件，默认备份全部内容，可用 include 只备份其中几项；设了 password 会加密（.enc），恢复时需要同一密码。"+
			"name 与已有备份同名时会覆盖那个文件。数据多时耗时较长。",
		writeHints{destructive: true}, t.createBackup)
}

// ---- 通知 --------------------------------------------------------------------

type sendNotificationInput struct {
	Title        string   `json:"title" jsonschema:"通知标题"`
	Content      string   `json:"content" jsonschema:"通知正文"`
	ContentType  string   `json:"content_type,omitempty" jsonschema:"正文格式：text、markdown 或 html；不传则按各渠道自己的配置发送"`
	ChannelIDs   []int64  `json:"channel_ids,omitempty" jsonschema:"只发给这些 ID 的渠道"`
	ChannelNames []string `json:"channel_names,omitempty" jsonschema:"只发给这些名称的渠道（精确匹配）"`
	ChannelTypes []string `json:"channel_types,omitempty" jsonschema:"只发给这些类型的渠道，例如 email、bark、telegram、wecom、dingtalk、feishu、pushplus"`
}

func (t *toolset) sendNotification(ctx context.Context, in sendNotificationInput) (any, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" || strings.TrimSpace(in.Content) == "" {
		return nil, errors.New("title 与 content 都不能为空")
	}
	body := map[string]any{"title": title, "content": in.Content}
	if contentType := strings.TrimSpace(in.ContentType); contentType != "" {
		body["content_type"] = contentType
	}
	if len(in.ChannelIDs) > 0 {
		for _, id := range in.ChannelIDs {
			// 面板会把 0 当成「点名了却没有有效渠道」回 400，这里提前给出同样的结论。
			if err := requireID("channel_ids 中的渠道 ID", id); err != nil {
				return nil, err
			}
		}
		body["channel_ids"] = in.ChannelIDs
	}
	if len(in.ChannelNames) > 0 {
		body["channel_names"] = in.ChannelNames
	}
	if len(in.ChannelTypes) > 0 {
		body["channel_types"] = in.ChannelTypes
	}
	result, err := t.call(ctx, http.MethodPost, "/notifications/send", nil, body)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"message": result["message"]}
	for key, value := range pickFields(objectOf(result), "sent_count", "failed_count", "channel_names", "errors", "used_all") {
		out[key] = value
	}
	return out, nil
}

// ---- 备份 --------------------------------------------------------------------

type createBackupInput struct {
	Name     string   `json:"name,omitempty" jsonschema:"备份文件名（不含扩展名），留空按时间自动生成"`
	Password string   `json:"password,omitempty" jsonschema:"加密密码；设置后备份加密保存，恢复时需要同一密码"`
	Include  []string `json:"include,omitempty" jsonschema:"只备份这几项，默认全部：configs（配置）、tasks（任务）、subscriptions（订阅）、env_vars（环境变量）、logs（执行日志）、scripts（脚本）、dependencies（依赖）、task_views（任务视图）"`
}

// backupSelectionKeys 与 service.BackupSelection 的 json 字段一一对应。
var backupSelectionKeys = map[string]bool{
	"configs": true, "tasks": true, "subscriptions": true, "env_vars": true,
	"logs": true, "scripts": true, "dependencies": true, "task_views": true,
}

func (t *toolset) listBackups(ctx context.Context, _ emptyInput) (any, error) {
	result, err := t.call(ctx, http.MethodGet, "/system/backups", nil, nil)
	if err != nil {
		return nil, err
	}
	backups := itemsOf(result)
	return map[string]any{"total": len(backups), "backups": backups}, nil
}

func (t *toolset) createBackup(ctx context.Context, in createBackupInput) (any, error) {
	body := map[string]any{}
	if name := strings.TrimSpace(in.Name); name != "" {
		body["name"] = name
	}
	if in.Password != "" {
		body["password"] = in.Password
	}
	if len(in.Include) > 0 {
		selection := map[string]bool{}
		for _, raw := range in.Include {
			key := strings.ToLower(strings.TrimSpace(raw))
			if !backupSelectionKeys[key] {
				return nil, fmt.Errorf("include 只能包含 configs、tasks、subscriptions、env_vars、logs、scripts、dependencies、task_views，收到 %q", raw)
			}
			selection[key] = true
		}
		body["selection"] = selection
	}
	result, err := t.call(ctx, http.MethodPost, "/system/backup", nil, body)
	if err != nil {
		return nil, err
	}
	// 接口给的是服务器上的绝对路径，这里另外给出文件名，方便和 list_backups 的 name 对上。
	fullPath := stringValue(objectOf(result)["path"])
	return map[string]any{
		"message":  result["message"],
		"filename": path.Base(strings.ReplaceAll(fullPath, "\\", "/")),
		"path":     fullPath,
	}, nil
}
