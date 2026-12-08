package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"daidai-panel/config"
	"daidai-panel/testutil"
)

func TestParseCommandExecutionPlanSupportsTaskModesAndArgs(t *testing.T) {
	testutil.SetupTestEnv(t)

	spacedScript := filepath.Join(config.C.Data.ScriptsDir, "demo folder", "my script.py")
	if err := os.MkdirAll(filepath.Dir(spacedScript), 0755); err != nil {
		t.Fatalf("mkdir spaced script dir: %v", err)
	}
	if err := os.WriteFile(spacedScript, []byte("print('ok')\n"), 0644); err != nil {
		t.Fatalf("write spaced script: %v", err)
	}

	simpleScript := filepath.Join(config.C.Data.ScriptsDir, "simple.sh")
	if err := os.WriteFile(simpleScript, []byte("echo ok\n"), 0755); err != nil {
		t.Fatalf("write simple script: %v", err)
	}

	goScript := filepath.Join(config.C.Data.ScriptsDir, "worker.go")
	if err := os.WriteFile(goScript, []byte("package main\nfunc main() {}\n"), 0644); err != nil {
		t.Fatalf("write go script: %v", err)
	}

	mjsScript := filepath.Join(config.C.Data.ScriptsDir, "esm-demo.mjs")
	if err := os.WriteFile(mjsScript, []byte("console.log('esm ok')\n"), 0644); err != nil {
		t.Fatalf("write mjs script: %v", err)
	}

	t.Run("parses now mode with timeout override and passthrough args", func(t *testing.T) {
		plan, err := ParseCommandExecutionPlan(`task -m 5m demo folder/my script.py now -- -u whyour -p password`, config.C.Data.ScriptsDir)
		if err != nil {
			t.Fatalf("parse task now plan: %v", err)
		}

		if plan.Interpreter != "python3" {
			t.Fatalf("expected python3 interpreter, got %q", plan.Interpreter)
		}
		expectedInfo, err := os.Stat(spacedScript)
		if err != nil {
			t.Fatalf("stat expected spaced script: %v", err)
		}
		actualInfo, err := os.Stat(plan.FullPath)
		if err != nil {
			t.Fatalf("stat actual spaced script: %v", err)
		}
		if !os.SameFile(expectedInfo, actualInfo) {
			t.Fatalf("expected plan path %q to reference %q", plan.FullPath, spacedScript)
		}
		if plan.TimeoutOverride == nil || *plan.TimeoutOverride != 300 {
			t.Fatalf("expected timeout override 300, got %#v", plan.TimeoutOverride)
		}
		if !plan.SkipRandomDelay {
			t.Fatal("expected now mode to skip random delay")
		}
		if plan.Mode != commandModeNow {
			t.Fatalf("expected now mode, got %q", plan.Mode)
		}
		if !reflect.DeepEqual(plan.ScriptArgs, []string{"-u", "whyour", "-p", "password"}) {
			t.Fatalf("unexpected script args: %#v", plan.ScriptArgs)
		}
	})

	t.Run("parses conc mode with env and account spec", func(t *testing.T) {
		plan, err := ParseCommandExecutionPlan(`task simple.sh conc JD_COOKIE 1-2`, config.C.Data.ScriptsDir)
		if err != nil {
			t.Fatalf("parse task conc plan: %v", err)
		}

		if plan.Mode != commandModeConc {
			t.Fatalf("expected conc mode, got %q", plan.Mode)
		}
		if plan.EnvName != "JD_COOKIE" {
			t.Fatalf("expected env name JD_COOKIE, got %q", plan.EnvName)
		}
		if plan.AccountSpec != "1-2" {
			t.Fatalf("expected account spec 1-2, got %q", plan.AccountSpec)
		}
	})

	t.Run("parses designated env selection", func(t *testing.T) {
		plan, err := ParseCommandExecutionPlan(`task simple.sh desi JD_COOKIE 2`, config.C.Data.ScriptsDir)
		if err != nil {
			t.Fatalf("parse task desi plan: %v", err)
		}

		if plan.Mode != commandModeDesi {
			t.Fatalf("expected desi mode, got %q", plan.Mode)
		}
		if plan.EnvName != "JD_COOKIE" {
			t.Fatalf("expected env name JD_COOKIE, got %q", plan.EnvName)
		}
		if plan.AccountSpec != "2" {
			t.Fatalf("expected account spec 2, got %q", plan.AccountSpec)
		}
	})

	t.Run("parses go task script", func(t *testing.T) {
		plan, err := ParseCommandExecutionPlan(`task worker.go now`, config.C.Data.ScriptsDir)
		if err != nil {
			t.Fatalf("parse go task plan: %v", err)
		}

		if plan.Interpreter != "go" {
			t.Fatalf("expected go interpreter, got %q", plan.Interpreter)
		}
		if plan.Mode != commandModeNow {
			t.Fatalf("expected now mode, got %q", plan.Mode)
		}
		if !plan.SkipRandomDelay {
			t.Fatal("expected go now mode to skip random delay")
		}
	})

	t.Run("parses direct go command", func(t *testing.T) {
		plan, err := ParseCommandExecutionPlan(`go worker.go`, config.C.Data.ScriptsDir)
		if err != nil {
			t.Fatalf("parse direct go plan: %v", err)
		}

		if plan.Interpreter != "go" {
			t.Fatalf("expected go interpreter, got %q", plan.Interpreter)
		}
		if filepath.Base(plan.FullPath) != "worker.go" {
			t.Fatalf("expected worker.go path, got %q", plan.FullPath)
		}
	})

	t.Run("parses mjs task script", func(t *testing.T) {
		plan, err := ParseCommandExecutionPlan(`task esm-demo.mjs now`, config.C.Data.ScriptsDir)
		if err != nil {
			t.Fatalf("parse mjs task plan: %v", err)
		}

		if plan.Interpreter != "node" {
			t.Fatalf("expected node interpreter, got %q", plan.Interpreter)
		}
		if filepath.Base(plan.FullPath) != "esm-demo.mjs" {
			t.Fatalf("expected esm-demo.mjs path, got %q", plan.FullPath)
		}
		if plan.Mode != commandModeNow {
			t.Fatalf("expected now mode, got %q", plan.Mode)
		}
	})

}

// #193：普通脚本参数不再把随机延迟清零；只有 now / conc / desi 才立即执行。
func TestParseTaskCommandPlainArgsKeepRandomDelay(t *testing.T) {
	testutil.SetupTestEnv(t)

	for _, name := range []string{"x.py", "x.js"} {
		if err := os.WriteFile(filepath.Join(config.C.Data.ScriptsDir, name), []byte("\n"), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	tests := []struct {
		name        string
		command     string
		wantArgs    []string
		wantMode    commandExecutionMode
		wantNoDelay bool
	}{
		{name: "flag arg", command: `task x.py --use-domain-from-auth`, wantArgs: []string{"--use-domain-from-auth"}, wantMode: commandModeNormal},
		{name: "plain args", command: `task x.py foo bar`, wantArgs: []string{"foo", "bar"}, wantMode: commandModeNormal},
		{name: "plain args with timeout", command: `task -m 5m x.js foo -- bar`, wantArgs: []string{"foo", "bar"}, wantMode: commandModeNormal},
		{name: "literal now after separator", command: `task x.py -- now`, wantArgs: []string{"now"}, wantMode: commandModeNormal},
		{name: "now mode still skips", command: `task x.py now`, wantMode: commandModeNow, wantNoDelay: true},
		{name: "conc mode still skips", command: `task x.py conc JD_COOKIE 1`, wantMode: commandModeConc, wantNoDelay: true},
		{name: "desi mode still skips", command: `task x.py desi JD_COOKIE 1`, wantMode: commandModeDesi, wantNoDelay: true},
		{name: "desi prefix still skips", command: `desi x.js JD_COOKIE 1`, wantMode: commandModeDesi, wantNoDelay: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := ParseCommandExecutionPlan(tt.command, config.C.Data.ScriptsDir)
			if err != nil {
				t.Fatalf("parse command plan: %v", err)
			}
			if plan.Mode != tt.wantMode {
				t.Fatalf("expected mode %q, got %q", tt.wantMode, plan.Mode)
			}
			if plan.SkipRandomDelay != tt.wantNoDelay {
				t.Fatalf("expected skip random delay %v, got %v", tt.wantNoDelay, plan.SkipRandomDelay)
			}
			if !reflect.DeepEqual(plan.ScriptArgs, tt.wantArgs) {
				t.Fatalf("unexpected script args: got=%#v want=%#v", plan.ScriptArgs, tt.wantArgs)
			}
		})
	}
}

func TestParseCommandExecutionPlanSupportsManagedDependencyCommands(t *testing.T) {
	testutil.SetupTestEnv(t)

	tests := []struct {
		name          string
		command       string
		wantCommand   string
		wantArgs      []string
		wantMode      commandExecutionMode
		wantNoDelay   bool
		wantPythonMod string
	}{
		{
			name:        "direct dependency command",
			command:     `dailycheckin --help`,
			wantCommand: "dailycheckin",
			wantArgs:    []string{"--help"},
			wantMode:    commandModeNormal,
		},
		{
			name:        "task dependency command keeps now mode",
			command:     `task dailycheckin now`,
			wantCommand: "dailycheckin",
			wantMode:    commandModeNow,
			wantNoDelay: true,
		},
		{
			name:        "task dependency command keeps passthrough args",
			command:     `task dailycheckin -- --config config.json`,
			wantCommand: "dailycheckin",
			wantArgs:    []string{"--config", "config.json"},
			wantMode:    commandModeNormal,
		},
		{
			// #193：未用 -- 分隔的普通参数只转交给命令，不跳过随机延迟
			name:        "task dependency command plain args keep random delay",
			command:     `task dailycheckin --flag foo`,
			wantCommand: "dailycheckin",
			wantArgs:    []string{"--flag", "foo"},
			wantMode:    commandModeNormal,
		},
		{
			name:          "python module command",
			command:       `python3 -m dailycheckin --help`,
			wantPythonMod: "dailycheckin",
			wantArgs:      []string{"--help"},
			wantMode:      commandModeNormal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := ParseCommandExecutionPlan(tt.command, config.C.Data.ScriptsDir)
			if err != nil {
				t.Fatalf("parse command plan: %v", err)
			}
			if plan.ManagedCommand != tt.wantCommand {
				t.Fatalf("expected managed command %q, got %q", tt.wantCommand, plan.ManagedCommand)
			}
			if plan.PythonModule != tt.wantPythonMod {
				t.Fatalf("expected python module %q, got %q", tt.wantPythonMod, plan.PythonModule)
			}
			if !reflect.DeepEqual(plan.ScriptArgs, tt.wantArgs) {
				t.Fatalf("unexpected command args: got=%#v want=%#v", plan.ScriptArgs, tt.wantArgs)
			}
			if plan.Mode != tt.wantMode {
				t.Fatalf("expected mode %q, got %q", tt.wantMode, plan.Mode)
			}
			if plan.SkipRandomDelay != tt.wantNoDelay {
				t.Fatalf("expected skip random delay %v, got %v", tt.wantNoDelay, plan.SkipRandomDelay)
			}
		})
	}
}

func TestRunCommandSupportsManagedDependencyCommand(t *testing.T) {
	testutil.SetupTestEnv(t)

	pythonVersion := DefaultPythonVersion()
	venvBin := resolveManagedVenvBin(ManagedPythonVenvDir(pythonVersion))
	envEcho := "echo daily:$DD_TEST_VALUE"
	argEcho := "echo arg:$1"
	if runtime.GOOS == "windows" {
		envEcho = "echo daily:%DD_TEST_VALUE%"
		argEcho = "echo arg:%1"
	}
	writeFakeExecutable(t, venvBin, "dailycheckin", []string{envEcho, argEcho})

	// ScriptResult 不再带整段输出（#159 修复 D 删掉了没人读的 Output），改从 onOutput 收集后断言。
	// 各次输出回调之间有先后（读协程排空之后 pumpAndWait 才返回），这里不需要加锁。
	var output strings.Builder
	result, _, err := RunCommand(
		`dailycheckin --flag`,
		config.C.Data.ScriptsDir,
		5,
		map[string]string{
			"DAIDAI_PYTHON_VERSION": pythonVersion,
			"DD_TEST_VALUE":         "ok",
		},
		1024,
		func(chunk string) { output.WriteString(chunk) },
	)
	if err != nil {
		t.Fatalf("run managed dependency command: %v", err)
	}
	if result.ReturnCode != 0 {
		t.Fatalf("expected return code 0, got %d output=%s", result.ReturnCode, output.String())
	}
	if !strings.Contains(output.String(), "daily:ok") {
		t.Fatalf("expected dependency command to receive task env, output=%q", output.String())
	}
	if !strings.Contains(output.String(), "arg:--flag") {
		t.Fatalf("expected dependency command to receive args, output=%q", output.String())
	}
}

func requireUsableBash(t *testing.T) {
	t.Helper()

	// 同 handler/script_runtime_test.go 的那份：Windows 上的 Git Bash 会把
	// 路径里的反斜杠当转义符吃掉，脚本里的相对重定向落不了盘，用例必失败。
	// 这些用例验的是 POSIX shell 行为，只在 Linux 上有意义。
	if runtime.GOOS == "windows" {
		t.Skip("windows 下的 bash 不提供等价的 POSIX 路径语义，该用例只在 Linux 有意义")
	}

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash unavailable: %v", err)
	}
	if err := exec.Command(bashPath, "--version").Run(); err != nil {
		t.Skipf("bash is present but not usable: %v", err)
	}
}

func TestHookScriptsReceiveTaskScriptArgs(t *testing.T) {
	testutil.SetupTestEnv(t)

	requireUsableBash(t)

	outputFile := filepath.Join(config.C.Data.ScriptsDir, "hook-args.out")
	hookPath := filepath.Join(config.C.Data.ScriptsDir, "task_before.sh")
	hookContent := []byte(`printf '%s|%s|%s' "$1" "$2" "$3" > hook-args.out` + "\n")
	if err := os.WriteFile(hookPath, hookContent, 0755); err != nil {
		t.Fatalf("write hook script: %v", err)
	}

	RunHookScript("task_before.sh", config.C.Data.ScriptsDir, nil, nil, "http://127.0.0.1:7890", "two words", "value3")

	content, err := os.ReadFile(outputFile)
	if err != nil {
		t.Fatalf("read hook args output: %v", err)
	}
	if got, want := string(content), "http://127.0.0.1:7890|two words|value3"; got != want {
		t.Fatalf("expected hook args %q, got %q", want, got)
	}
}

func TestRunHookScriptHandlesLargeEnvWithoutExecArgLimit(t *testing.T) {
	testutil.SetupTestEnv(t)

	requireUsableBash(t)

	outputFile := filepath.Join(config.C.Data.ScriptsDir, "hook-large-env.out")
	hookPath := filepath.Join(config.C.Data.ScriptsDir, "task_before.sh")
	hookContent := []byte(`printf '%s|%s|%s' "${#BIG_ENV}" "$1" "$2" > hook-large-env.out` + "\n")
	if err := os.WriteFile(hookPath, hookContent, 0755); err != nil {
		t.Fatalf("write hook script: %v", err)
	}

	RunHookScript(
		"task_before.sh",
		config.C.Data.ScriptsDir,
		map[string]string{"BIG_ENV": strings.Repeat("x", 3*1024*1024)},
		nil,
		"arg-one",
		"arg two",
	)

	content, err := os.ReadFile(outputFile)
	if err != nil {
		t.Fatalf("read hook output: %v", err)
	}
	if got, want := string(content), "3145728|arg-one|arg two"; got != want {
		t.Fatalf("expected large env and args %q, got %q", want, got)
	}
}

// desi / conc 的存在意义就是「只跑选中的账号」。如果它们仍然把全量 cookie 塞进
// 子进程环境，账号越多越容易撞上 execve 的 MAX_ARG_STRLEN，分批执行也就白分了。
func TestDesiAndConcNarrowEnvToSelectedAccounts(t *testing.T) {
	full := "cookie-one&cookie-two&cookie-three&cookie-four"
	envVars := map[string]string{
		"JD_COOKIE": full,
		"OTHER":     "keep-me",
	}

	desiPlan := &CommandExecutionPlan{Mode: commandModeDesi, EnvName: "JD_COOKIE", AccountSpec: "2 3"}
	desiEnv, err := applyCommandEnvOverrides(desiPlan, envVars)
	if err != nil {
		t.Fatalf("apply desi env overrides: %v", err)
	}
	if got, want := desiEnv["JD_COOKIE"], "cookie-two&cookie-three"; got != want {
		t.Fatalf("expected desi env narrowed to %q, got %q", want, got)
	}
	if desiEnv["OTHER"] != "keep-me" {
		t.Fatalf("expected unrelated env untouched, got %q", desiEnv["OTHER"])
	}
	if envVars["JD_COOKIE"] != full {
		t.Fatalf("expected source env map untouched, got %q", envVars["JD_COOKIE"])
	}

	concPlan := &CommandExecutionPlan{Mode: commandModeConc, EnvName: "JD_COOKIE", AccountSpec: "1-max"}
	selections, _, err := resolveTaskAccountSelections(envVars, concPlan.EnvName, concPlan.AccountSpec)
	if err != nil {
		t.Fatalf("resolve conc selections: %v", err)
	}
	if len(selections) != 4 {
		t.Fatalf("expected 4 conc selections, got %d", len(selections))
	}
	concEnv := applyConcurrentAccountEnv(concPlan, envVars, selections[2])
	if got, want := concEnv["JD_COOKIE"], "cookie-three"; got != want {
		t.Fatalf("expected conc env narrowed to %q, got %q", want, got)
	}
}

func TestResolveTaskAccountSelections(t *testing.T) {
	envVars := map[string]string{
		"JD_COOKIE": "a&b&c",
	}

	selections, _, err := resolveTaskAccountSelections(envVars, "JD_COOKIE", "1-2 3")
	if err != nil {
		t.Fatalf("resolve task account selections: %v", err)
	}

	got := make([]string, 0, len(selections))
	for _, selection := range selections {
		got = append(got, selection.Value)
	}

	if !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("unexpected selected values: %#v", got)
	}
}

func TestResolveTaskAccountSelectionsSupportsDoubleAmpersandSeparator(t *testing.T) {
	envVars := map[string]string{
		"JD_COOKIE": "pt_key=one&a=1&&pt_key=two&b=2",
	}

	selections, _, err := resolveTaskAccountSelections(envVars, "JD_COOKIE", "1-2")
	if err != nil {
		t.Fatalf("resolve task account selections with double ampersand: %v", err)
	}

	got := make([]string, 0, len(selections))
	for _, selection := range selections {
		got = append(got, selection.Value)
	}

	if !reflect.DeepEqual(got, []string{"pt_key=one&a=1", "pt_key=two&b=2"}) {
		t.Fatalf("unexpected selected values: %#v", got)
	}
}

func TestResolveTaskAccountSelectionsSupportsEscapedAmpersands(t *testing.T) {
	envVars := map[string]string{
		"JD_COOKIE": `pt_key=one\&a=1&pt_key=two\&b=2`,
	}

	selections, _, err := resolveTaskAccountSelections(envVars, "JD_COOKIE", "2")
	if err != nil {
		t.Fatalf("resolve task account selections with escaped ampersands: %v", err)
	}

	if len(selections) != 1 || selections[0].Value != "pt_key=two&b=2" {
		t.Fatalf("unexpected selected values: %#v", selections)
	}
}

func TestApplyCommandEnvOverridesForDesi(t *testing.T) {
	plan := &CommandExecutionPlan{
		Mode:        commandModeDesi,
		EnvName:     "JD_COOKIE",
		AccountSpec: "2-3",
	}
	envVars := map[string]string{
		"JD_COOKIE": "a&b&c",
	}

	overridden, err := applyCommandEnvOverrides(plan, envVars)
	if err != nil {
		t.Fatalf("apply designated env overrides: %v", err)
	}
	if overridden["JD_COOKIE"] != "b&c" {
		t.Fatalf("expected designated env values b&c, got %q", overridden["JD_COOKIE"])
	}
	if overridden["envParam"] != "JD_COOKIE" {
		t.Fatalf("expected envParam JD_COOKIE, got %q", overridden["envParam"])
	}
	if overridden["numParam"] != "2 3" {
		t.Fatalf("expected numParam '2 3', got %q", overridden["numParam"])
	}
}

func TestApplyCommandEnvOverridesForDesiPreservesAmpersandsInSelectedValues(t *testing.T) {
	plan := &CommandExecutionPlan{
		Mode:        commandModeDesi,
		EnvName:     "JD_COOKIE",
		AccountSpec: "1-2",
	}
	envVars := map[string]string{
		"JD_COOKIE": "pt_key=one&a=1&&pt_key=two&b=2",
	}

	overridden, err := applyCommandEnvOverrides(plan, envVars)
	if err != nil {
		t.Fatalf("apply designated env overrides with ampersands: %v", err)
	}
	if overridden["JD_COOKIE"] != "pt_key=one&a=1&&pt_key=two&b=2" {
		t.Fatalf("expected designated env values to preserve embedded ampersands, got %q", overridden["JD_COOKIE"])
	}
}
