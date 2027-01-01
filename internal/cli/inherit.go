package cli

import (
	"os"
	"strconv"
	"syscall"
)

// keepFilesFromChildren stops programs started later from inheriting files the caller of Smie has open. A server that
// outlives the build would otherwise hold a deployment script's lock.
func keepFilesFromChildren() {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return
	}
	for _, e := range entries {
		if fd, err := strconv.Atoi(e.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
}
