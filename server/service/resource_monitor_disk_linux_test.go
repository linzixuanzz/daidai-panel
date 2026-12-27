//go:build linux

package service

import (
	"path/filepath"
	"testing"
)

func TestGetLinuxDiskMeasuresDataDir(t *testing.T) {
	total, used, free := getLinuxDisk(t.TempDir())
	if total == 0 {
		t.Fatal("数据目录所在文件系统的总量不应为 0")
	}
	if used > total || free > total {
		t.Fatalf("已用 / 可用不应超过总量: total=%d used=%d free=%d", total, used, free)
	}
}

// 数据目录为空或不存在时退回量根分区，不能像 #206 那样显示 0 B / 0 B。
func TestGetLinuxDiskFallsBackToRoot(t *testing.T) {
	rootTotal, _, _ := getLinuxDisk("/")
	if rootTotal == 0 {
		t.Fatal("根分区总量不应为 0")
	}
	for _, dir := range []string{"", filepath.Join(t.TempDir(), "not-exist")} {
		// 只比总量：已用 / 可用会随其它进程写盘变化。
		if total, _, _ := getLinuxDisk(dir); total != rootTotal {
			t.Fatalf("路径 %q 应退回根分区: got total=%d want %d", dir, total, rootTotal)
		}
	}
}
