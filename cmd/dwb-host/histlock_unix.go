//go:build !windows

package main

import (
	"errors"
	"os"
	"syscall"
)

// tryLockFile takes an exclusive, non-blocking OS lock on f. It belongs to
// the open file and is dropped by the OS when the process dies.
func tryLockFile(f *os.File) (busy bool, err error) {
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}
