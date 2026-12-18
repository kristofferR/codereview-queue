package autofix

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// ManagedBranch applies the additional branch constraints for automatic work.
func ManagedBranch(p v3.Pull) bool {
	if !p.ManagedHead || p.HeadRepo != p.Repo || p.ObservationOnly || p.Draft || p.Closed || p.Behind ||
		p.ReviewBlocked || p.SkipReason != "" || p.Merge != "ready" && p.Merge != "fix" ||
		!v3.ValidRepo(p.Repo) || !fullSHA.MatchString(p.Head) || !fullSHA.MatchString(p.BaseHead) ||
		p.DefaultBranch == "" || p.BaseBranch == "" || p.Branch == "" || p.Branch == p.DefaultBranch || p.Branch == p.BaseBranch {
		return false
	}
	for _, check := range p.Checks {
		if check.State != "pass" && check.State != "fail" {
			return false
		}
	}
	return true
}

// A path can be replaced and restored between two checks. Hash exactly
// the stream copied to the private executable that will run.
type Validator struct{ Path, ID string }

func ValidatorID(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	return copyValidator(path, io.Discard)
}

func copyValidator(path string, to io.Writer) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("validation needs an absolute executable path")
	}
	if _, err := exec.LookPath(path); err != nil {
		return "", errors.New("validation needs an executable program")
	}
	program, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer program.Close()
	info, err := program.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || info.Mode().Perm()&0022 != 0 {
		return "", errors.New("validation program must be executable and not writable by group or others")
	}
	h := sha256.New()
	if _, err = io.Copy(io.MultiWriter(to, h), program); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%x", path, h.Sum(nil)), nil
}

func (v Validator) prepare(dir string) (string, error) {
	path := filepath.Join(dir, "validator")
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0500)
	if err != nil {
		return "", err
	}
	id, err := copyValidator(v.Path, out)
	if err = errors.Join(err, out.Close()); err != nil {
		return "", err
	}
	if id != v.ID {
		return "", errors.New("validator bytes do not match the approved program")
	}
	return path, nil
}

// Never run credentialed Git in a checkout the worker has used. Both fetch
// and push use a fresh bare store with no inherited config or remote.
func githubGit(ctx context.Context, dir string, p v3.Pull, commit string) error {
	if !ManagedBranch(p) {
		return errors.New("fix requires an administered same-repository PR branch with a verified base")
	}
	if _, err := run(ctx, dir, nil, "git", "check-ref-format", "refs/heads/"+p.Branch); err != nil {
		return errors.New("invalid pull request branch")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	args := []string{"-c", "credential.helper=", "-c", "credential.https://github.com.helper=!gh auth git-credential",
		"-c", "http.followRedirects=false", "-c", "transfer.fsckObjects=true", "--git-dir=objects.git"}
	operation, refspec := "fetch", "refs/heads/"+p.Branch+":refs/crq/base"
	if commit == "" {
		args = append(args, "fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules")
	} else if fullSHA.MatchString(commit) {
		operation, refspec = "push", commit+":refs/heads/"+p.Branch
		args = append(args, "push", "--quiet", "--no-follow-tags", "--recurse-submodules=no")
	} else {
		return errors.New("publication requires the full commit SHA")
	}
	args = append(args, "--", "https://github.com/"+p.Repo+".git", refspec)
	cmd := command(ctx, dir, nil, "git", args...)
	for i, kv := range cmd.Env {
		if strings.HasPrefix(kv, "GIT_ALLOW_PROTOCOL=") {
			cmd.Env[i] = "GIT_ALLOW_PROTOCOL=https"
		}
	}
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "GH_TOKEN", "GITHUB_TOKEN", "GH_CONFIG_DIR"} {
		if val, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+val)
		}
	}
	cmd.Env = append(cmd.Env, "GH_PROMPT_DISABLED=1", "CRQ_EXPECT_REF=refs/heads/"+p.Branch, "CRQ_EXPECT_HEAD="+p.Head, "CRQ_EXPECT_COMMIT="+commit)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("GitHub %s was not confirmed, inspect the branch and receipt: %w", operation, err)
	}
	return nil
}

func (c Checkout) PrepareRemote(ctx context.Context, p v3.Pull) error {
	return c.prepare(ctx, p.Head, func() error {
		return githubGit(ctx, c.root, p, "")
	})
}

// Git compares this advertised value again inside the remote ref transaction.
// An ordinary fast-forward push alone could recreate a deleted branch or
// overwrite a deliberate rewind to an ancestor. Neither is a valid handoff.
const requireExpectedTip = `#!/bin/sh
set -eu
read -r src proposed dst old
test "$dst" = "$CRQ_EXPECT_REF"
test "$old" = "$CRQ_EXPECT_HEAD"
test "$proposed" = "$CRQ_EXPECT_COMMIT"
if read -r extra; then exit 1; fi
`

func (c Checkout) VerifyResult(ctx context.Context, w v3.Work) error {
	result, err := c.Inspect(ctx, w.Head)
	if err != nil || result.Dirty || result.Commit != w.Commit {
		return errors.New("checkout changed after T3 completed")
	}
	if busy, err := c.Busy(ctx); err != nil || busy {
		return errors.New("cannot verify checkout is idle")
	}
	return nil
}

// Publish tests the proposed commit in a disposable checkout. Never inherit
// a worker-provided credential helper, hook, URL rewrite or validation script.
// The writer verifies ownership and refreshes the PR after all slow checks.
func (c Checkout) Publish(ctx context.Context, p v3.Pull, w v3.Work, validator Validator, authorize func(context.Context) (time.Time, error)) error {
	if !ManagedBranch(p) || p.Target != w.Target || p.BaseHead != w.BaseHead || p.Stack != w.Stack || p.Branch != w.Branch || p.BaseBranch != w.BaseBranch ||
		w.Phase != "finished" || w.Acknowledged || w.Pushed || w.Dirty || w.CancelRequested ||
		w.Runner != "t3" || !fullSHA.MatchString(w.Commit) || w.Commit == w.Head || authorize == nil || validator.ID == "" || !filepath.IsAbs(validator.Path) {
		return errors.New("publication needs an owned, finished T3 commit and an absolute validation program")
	}
	if err := c.VerifyResult(ctx, w); err != nil {
		return err
	}
	temp, err := os.MkdirTemp("", "crq-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	staged, err := Local(temp, w.Receipt)
	if err != nil {
		return err
	}
	if err := staged.Prepare(ctx, filepath.Join(c.root, "objects.git"), w.Commit); err != nil {
		return err
	}
	if _, err := staged.git(ctx, "merge-base", "--is-ancestor", w.Head, w.Commit); err != nil {
		return errors.New("proposed commit does not descend from the assigned head")
	}
	changes, err := staged.git(ctx, "diff", "--shortstat", w.Head, w.Commit, "--")
	if err != nil || changes == "" {
		return errors.New("no changes to publish")
	}
	validation, stop := context.WithTimeout(ctx, 30*time.Minute)
	defer stop()
	// Only run a trusted operator program. A private home limits inherited
	// configuration. Isolation of repository code belongs to the validator.
	validate, err := validator.prepare(temp)
	if err != nil {
		return err
	}
	cmd := command(validation, staged.Path, nil, validate)
	cmd.Env = []string{"HOME=" + temp, "PATH=" + os.Getenv("PATH"), "PWD=" + staged.Path, "TMPDIR=" + temp,
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ALLOW_PROTOCOL=file",
		"CRQ_BASE=" + w.Head, "CRQ_COMMIT=" + w.Commit, "CRQ_REPO=" + p.Repo, fmt.Sprintf("CRQ_PR=%d", p.PR)}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("validation failed, keeping the local commit: %w", err)
	}
	if err := staged.Ready(ctx, w.Commit); err != nil {
		return fmt.Errorf("validation modified the candidate: %w", err)
	}
	// Validation itself can edit configuration. Copy objects without credentials
	// once more, into a store used only to send this exact refspec.
	send, err := os.MkdirTemp("", "crq-send-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(send)
	if _, err := run(ctx, send, nil, "git", "init", "--bare", "--template=", "-q", "objects.git"); err != nil {
		return err
	}
	if _, err := run(ctx, send, nil, "git", "--git-dir=objects.git", "-c", "fetch.fsckObjects=true", "fetch", "-q", "--no-recurse-submodules", "--no-tags", "--update-shallow", "--", filepath.Join(c.root, "objects.git"), w.Commit+":refs/crq/candidate"); err != nil {
		return err
	}
	hooks := filepath.Join(send, "objects.git", "hooks")
	if err := os.MkdirAll(hooks, 0700); err != nil {
		return err
	}
	hook := filepath.Join(hooks, "pre-push")
	if err := os.WriteFile(hook, []byte(requireExpectedTip), 0700); err != nil {
		return err
	}
	// Git silently skips a non-executable hook, including on noexec mounts.
	if _, err := exec.LookPath(hook); err != nil {
		return errors.New("the remote tip check must be executable before publication")
	}
	if err := c.VerifyResult(ctx, w); err != nil {
		return err
	}
	// Bound the grant by both clocks, even when the control socket is
	// forwarded. A lease that cannot cover startup must never launch Git.
	cutoff := time.Now().Add(v3.PublishLease)
	until, err := authorize(ctx)
	if err != nil {
		return err
	}
	if until.Before(cutoff) {
		cutoff = until
	}
	push, cancel := context.WithDeadline(ctx, cutoff.Add(-10*time.Second))
	defer cancel()
	if push.Err() != nil {
		return errors.New("publication grant missing or expired, retaining the receipt")
	}
	return githubGit(push, send, p, w.Commit)
}
