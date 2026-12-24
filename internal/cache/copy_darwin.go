package cache

import "golang.org/x/sys/unix"

func clone(src, dst string) error { return unix.Clonefile(src, dst, 0) }

func exchange(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }
