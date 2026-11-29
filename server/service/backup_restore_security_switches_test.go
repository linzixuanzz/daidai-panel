package service

import (
	"testing"

	"daidai-panel/model"
	"daidai-panel/testutil"
)

// v4.0.4（R4.3）：恢复备份保留四个安全开关的当前值，不从备份里覆盖。
// 否则拿一份「开着 MCP / 命令行」的旧备份一恢复，就绕过了开启时的密码验证；反过来也不能被备份悄悄关掉。
func TestRestoreBackupManifestKeepsCurrentSecuritySwitches(t *testing.T) {
	testutil.SetupTestEnv(t)

	// 当前：MCP 开着且允许写入，执行档与命令行关着（console_enabled 从未写过库，走默认值）
	for key, value := range map[string]string{
		model.MCPEnabledConfigKey:        "true",
		model.MCPAllowMutationsConfigKey: "true",
		model.MCPAllowExecConfigKey:      "false",
	} {
		if err := model.SetConfig(key, value); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}

	manifest := BackupManifest{
		Format:    "daidai-panel-backup",
		Version:   "0.4.0",
		Source:    "daidai-panel",
		Selection: BackupSelection{Configs: true},
		Data: BackupPayload{
			Configs: BackupConfigBundle{
				SystemConfigs: []model.SystemConfig{
					{Key: "panel_title", Value: "来自备份的标题"},
					{Key: model.MCPEnabledConfigKey, Value: "false"},
					{Key: model.MCPAllowMutationsConfigKey, Value: "false"},
					{Key: model.MCPAllowExecConfigKey, Value: "true"},
					{Key: model.ConsoleEnabledConfigKey, Value: "true"},
				},
			},
		},
	}
	if err := restoreBackupManifest(manifest, t.TempDir()); err != nil {
		t.Fatalf("restore backup manifest: %v", err)
	}

	if got := model.GetRegisteredConfig("panel_title"); got != "来自备份的标题" {
		t.Fatalf("普通配置应当照常恢复，实际 %q", got)
	}
	want := map[string]bool{
		model.MCPEnabledConfigKey:        true,
		model.MCPAllowMutationsConfigKey: true,
		model.MCPAllowExecConfigKey:      false,
		model.ConsoleEnabledConfigKey:    false,
	}
	for key, value := range want {
		if got := model.GetRegisteredConfigBool(key); got != value {
			t.Errorf("%s 应当保留当前值 %v，实际 %v", key, value, got)
		}
	}
}
