//go:build unix

package memory

import (
	"errors"
	"os"
	"syscall"
)

// flock takes an advisory lock on f, waiting for it, and retries where a
// signal interrupts the wait.
func flock(f *os.File, exclusive bool) error {
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	for {
		err := syscall.Flock(int(f.Fd()), how) //nolint:gosec // G115: a file descriptor fits in an int
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func funlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:gosec // G115: a file descriptor fits in an int
}
