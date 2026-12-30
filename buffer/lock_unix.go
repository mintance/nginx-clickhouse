//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package buffer

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// lockDir makes sure that only one process uses the buffer in dir. The system
// releases the lock when the process ends, also after a crash.
func lockDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		f.Close()
		return nil, ErrBufferInUse
	}
	// Other errors mean that the file system has no locks. The buffer worked
	// there before locks were added, so go on without one.
	return f, nil
}
