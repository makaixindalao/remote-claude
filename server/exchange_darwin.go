package main

import "golang.org/x/sys/unix"

// exchangeAtomic 原子交换两个路径上的内容（文件、目录、软链都行）
func exchangeAtomic(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }
