//go:build darwin

package cache

import (
	"os"

	"golang.org/x/sys/unix"
)

// cowCopy attempts an APFS zero-copy clonefile, falling back to hardlink or io.Copy.
func cowCopy(src, dst string) error {
	_ = os.Remove(dst)
	if err := unix.Clonefile(src, dst, 0); err == nil {
		return nil
	}
	return copyFileFallback(src, dst)
}
