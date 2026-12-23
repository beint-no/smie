//go:build !darwin

package cache

import "os"

func clone(src, dst string) error { return os.Link(src, dst) }
