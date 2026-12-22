//go:build !linux && !darwin

package journal

import (
	"errors"
	"os"
)

func openLocked(string) (*os.File, error) {
	return nil, errors.New("the single-writer journal requires Linux or macOS")
}

func lock(*os.File) error { return errors.New("the single-writer journal requires Linux or macOS") }

var errBusy = errors.New("journal already has a writer")
