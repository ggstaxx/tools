//go:build windows

package cachelock

import (
	"errors"
	"os"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	lockFileEx   = kernel32.NewProc("LockFileEx")
	unlockFileEx = kernel32.NewProc("UnlockFileEx")
)

func tryLock(f *os.File) (bool, error) {
	const (
		exclusive       = 2
		failImmediately = 1
		lockViolation   = syscall.Errno(33)
	)
	var offset syscall.Overlapped
	r, _, err := lockFileEx.Call(f.Fd(), exclusive|failImmediately, 0, 1, 0, uintptr(unsafe.Pointer(&offset)))
	if r != 0 {
		return true, nil
	}
	if err == lockViolation {
		return false, nil
	}
	return false, err
}

func unlock(f *os.File) {
	var offset syscall.Overlapped
	unlockFileEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&offset)))
}

func rename(from, to string) error {
	const sharingViolation = syscall.Errno(32)
	for i := 0; ; i++ {
		err := os.Rename(from, to)
		if i >= 5 || !(errors.Is(err, sharingViolation) || errors.Is(err, syscall.ERROR_ACCESS_DENIED)) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}
