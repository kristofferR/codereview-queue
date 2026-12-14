//go:build !darwin && !linux

package main

import (
	"errors"
	"os"
)

func lockFixer(string) (*os.File, error) {
	return nil, errors.New("unattended fixes require Linux or macOS")
}
