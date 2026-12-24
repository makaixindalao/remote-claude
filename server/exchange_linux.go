package main

import "golang.org/x/sys/unix"

// exchangeAtomic 原子交换两个路径上的内容（文件、目录、软链都行）
func exchangeAtomic(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}
