//go:build darwin || linux

package writer

import (
	"errors"
	"os"
	"syscall"
	"time"
)

func lockFixer(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0) {
		err = errors.New("fixer lock must be an owner-only regular file")
	}
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		for range 10 { // somebody may only be looking whether there is one
			if !errors.Is(err, syscall.EWOULDBLOCK) {
				break
			}
			time.Sleep(10 * time.Millisecond)
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		}
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = errHasFixer
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
