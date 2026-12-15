//go:build !linux && !darwin

package main

import "errors"

func checkFixerLock(string) error {
	return errors.New("unattended fixes require Linux or macOS")
}
