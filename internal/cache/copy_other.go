//go:build !darwin

package cache

import (
	"os"

	"golang.org/x/sys/unix"
)

func clone(src, dst string) error { return os.Link(src, dst) }

func exchange(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}
