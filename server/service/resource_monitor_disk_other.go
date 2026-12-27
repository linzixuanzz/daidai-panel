//go:build !linux

package service

// getLinuxDisk 在非 Linux 上只是让 resource_monitor.go 的共享调用点能编译通过：
// syscall.Statfs_t 在 Windows 上不存在，Windows 的磁盘数据由 resource_monitor_windows.go 采集。
func getLinuxDisk(dataDir string) (total, used, free uint64) {
	return 0, 0, 0
}
