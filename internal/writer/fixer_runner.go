package writer

import (
	"context"
	"errors"
	"runtime"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

func (f fixer) beforeClaim(ctx context.Context, d v3.Decision) error {
	if f.Runner() != "codex" || d.Work != nil && !d.Work.Acknowledged {
		return nil // a lost login must not prevent publication recovery
	}
	if err := autofix.CheckSources(d); err != nil {
		return err
	}
	if _, _, err := autofix.CommitAuthor(); err != nil {
		return err
	}
	return autofix.CheckCodex(ctx)
}

func (f fixer) validateRunner() error {
	switch f.Runner() {
	case "t3":
		return f.model.Validate()
	case "codex":
		if runtime.GOOS != "linux" {
			return errors.New("the isolated codex runner requires Linux")
		}
		if f.validator != "" && f.validator != autofix.OnGitHub && !autofix.IsValidationProfile(f.validator) {
			return errors.New("codex publication requires a repository-specific JSON validation profile, or checks")
		}
		return f.model.ValidateCodex()
	default:
		return errors.New("runner must be t3 or codex")
	}
}
