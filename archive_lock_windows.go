package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	lockfileFailImmediately               = 0x00000001
	lockfileExclusiveLock                 = 0x00000002
	errorLockViolation      syscall.Errno = 33
)

var lockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

func lockArchiveFile(file *os.File) error {
	// A zero offset and a one-byte length let every process lock the same
	// region, including when the lock file is empty.
	var offset syscall.Overlapped
	locked, _, err := lockFileEx.Call(
		file.Fd(), lockfileExclusiveLock|lockfileFailImmediately, 0, 1, 0,
		uintptr(unsafe.Pointer(&offset)),
	)
	runtime.KeepAlive(file)
	if locked != 0 {
		return nil
	}
	if errors.Is(err, errorLockViolation) {
		return errors.New("archive is already in use")
	}
	return fmt.Errorf("could not lock archive: %w", err)
}
