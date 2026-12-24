package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestChildrenDoNotInheritFilesOfTheCaller(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "deploy.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// A copy without close-on-exec is what a shell's `exec 9>file` leaves behind.
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	inherited := func() bool {
		cmd := exec.Command("sh", "-c", "find /dev/fd/ -follow -samefile \"$0\" 2>/dev/null | grep -q .", f.Name())
		return cmd.Run() == nil
	}
	if !inherited() {
		t.Skip("cannot tell which files a child has open")
	}
	keepFilesFromChildren()
	if inherited() {
		t.Error("a child still has the file open")
	}
}
