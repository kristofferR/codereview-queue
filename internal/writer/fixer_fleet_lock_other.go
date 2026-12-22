//go:build !linux && !darwin

package writer

import "errors"

func checkFixerLock(string) error {
	return errors.New("unattended fixes require Linux or macOS")
}
