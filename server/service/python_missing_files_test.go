package service

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"daidai-panel/testutil"
)

func TestPythonPackageFilesMissing(t *testing.T) {
	remove := func(t *testing.T, sp, rel string) {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(sp, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("remove %s: %v", rel, err)
		}
	}
	pillowFiles := map[string]string{"PIL/__init__.py": "", "PIL/Image.py": ""}
	cases := []struct {
		name  string
		names []string // 留空只查 pillow
		seed  func(t *testing.T, sp string)
		want  bool
	}{
		{
			name: "文件齐全",
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", pillowFiles)
			},
		},
		{
			name:  "包目录被删，各种写法都能对上小写目录名",
			names: []string{"pillow", "Pillow", "pillow==1.0", "pillow[x]"},
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", pillowFiles)
				remove(t, sp, "PIL")
			},
			want: true,
		},
		{
			name:  "包目录被删，各种写法都能对上大写目录名",
			names: []string{"pillow", "Pillow", "pillow==1.0", "pillow[x]"},
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "Pillow-9.5.0.dist-info", pillowFiles)
				remove(t, sp, "PIL")
			},
			want: true,
		},
		{
			name: "只缺字节码",
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", map[string]string{
					"PIL/__init__.py":                         "",
					"PIL/__pycache__/Image.cpython-312.pyc":   "",
					"PIL/__pycache__/leftover.txt":            "",
					"__pycache__/top_level.cpython-312.opt-1": "",
					"PIL/legacy.pyc":                          "",
				})
				remove(t, sp, "PIL/__pycache__")
				remove(t, sp, "__pycache__")
				remove(t, sp, "PIL/legacy.pyc")
			},
		},
		{
			name: "只缺 site-packages 外面的文件",
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", map[string]string{
					"PIL/__init__.py":          "",
					"../../../bin/pillow-tool": "",
				})
				remove(t, sp, "../../../bin/pillow-tool")
			},
		},
		{
			name: "没装过这个包，别的包缺文件不算它的",
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "requests-2.32.3.dist-info", map[string]string{"requests/__init__.py": ""})
				remove(t, sp, "requests")
			},
		},
		{
			name: "没有 RECORD",
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", pillowFiles)
				remove(t, sp, "PIL")
				remove(t, sp, "pillow-13.0.0.dist-info/RECORD")
			},
		},
		{
			name:  "pip 中断留下的残目录不参与",
			names: []string{"pillow", "~illow"},
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "~illow-13.0.0.dist-info", pillowFiles)
				remove(t, sp, "PIL")
			},
		},
		{
			name: "残留的旧版 dist-info 缺文件，但新版文件齐全",
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "Pillow-9.5.0.dist-info", map[string]string{"PIL/__init__.py": "", "PIL/removed_in_new.py": ""})
				seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", pillowFiles)
				remove(t, sp, "PIL/removed_in_new.py")
			},
		},
		{
			name: "新旧两份 dist-info 都缺文件",
			seed: func(t *testing.T, sp string) {
				seedPythonLibcDist(t, sp, "Pillow-9.5.0.dist-info", pillowFiles)
				seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", pillowFiles)
				remove(t, sp, "PIL")
			},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testutil.SetupTestEnv(t)
			tc.seed(t, seedPythonLibcVenv(t, "3.12"))
			names := tc.names
			if len(names) == 0 {
				names = []string{"pillow"}
			}
			for _, name := range names {
				if got := PythonPackageFilesMissing("3.12", name); got != tc.want {
					t.Fatalf("PythonPackageFilesMissing(%q) = %v，期望 %v", name, got, tc.want)
				}
			}
		})
	}

	t.Run("没有 venv", func(t *testing.T) {
		testutil.SetupTestEnv(t)
		if PythonPackageFilesMissing("3.12", "pillow") {
			t.Fatal("没有 venv 时应返回 false")
		}
	})
}

func TestPythonForceReinstallTarget(t *testing.T) {
	cases := []struct {
		name          string
		dists         map[string]bool // dist-info 目录名（不带后缀）→ 文件是否齐全
		inputs        []string
		want          string // 留空表示原样返回传入的名字
		wantInstalled bool
	}{
		{name: "没装过", dists: map[string]bool{"requests-2.32.3": true}, inputs: []string{"pillow", "pillow==1.0"}},
		{
			name: "裸包名与只带 extras：锁当前版本", dists: map[string]bool{"pillow-13.0.0": true},
			inputs: []string{"pillow", "Pillow", "pillow[x]"}, want: "pillow==13.0.0", wantInstalled: true,
		},
		{
			name: "自带版本约束或地址：原样", dists: map[string]bool{"pillow-13.0.0": true},
			inputs:        []string{"pillow==1.0", "pillow>=9", "pillow @ https://example.com/pillow-1.0.tar.gz"},
			wantInstalled: true,
		},
		{
			name: "一份齐全一份缺：锁齐全的", dists: map[string]bool{"pillow-13.0.0": true, "Pillow-9.5.0": false},
			inputs: []string{"pillow"}, want: "pillow==13.0.0", wantInstalled: true,
		},
		{
			name: "只有一份且缺文件：锁它", dists: map[string]bool{"pillow-13.0.0": false},
			inputs: []string{"pillow"}, want: "pillow==13.0.0", wantInstalled: true,
		},
		{
			name: "两份都缺且版本不同：原样", dists: map[string]bool{"pillow-13.0.0": false, "Pillow-9.5.0": false},
			inputs: []string{"pillow"}, wantInstalled: true,
		},
		{
			name: "两份都齐全且版本不同：原样", dists: map[string]bool{"pillow-13.0.0": true, "Pillow-9.5.0": true},
			inputs: []string{"pillow"}, wantInstalled: true,
		},
		{
			name: "名字照抄 dist-info：下划线", dists: map[string]bool{"python_dateutil-2.9.0.post0": true},
			inputs: []string{"python-dateutil"}, want: "python_dateutil==2.9.0.post0", wantInstalled: true,
		},
		{
			name: "名字照抄 dist-info：点", dists: map[string]bool{"ruamel.yaml-0.18.6": true},
			inputs: []string{"ruamel-yaml"}, want: "ruamel.yaml==0.18.6", wantInstalled: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testutil.SetupTestEnv(t)
			sp := seedPythonLibcVenv(t, "3.12")
			for dist, complete := range tc.dists {
				file := "mod_" + dist + ".py"
				seedPythonLibcDist(t, sp, dist+".dist-info", map[string]string{file: ""})
				if !complete {
					if err := os.Remove(filepath.Join(sp, file)); err != nil {
						t.Fatalf("remove %s: %v", file, err)
					}
				}
			}
			for _, input := range tc.inputs {
				want := tc.want
				if want == "" {
					want = input
				}
				target, installed := PythonForceReinstallTarget("3.12", input)
				if target != want || installed != tc.wantInstalled {
					t.Fatalf("PythonForceReinstallTarget(%q) = %q, %v，期望 %q, %v", input, target, installed, want, tc.wantInstalled)
				}
			}
		})
	}

	t.Run("没有 venv", func(t *testing.T) {
		testutil.SetupTestEnv(t)
		if _, installed := PythonForceReinstallTarget("3.12", "pillow"); installed {
			t.Fatal("没有 venv 时应返回 installed=false")
		}
	})
}

func TestRepairPythonVenvMissingFiles(t *testing.T) {
	cases := []struct {
		name         string
		missing      []string // 要删掉的包目录
		failing      []string
		wantCommands []string
		wantLogs     []string
	}{
		{name: "都齐全：不发命令、不打日志"},
		{
			name:         "只有一个缺文件：只重装它",
			missing:      []string{"PIL"},
			wantCommands: []string{"3.12 pillow==13.0.0"},
			wantLogs:     []string{"1 个包显示已安装、文件却不全：pillow==13.0.0", "已按原版本重装完成"},
		},
		{
			name:         "一个重装失败：另一个照样处理",
			missing:      []string{"PIL", "requests"},
			failing:      []string{"pillow==13.0.0"},
			wantCommands: []string{"3.12 pillow==13.0.0", "3.12 requests==2.32.3"},
			wantLogs:     []string{"2 个包", "warn: [Python 依赖] 按原版本重装 pillow==13.0.0 失败", "no matching distribution"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testutil.SetupTestEnv(t)
			calls := stubPythonLibcRepair(t, pythonLibcRepairFixture{failing: tc.failing})
			logs := captureStandardLog(t)
			sp := seedPythonLibcVenv(t, "3.12")
			seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", map[string]string{"PIL/__init__.py": ""})
			seedPythonLibcDist(t, sp, "requests-2.32.3.dist-info", map[string]string{"requests/__init__.py": ""})
			for _, dir := range tc.missing {
				if err := os.RemoveAll(filepath.Join(sp, dir)); err != nil {
					t.Fatalf("remove %s: %v", dir, err)
				}
			}

			repairPythonVenvMissingFiles("3.12")

			if !slices.Equal(calls.commands, tc.wantCommands) {
				t.Fatalf("期望重装命令 %v，实际 %v\n日志：\n%s", tc.wantCommands, calls.commands, logs.String())
			}
			if len(tc.wantLogs) == 0 && logs.Len() > 0 {
				t.Fatalf("没有缺文件的包时不应打日志，实际：\n%s", logs.String())
			}
			for _, want := range tc.wantLogs {
				if !strings.Contains(logs.String(), want) {
					t.Fatalf("日志应包含 %q，实际：\n%s", want, logs.String())
				}
			}
			if len(tc.failing) > 0 && strings.Contains(logs.String(), "重装完成") {
				t.Fatalf("有失败时不应说全部完成：\n%s", logs.String())
			}
		})
	}

	// Magisk 回填快照会残留旧版 dist-info：新版好好的，不能按旧版重装（那是降级）。
	t.Run("残留旧版 dist-info、新版齐全：不重装", func(t *testing.T) {
		testutil.SetupTestEnv(t)
		calls := stubPythonLibcRepair(t, pythonLibcRepairFixture{})
		sp := seedPythonLibcVenv(t, "3.12")
		seedPythonLibcDist(t, sp, "urllib3-1.26.18.dist-info", map[string]string{"urllib3/__init__.py": "", "urllib3/request.py": ""})
		seedPythonLibcDist(t, sp, "urllib3-2.2.3.dist-info", map[string]string{"urllib3/__init__.py": ""})
		if err := os.Remove(filepath.Join(sp, "urllib3", "request.py")); err != nil {
			t.Fatalf("remove request.py: %v", err)
		}

		repairPythonVenvMissingFiles("3.12")

		if len(calls.commands) != 0 {
			t.Fatalf("新版文件齐全时不应发重装命令，实际 %v", calls.commands)
		}
	})

	t.Run("没有 venv：直接返回", func(t *testing.T) {
		testutil.SetupTestEnv(t)
		calls := stubPythonLibcRepair(t, pythonLibcRepairFixture{})
		repairPythonVenvMissingFiles("3.12")
		if len(calls.commands) != 0 {
			t.Fatalf("没有 venv 时不应发命令，实际 %v", calls.commands)
		}
	})
}

// 自动安装实际执行的 pip 参数：文件齐全时与以前一致；缺文件时按原版本强制重装，PEP 668 重试也不能把强制重装丢掉。
func TestInstallAutoDependencyForceReinstallsWhenFilesMissing(t *testing.T) {
	cases := []struct {
		name    string // 用英文：子测试名会进临时目录路径，Windows 的 .cmd 读不了中文路径
		missing bool
		pep668  bool // 假 pip 在没带 --break-system-packages 时报 externally-managed-environment
		want    []string
	}{
		{name: "files complete", want: []string{"install pillow"}},
		{name: "files missing", missing: true, want: []string{"install --force-reinstall --no-deps pillow==13.0.0"}},
		{name: "files complete with PEP 668 retry", pep668: true, want: []string{
			"install pillow",
			"install --break-system-packages --user pillow",
		}},
		{name: "files missing with PEP 668 retry", missing: true, pep668: true, want: []string{
			"install --force-reinstall --no-deps pillow==13.0.0",
			"install --break-system-packages --user --force-reinstall --no-deps pillow==13.0.0",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testutil.SetupTestEnv(t)
			t.Setenv("DAIDAI_PYTHON_RUNTIME_MODE", "single")
			t.Setenv("DAIDAI_PYTHON_VERSION", "3.12")
			isolatePythonProbePath(t)

			sp := seedPythonLibcVenv(t, "3.12")
			seedPythonLibcDist(t, sp, "pillow-13.0.0.dist-info", map[string]string{"PIL/__init__.py": ""})
			if tc.missing {
				if err := os.RemoveAll(filepath.Join(sp, "PIL")); err != nil {
					t.Fatalf("remove PIL: %v", err)
				}
			}
			pipLog := filepath.Join(t.TempDir(), "pip.log")
			pipLines := []string{
				`if [ "$1" = "--version" ]; then echo "pip 24.0 from test"; exit 0; fi`,
				`echo "$*" >> "` + pipLog + `"`,
			}
			if runtime.GOOS == "windows" {
				pipLines = []string{
					`if "%1"=="--version" (echo pip 24.0 from test& exit /b 0)`,
					`>>"` + pipLog + `" echo %*`,
				}
			}
			if tc.pep668 {
				if runtime.GOOS == "windows" {
					pipLines = append(pipLines, `if not "%2"=="--break-system-packages" (echo error: externally-managed-environment& exit /b 1)`)
				} else {
					pipLines = append(pipLines, `if [ "$2" != "--break-system-packages" ]; then echo "error: externally-managed-environment"; exit 1; fi`)
				}
			}
			venvBin := resolveManagedVenvBin(ManagedPythonVenvDir("3.12"))
			writeFakeExecutable(t, venvBin, "python", []string{"echo 3.12"})
			writeFakeExecutable(t, venvBin, "pip3", pipLines)

			result := InstallAutoDependency(&AutoInstallCandidate{Manager: "python", RequestedName: "PIL", PackageName: "pillow"}, nil)
			if !result.Success {
				t.Fatalf("假 pip 应安装成功，实际 %#v", result)
			}

			data, err := os.ReadFile(pipLog)
			if err != nil {
				t.Fatalf("read pip log: %v", err)
			}
			got := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n")), "\n")
			if !slices.Equal(got, tc.want) {
				t.Fatalf("期望 pip 参数 %q，实际 %q", tc.want, got)
			}
		})
	}
}

// 走系统 pip 时，强制重装要在原有的 --break-system-packages --user 之外再加选项，不能把它们替换掉。
func TestPipForceReinstallCommandKeepsSystemPipFlags(t *testing.T) {
	testutil.SetupTestEnv(t)
	t.Setenv("DAIDAI_PYTHON_RUNTIME_MODE", "single")
	t.Setenv("DAIDAI_PYTHON_VERSION", "3.12")
	// 假 python3.12 只会报版本号、建不出 venv，于是回退到系统的 python3.12 -m pip。
	writeFakePythonInterpreter(t, isolatePythonProbePath(t), "python3.12", "3.12.3")

	cmd, err := NewPipForceReinstallCommandForPythonVersion("3.12", "pillow")
	if err != nil {
		t.Fatalf("build command: %v", err)
	}
	want := []string{"-m", "pip", "install", "--break-system-packages", "--user", "--force-reinstall", "--no-deps", "pillow"}
	if !slices.Equal(cmd.Args[1:], want) {
		t.Fatalf("期望参数 %q，实际 %q", want, cmd.Args[1:])
	}
}
