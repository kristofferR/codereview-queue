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
		p.ReviewBlocked || p.SkipReason != "" || !p.MayBeFixed() ||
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

// OnGitHub stands in place of a validator's path. The owner of the machine
// leaves it to the pull request's own checks whether a fix is right.
const OnGitHub = "checks"

// What a push must never decide by itself, so somebody has to look.
var ErrSensitive = errors.New("sensitive files changed, retain this commit for manual review")

// A path can be replaced and restored between two checks. Hash exactly
// the stream copied to the private executable that will run.
type Validator struct{ Path, ID string }

func ValidatorID(path string) (string, error) {
	if path == "" || path == OnGitHub {
		return path, nil
	}
	if IsValidationProfile(path) {
		_, id, err := readProfile(path, "")
		return id, err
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

type remoteBranch struct{ repo, branch, head string }

// A stack fetch brings both advertised branches into one private bare store.
// Each push names exactly one destination, guarded by requireExpectedTip.
func (b remoteBranch) transfer(ctx context.Context, dir, parent, commit string) error {
	if !v3.ValidRepo(b.repo) || b.branch == "" || !fullSHA.MatchString(b.head) || parent != "" && (parent == b.branch || commit != "") {
		return errors.New("invalid PR transfer")
	}
	for _, name := range []string{b.branch, parent} {
		if name != "" {
			if _, err := run(ctx, dir, nil, "git", "check-ref-format", "refs/heads/"+name); err != nil {
				return errors.New("invalid pull request branch")
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	args := []string{"-c", "credential.helper=", "-c", "credential.https://github.com.helper=!gh auth git-credential",
		"-c", "http.followRedirects=false", "-c", "transfer.fsckObjects=true", "--git-dir=objects.git"}
	operation, refspec := "fetch", "refs/heads/"+b.branch+":refs/crq/base"
	if commit == "" {
		depth := "--depth=1"
		if parent != "" {
			depth = "--depth=260" // each stack layer can span up to 128 commits
		}
		args = append(args, "fetch", "--quiet", depth, "--no-tags", "--no-recurse-submodules")
	} else if fullSHA.MatchString(commit) {
		operation, refspec = "push", commit+":refs/heads/"+b.branch
		args = append(args, "push", "--quiet", "--no-follow-tags", "--recurse-submodules=no")
	} else {
		return errors.New("publication requires the full commit SHA")
	}
	args = append(args, "--", "https://github.com/"+b.repo+".git", refspec)
	if parent != "" {
		args = append(args, "refs/heads/"+parent+":refs/crq/parent")
	}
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
	cmd.Env = append(cmd.Env, "GH_PROMPT_DISABLED=1", "CRQ_EXPECT_REF=refs/heads/"+b.branch, "CRQ_EXPECT_HEAD="+b.head, "CRQ_EXPECT_COMMIT="+commit)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("GitHub %s was not confirmed, inspect the branch and receipt: %w", operation, err)
	}
	return nil
}

func (c Checkout) PrepareRemote(ctx context.Context, p v3.Pull) error {
	if !ManagedBranch(p) {
		return errors.New("fix requires an administered same-repository PR branch with a verified base")
	}
	return c.prepare(ctx, p.Head, func() error {
		return (remoteBranch{p.Repo, p.Branch, p.Head}).transfer(ctx, c.root, "", "")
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
	if !c.matches(w) {
		return errors.New("checkout does not match the publication receipt")
	}
	result, err := c.Inspect(ctx, w.Head)
	if err != nil || result.Dirty || result.Commit != w.Commit {
		return errors.New("checkout changed after the worker completed")
	}
	if busy, err := c.Busy(ctx); err != nil || busy {
		return errors.New("cannot verify checkout is idle")
	}
	return nil
}

// Inspect the entire range, including merge commits and files deleted or
// renamed away before the final tree. Never log candidate-controlled names.
func (c Checkout) checkPublishPaths(ctx context.Context, base, head string) error {
	args := []string{"log", "--full-history", "--format=%H", "-1", "--no-renames", "--ignore-submodules=none",
		"--diff-merges=first-parent", base + ".." + head, "--"}
	for _, pattern := range []string{
		".github/**", ".circleci/**", ".buildkite/**", ".gitlab-ci.yml", "Jenkinsfile", "azure-pipelines.yml",
		"bitbucket-pipelines.yml", ".travis.yml", ".drone.yml", ".woodpecker/**", ".woodpecker.yml", "appveyor.yml",
		".gitmodules", ".gitattributes", ".gitconfig", "CODEOWNERS", "AGENTS.md", "CLAUDE.md",
		".crq/**", ".t3/**", ".codex/**", ".claude/**", ".env", ".env.*", ".npmrc", ".yarnrc*",
		"*.pem", "*.key", "*.p12", "*.pfx", "id_rsa", "id_ed25519", "credentials.json", "secrets.*",
	} {
		args = append(args, ":(glob,icase)**/"+pattern)
	}
	found, err := c.git(ctx, args...)
	if err != nil {
		return fmt.Errorf("check sensitive paths: %w", err)
	}
	if found != "" {
		return ErrSensitive
	}
	return nil
}

// Publish tests the proposed commit in a disposable checkout. Never inherit
// a worker-provided credential helper, hook, URL rewrite or validation script.
// The writer verifies ownership and refreshes the PR after all slow checks.
func (c Checkout) Publish(ctx context.Context, p v3.Pull, w v3.Work, validator Validator, authorize func(context.Context) (time.Time, error)) error {
	if !ManagedBranch(p) || p.Target != w.Target || p.BaseHead != w.BaseHead || p.Stack != w.Stack || p.Branch != w.Branch || p.BaseBranch != w.BaseBranch ||
		w.Phase != "finished" || w.Acknowledged || w.Pushed || w.Dirty || w.CancelRequested ||
		!v3.AutomatedRunner(w.Runner) || !fullSHA.MatchString(w.Commit) || w.Commit == w.Head || authorize == nil || validator.ID == "" || !filepath.IsAbs(validator.Path) && validator.Path != OnGitHub {
		return errors.New("publication needs an owned, finished worker commit and an absolute validator path")
	}
	if w.Runner == "codex" && !IsValidationProfile(validator.Path) && validator.Path != OnGitHub {
		return errors.New("Codex publication requires an isolated validation profile")
	}
	if validator.Path == OnGitHub && !p.Tested() {
		return errors.New("this pull request has no checks on GitHub that could tell whether the fix is right")
	}
	if err := c.VerifyResult(ctx, w); err != nil {
		return err
	}
	return validateAndSend(ctx, c.Log, filepath.Join(c.root, "objects.git"), remoteBranch{p.Repo, p.Branch, p.Head}, w, validator, func(ctx context.Context) (time.Time, error) {
		if err := c.VerifyResult(ctx, w); err != nil {
			return time.Time{}, err
		}
		return authorize(ctx)
	})
}

func validateAndSend(ctx context.Context, log *Log, source string, dest remoteBranch, w v3.Work, validator Validator, authorize func(context.Context) (time.Time, error)) error {
	temp, err := os.MkdirTemp("", "crq-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	staged, err := Local(temp, w.Receipt)
	if err != nil {
		return err
	}
	staged.Log = log
	if err := staged.Prepare(ctx, source, w.Commit); err != nil {
		return err
	}
	if _, err := staged.git(ctx, "merge-base", "--is-ancestor", w.Head, w.Commit); err != nil {
		return errors.New("proposed commit does not descend from the assigned head")
	}
	changes, err := staged.git(ctx, "diff", "--shortstat", w.Head, w.Commit, "--")
	if err != nil || changes == "" {
		return errors.New("no changes to publish")
	}
	if err := staged.checkPublishPaths(ctx, w.Head, w.Commit); err != nil {
		return err
	}
	validation, stop := context.WithTimeout(ctx, 30*time.Minute)
	defer stop()
	switch {
	case validator.Path == OnGitHub:
		log.Say("The checks on GitHub decide whether it is right.")
		// Nothing runs here. A link or a submodule could still bring in what
		// the paths above do not show.
		if err = checkRange(validation, staged, w, func(string) bool { return true }); err != nil {
			err = errors.Join(ErrSensitive, err)
		}
	case IsValidationProfile(validator.Path):
		err = validator.runIsolated(validation, staged, temp, w)
	default:
		err = validator.runTrusted(validation, staged, temp, w)
	}
	if err != nil {
		return err
	}
	if err := staged.Ready(ctx, w.Commit); err != nil {
		return fmt.Errorf("validation modified the candidate: %w", err)
	}
	if validator.Path != OnGitHub {
		log.Say("It passed.")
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
	if _, err := run(ctx, send, nil, "git", "--git-dir=objects.git", "-c", "fetch.fsckObjects=true", "fetch", "-q", "--no-recurse-submodules", "--no-tags", "--update-shallow", "--", source, w.Commit+":refs/crq/candidate"); err != nil {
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
	log.Say("Pushing it to %s.", dest.branch)
	return dest.transfer(push, send, "", w.Commit)
}
