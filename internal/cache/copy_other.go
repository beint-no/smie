//go:build !darwin

package cache

import "os"

func cowCopy(src, dst string) error {
	_ = os.Remove(dst)
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	return copyFileFallback(src, dst)
}
