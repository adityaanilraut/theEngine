//go:build unix

package filelock

import (
	"errors"
	"os"
	"syscall"
)

// Try takes a nonblocking exclusive lock until f is closed.
func Try(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrBusy
	}
	return err
}
