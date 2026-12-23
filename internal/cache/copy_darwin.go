package cache

import "golang.org/x/sys/unix"

func clone(src, dst string) error { return unix.Clonefile(src, dst, 0) }
