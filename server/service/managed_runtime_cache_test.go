package service

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"daidai-panel/testutil"
)

// makeFakeVenvFingerprintable 给假 venv 补上指纹要看的文件（pyvenv.cfg、site-packages/pip），返回 bin 目录。
func makeFakeVenvFingerprintable(t *testing.T) string {
	t.Helper()
	venvDir := ManagedPythonVenvDir("3.12")
	pipDir := filepath.Join(venvDir, "lib", "python3.12", "site-packages", "pip")
	if err := os.MkdirAll(pipDir, 0o755); err != nil {
		t.Fatalf("mkdir pip package: %v", err)
	}
	for _, path := range []string{filepath.Join(venvDir, "pyvenv.cfg"), filepath.Join(pipDir, "__init__.py")} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	return filepath.Join(venvDir, "bin")
}

// 体检缓存：第二次 0 子进程；关键文件变化、过期、被清除后都重新完整体检。
func TestManagedPythonVenvHealthCache(t *testing.T) {
	testutil.SetupTestEnv(t)
	execLog := writeFakeManagedVenv(t, nil, "")
	venvBin := makeFakeVenvFingerprintable(t)
	venvDir := ManagedPythonVenvDir("3.12")

	expectCalls := func(step string, want int) {
		t.Helper()
		if err := os.WriteFile(execLog, nil, 0o644); err != nil {
			t.Fatalf("reset exec log: %v", err)
		}
		if got := ResolveManagedPythonBinaryForPythonVersion("3.12"); got != filepath.Join(venvBin, "python") {
			t.Fatalf("%s: 应解析到 venv 的 python，实际 %q", step, got)
		}
		if calls := readFakeVenvExecLog(t, execLog); len(calls) != want {
			t.Fatalf("%s: 应起 %d 个子进程，实际 %d 个：%v", step, want, len(calls), calls)
		}
	}
	touch := func(path string) {
		t.Helper()
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatalf("touch %s: %v", path, err)
		}
	}

	expectCalls("首次", 2)
	expectCalls("第二次走缓存", 0)

	for _, path := range []string{
		filepath.Join(venvBin, "python"),
		filepath.Join(venvBin, "pip3"),
		filepath.Join(venvDir, "pyvenv.cfg"),
		filepath.Join(venvDir, "lib", "python3.12", "site-packages", "pip", "__init__.py"),
	} {
		touch(path)
		expectCalls("改动 "+filepath.Base(path), 2)
		expectCalls("改动后再次走缓存", 0)
	}

	// pip3 被删：退到 pip，指纹变了要重查
	if err := os.Remove(filepath.Join(venvBin, "pip3")); err != nil {
		t.Fatalf("remove pip3: %v", err)
	}
	expectCalls("删除 pip3", 2)

	// python 是软链时跟随到目标：目标变了也要重查
	target := filepath.Join(t.TempDir(), "python-real")
	if err := os.Rename(filepath.Join(venvBin, "python"), target); err != nil {
		t.Fatalf("move python: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(venvBin, "python")); err != nil {
		t.Fatalf("symlink python: %v", err)
	}
	expectCalls("换成软链", 2)
	expectCalls("软链走缓存", 0)
	touch(target)
	expectCalls("软链目标变化", 2)

	originalTTL := managedPythonVenvHealthTTL
	managedPythonVenvHealthTTL = 0
	expectCalls("过期", 2)
	managedPythonVenvHealthTTL = originalTTL
	expectCalls("恢复有效期后走缓存", 0)

	forgetManagedPythonVenvHealth(venvDir)
	expectCalls("清除后", 2)

	// site-packages 里的 pip 包没了：指纹取不出来，不许用缓存
	if err := os.RemoveAll(filepath.Join(venvDir, "lib", "python3.12", "site-packages", "pip")); err != nil {
		t.Fatalf("remove pip package: %v", err)
	}
	expectCalls("缺 pip 包", 2)
	expectCalls("缺 pip 包时不缓存", 2)
}

// 并发取用体检缓存（配合 -race）：都要拿到同一个健康的 python。
func TestManagedPythonVenvHealthCacheConcurrent(t *testing.T) {
	testutil.SetupTestEnv(t)
	writeFakeManagedVenv(t, nil, "")
	want := filepath.Join(makeFakeVenvFingerprintable(t), "python")

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%4 == 0 {
				forgetManagedPythonVenvHealth(ManagedPythonVenvDir("3.12"))
			}
			if got := ResolveManagedPythonBinaryForPythonVersion("3.12"); got != want {
				t.Errorf("应解析到 %s，实际 %q", want, got)
			}
		}(i)
	}
	wg.Wait()
}

func newNodeModulesLinkDirs(t *testing.T) (workDir, managed, link string) {
	t.Helper()
	workDir, managed = t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(managed, "marker"), []byte("ok"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	return workDir, managed, filepath.Join(workDir, "node_modules")
}

// 同目录多个任务并发：只要自己还没用完，链接就必须在；全部用完才删，且不留登记。
func TestManagedNodeModulesLinkSharedByConcurrentTasks(t *testing.T) {
	workDir, managed, link := newNodeModulesLinkDirs(t)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			release := ensureManagedNodeModulesAccess(workDir, managed)
			time.Sleep(time.Duration(i%5) * 5 * time.Millisecond)
			if _, err := os.Stat(filepath.Join(link, "marker")); err != nil {
				t.Errorf("任务 %d 还没结束，node_modules 链接就没了: %v", i, err)
			}
			release()
			release() // 重复清理不能多减计数
		}(i)
	}
	wg.Wait()

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("全部任务结束后链接应被删掉，实际 %v", err)
	}
	if len(managedNodeModulesLinks) != 0 {
		t.Fatalf("登记应清空，实际剩 %d 条", len(managedNodeModulesLinks))
	}
}

// 用户自带的 node_modules 不碰：一开始就有的不动，运行中被换成真实目录的也不删。
func TestManagedNodeModulesLinkKeepsUserDirectory(t *testing.T) {
	workDir, managed, link := newNodeModulesLinkDirs(t)

	if err := os.Mkdir(link, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	ensureManagedNodeModulesAccess(workDir, managed)()
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("用户自带的 node_modules 被删了: %v", err)
	}

	if err := os.Remove(link); err != nil {
		t.Fatalf("remove: %v", err)
	}
	release := ensureManagedNodeModulesAccess(workDir, managed)
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if err := os.Mkdir(link, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	release()
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("运行中换上的 node_modules 被删了: %v", err)
	}
}
