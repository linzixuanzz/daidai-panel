//go:build linux

package service

import "syscall"

// getLinuxDisk 量数据目录所在文件系统的总量 / 已用 / 可用（字节），与 df 的三列同义。
//
// 为什么不再调 df（#206）：安卓（Termux）自带的 df 不认 -B1，三个数全成了 0；
// 而且安卓的 / 是只读的小根分区，面板真正写数据的是数据目录那块盘，口径也和 Windows 对齐。
func getLinuxDisk(dataDir string) (total, used, free uint64) {
	// 数据目录为空、还没建好或所在文件系统不报容量时，退回量根分区；都拿不到就保持 0。
	for _, path := range []string{dataDir, "/"} {
		if path == "" {
			continue
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(path, &st); err != nil {
			continue
		}

		// 这些字段在各架构上的整数类型不同（386 / arm 的块大小是 32 位），先统一转 uint64 再乘，免得溢出。
		blockSize := uint64(st.Frsize)
		if blockSize == 0 {
			blockSize = uint64(st.Bsize)
		}
		blocks, bfree := uint64(st.Blocks), uint64(st.Bfree)
		if blocks == 0 || blockSize == 0 {
			continue
		}

		total = blocks * blockSize
		// 个别文件系统会报出空闲块多于总块数，此时已用按 0 算，别让无符号减法下溢。
		if blocks > bfree {
			used = (blocks - bfree) * blockSize
		}
		free = uint64(st.Bavail) * blockSize
		return total, used, free
	}
	return 0, 0, 0
}
