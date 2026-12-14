//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
)

func lockArchiveFile(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		runtime.KeepAlive(file)
		switch err {
		case nil:
			return nil
		case syscall.EWOULDBLOCK:
			return errors.New("archive is already in use")
		case syscall.EINTR:
			continue
		default:
			return fmt.Errorf("could not lock archive: %w", err)
		}
	}
}
