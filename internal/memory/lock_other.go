//go:build !unix

package memory

import (
	"errors"
	"os"
)

var errNoLock = errors.New("memory needs file locking, which angreal provides on Unix systems only")

func flock(*os.File, bool) error { return errNoLock }

func funlock(*os.File) error { return errNoLock }
