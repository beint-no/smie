package maven

import (
	"os"
	"path/filepath"
	"syscall"
)

// LockFile takes an exclusive lock that other processes respect. The system releases it when this process ends.
func LockFile(path string) (unlock func(), err error) {
	unlock, _, err = lockFile(path, syscall.LOCK_EX)
	return unlock, err
}

// TryLockFile is LockFile, but reports false when another process holds the lock.
func TryLockFile(path string) (unlock func(), ok bool, err error) {
	return lockFile(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

func lockFile(path string, how int) (func(), bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() { f.Close() }, true, nil
}
