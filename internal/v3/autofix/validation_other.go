//go:build !linux

package autofix

import (
	"context"
	"errors"
)

func (validationProfile) checkHost() error {
	return errors.New("isolated JSON validation requires Linux with Bubblewrap")
}

func (p validationProfile) run(context.Context, string, []string) error {
	return p.checkHost()
}
