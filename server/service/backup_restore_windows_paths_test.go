package service

import (
	"testing"

	"daidai-panel/database"
	"daidai-panel/model"
	"daidai-panel/testutil"
)

// 测试里覆盖「主机是否为 Windows」，让 Windows 本机和 Linux CI 跑同一组断言。
func setRestoreHostIsWindowsForTest(t *testing.T, value bool) {
	t.Helper()
	original := restoreHostIsWindows
	restoreHostIsWindows = value
	t.Cleanup(func() { restoreHostIsWindows = original })
}

func TestConvertWindowsTaskCommandPath(t *testing.T) {
	cases := []struct {
		command string
		want    string
	}{
		{`task aaa\aaa_checkin.py`, `task aaa/aaa_checkin.py`},
		{`task -m 5m repo\sub\x.js now`, `task -m 5m repo/sub/x.js now`},
		{`task repo\my\ script.py`, `task repo/my\ script.py`},
		{`task "repo\my script.py" foo`, `task "repo/my script.py" foo`},
		{`task 'repo\my script.py' foo`, `task 'repo/my script.py' foo`},
		{`task repo\a.py --pattern \d+`, `task repo/a.py --pattern \d+`},
		{`task repo\a.py -- --dir a\b`, `task repo/a.py -- --dir a\b`},
		{`task -l repo\a.py now`, `task -l repo/a.py now`},
		{`desi repo\a.js JD_COOKIE 1`, `desi repo/a.js JD_COOKIE 1`},
		{`python3 repo\a.py \x`, `python3 repo/a.py \x`},
		{`node repo\sub\a.mjs`, `node repo/sub/a.mjs`},
		// 转义的 \\ 与 \" 保持原样
		{`task repo\\a.py`, `task repo\\a.py`},
		{`task "repo\"a.py"`, `task "repo\"a.py"`},
		// 没有脚本扩展名、在 -- 之后、python -m、不认的首词：原样
		{`task dailycheckin a\b`, `task dailycheckin a\b`},
		// 依赖命令带参数：参数不是脚本路径，原样
		{`task dailycheckin --script sub\x.py`, `task dailycheckin --script sub\x.py`},
		{`task dailycheckin --match foo\.py`, `task dailycheckin --match foo\.py`},
		{`task -- repo\a.py`, `task -- repo\a.py`},
		{`python3 -m pkg\mod`, `python3 -m pkg\mod`},
		{`bash -c "echo a\b.sh"`, `bash -c "echo a\b.sh"`},
		{`task repo/a.py`, `task repo/a.py`},
		{`ql repo https://x`, `ql repo https://x`},
		{`task "repo\a.py`, `task "repo\a.py`},
		{``, ``},
	}

	t.Run("non-windows host converts script path only", func(t *testing.T) {
		setRestoreHostIsWindowsForTest(t, false)
		for _, c := range cases {
			if got := convertWindowsTaskCommandPath(c.command); got != c.want {
				t.Errorf("convert %q: got %q, want %q", c.command, got, c.want)
			}
		}
	})

	t.Run("windows host keeps command unchanged", func(t *testing.T) {
		setRestoreHostIsWindowsForTest(t, true)
		for _, c := range cases {
			if got := convertWindowsTaskCommandPath(c.command); got != c.command {
				t.Errorf("convert %q on windows host: got %q, want unchanged", c.command, got)
			}
		}
	})
}

// 端到端：Windows 上导出的备份真实走一遍 restoreBackupManifest，逐字段核对转换结果。
func TestRestoreBackupManifestConvertsWindowsPaths(t *testing.T) {
	for _, hostIsWindows := range []bool{false, true} {
		name := "non-windows host"
		if hostIsWindows {
			name = "windows host"
		}
		t.Run(name, func(t *testing.T) {
			testutil.SetupTestEnv(t)
			setRestoreHostIsWindowsForTest(t, hostIsWindows)

			taskLogPath := `aaa_checkin\20261208.log`
			runLogPath := `aaa_checkin\20261208_120000.log`
			manifest := BackupManifest{
				Format:  "daidai-panel-backup",
				Version: "4.0.6",
				Source:  "daidai-panel",
				Selection: BackupSelection{
					Tasks:         true,
					Subscriptions: true,
					Logs:          true,
				},
				Data: BackupPayload{
					Tasks: []BackupTask{
						{Task: model.Task{
							ID:      7,
							Name:    "win-task",
							Command: `task repo\aaa_checkin.py --pattern \d+`,
							Status:  model.TaskStatusEnabled,
							LogPath: &taskLogPath,
						}},
					},
					TaskLogs: []BackupTaskLog{
						{TaskID: 7, TaskName: "win-task", Content: "ok", LogPath: &runLogPath},
					},
					Subscriptions: []BackupSubscription{
						{Subscription: model.Subscription{
							ID:        3,
							Name:      "win-repo",
							Type:      model.SubTypeGitRepo,
							URL:       "https://example.invalid/repo.git",
							SaveDir:   `repo\sub`,
							SubPath:   `scripts\jd`,
							Alias:     `team\repo`,
							Whitelist: `jd_\w+\.js`,
						}},
						{Subscription: model.Subscription{
							ID:      4,
							Name:    "win-single",
							Type:    model.SubTypeSingleFile,
							URL:     "https://example.invalid/a.py",
							SaveDir: `single\dir`,
							Alias:   `a\b.py`,
						}},
					},
				},
			}

			if err := restoreBackupManifest(manifest, t.TempDir()); err != nil {
				t.Fatalf("restore backup manifest: %v", err)
			}

			pick := func(nonWindows, windows string) string {
				if hostIsWindows {
					return windows
				}
				return nonWindows
			}

			var task model.Task
			if err := database.DB.Where("name = ?", "win-task").First(&task).Error; err != nil {
				t.Fatalf("load restored task: %v", err)
			}
			if want := pick(`task repo/aaa_checkin.py --pattern \d+`, `task repo\aaa_checkin.py --pattern \d+`); task.Command != want {
				t.Fatalf("task command: got %q, want %q", task.Command, want)
			}
			if want := pick(`aaa_checkin/20261208.log`, taskLogPath); task.LogPath == nil || *task.LogPath != want {
				t.Fatalf("task log_path: got %v, want %q", task.LogPath, want)
			}

			var taskLog model.TaskLog
			if err := database.DB.Where("task_id = ?", task.ID).First(&taskLog).Error; err != nil {
				t.Fatalf("load restored task log: %v", err)
			}
			if want := pick(`aaa_checkin/20261208_120000.log`, runLogPath); taskLog.LogPath == nil || *taskLog.LogPath != want {
				t.Fatalf("task_logs.log_path: got %v, want %q", taskLog.LogPath, want)
			}

			var repo model.Subscription
			if err := database.DB.Where("name = ?", "win-repo").First(&repo).Error; err != nil {
				t.Fatalf("load restored repo subscription: %v", err)
			}
			if want := pick(`repo/sub`, `repo\sub`); repo.SaveDir != want {
				t.Fatalf("repo save_dir: got %q, want %q", repo.SaveDir, want)
			}
			if want := pick(`scripts/jd`, `scripts\jd`); repo.SubPath != want {
				t.Fatalf("repo sub_path: got %q, want %q", repo.SubPath, want)
			}
			if want := pick(`team/repo`, `team\repo`); repo.Alias != want {
				t.Fatalf("repo alias: got %q, want %q", repo.Alias, want)
			}
			// whitelist 是正则，`\` 有含义，任何主机上都不动
			if repo.Whitelist != `jd_\w+\.js` {
				t.Fatalf("repo whitelist should stay unchanged, got %q", repo.Whitelist)
			}

			var single model.Subscription
			if err := database.DB.Where("name = ?", "win-single").First(&single).Error; err != nil {
				t.Fatalf("load restored single-file subscription: %v", err)
			}
			if want := pick(`single/dir`, `single\dir`); single.SaveDir != want {
				t.Fatalf("single save_dir: got %q, want %q", single.SaveDir, want)
			}
			// 单文件订阅的别名是文件名，不当目录转
			if single.Alias != `a\b.py` {
				t.Fatalf("single-file alias should stay unchanged, got %q", single.Alias)
			}
		})
	}
}
