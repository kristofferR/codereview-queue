// Package autofix runs T3 fixes in isolated local checkouts. Only the
// coordinator communicates with the queue writer.
package autofix

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

type Checkout struct {
	root    string
	Path    string
	Log     *Log
	receipt uint64
}

type Result struct {
	Commit string
	Dirty  bool
}

// A forwarded socket can live on a different host from the writer. Paths
// are derived on the owning host, never accepted from a worker response.
func Local(dir string, receipt uint64) (Checkout, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return Checkout{}, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return Checkout{}, err
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || receipt == 0 {
		return Checkout{}, errors.New("fixes require an owner-only v3 directory and a valid receipt")
	}
	base := filepath.Join(root, "fix-"+strconv.FormatUint(receipt, 10))
	return Checkout{root: base, Path: filepath.Join(base, "checkout"), receipt: receipt}, nil
}

func (c Checkout) matches(w v3.Work) bool {
	return c.receipt != 0 && c.receipt == w.Receipt && c.Path == filepath.Join(c.root, "checkout")
}

// Keep GitHub, queue, SSH and provider tokens out of both commands. The
// T3 CLI talks to its local signed-in service. No shell evaluates arguments.
func command(ctx context.Context, dir string, input io.Reader, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Stdin, cmd.WaitDelay = dir, input, 2*time.Second
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PWD=" + dir}
	if bin == "git" {
		cmd.Env = append(cmd.Env, "PATH="+os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ALLOW_PROTOCOL=file", "GIT_NO_REPLACE_OBJECTS=1")
		return cmd
	}
	for _, k := range []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "TMPDIR", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "T3CODE_HOME"} {
		if value, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+value)
		}
	}
	return cmd
}

func run(ctx context.Context, dir string, input io.Reader, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := command(ctx, dir, input, bin, args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// CLI diagnostics may contain private replies or credentials.
		return "", fmt.Errorf("%s %s: %w", bin, args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

var fullSHA = regexp.MustCompile("^[0-9a-f]{40}$")

// Fetch just the pinned object from a local repository. There is no remote,
// shared git config, credential helper or writable branch in this checkout.
func (c Checkout) Prepare(ctx context.Context, source, head string) error {
	if !fullSHA.MatchString(head) || source == "" {
		return errors.New("expected a local source and full commit SHA")
	}
	path, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	if st, err := os.Stat(path); err != nil || !st.IsDir() {
		return errors.New("source must be a local Git repository")
	}
	return c.prepare(ctx, head, func() error {
		_, err := run(ctx, c.root, nil, "git", "--git-dir=objects.git", "fetch", "-q", "--no-recurse-submodules", "--no-tags", "--update-shallow", "--", path, head+":refs/crq/base")
		return err
	})
}

func (c Checkout) prepare(ctx context.Context, head string, fetch func() error) error {
	if err := os.Mkdir(c.root, 0700); err != nil {
		return err
	}
	if _, err := run(ctx, c.root, nil, "git", "init", "--bare", "--template=", "-q", "objects.git"); err != nil {
		return err
	}
	if err := fetch(); err != nil {
		return fmt.Errorf("fetch detached checkout: %w", err)
	}
	got, err := run(ctx, c.root, nil, "git", "--git-dir=objects.git", "rev-parse", "--verify", "refs/crq/base^{commit}")
	if err != nil || got != head {
		return errors.New("fetched branch no longer matches the assigned head")
	}
	if _, err := run(ctx, c.root, nil, "git", "--git-dir=objects.git", "worktree", "add", "-q", "--detach", c.Path, head); err != nil {
		return fmt.Errorf("prepare detached checkout: %w", err)
	}
	return c.Ready(ctx, head)
}

func (c Checkout) git(ctx context.Context, args ...string) (string, error) {
	return run(ctx, c.Path, nil, "git", args...)
}

func (c Checkout) Ready(ctx context.Context, head string) error {
	r, err := c.Inspect(ctx, head)
	if err != nil {
		return err
	}
	if r.Dirty || r.Commit != "" {
		return errors.New("checkout changed before launch")
	}
	if remotes, err := c.git(ctx, "remote"); err != nil || remotes != "" {
		return errors.New("checkout must have no configured remote")
	}
	return nil
}

func (c Checkout) Inspect(ctx context.Context, head string) (Result, error) {
	if !fullSHA.MatchString(head) {
		return Result{}, errors.New("invalid base SHA")
	}
	if path, err := filepath.EvalSymlinks(c.Path); err != nil || path != c.Path {
		return Result{}, errors.New("checkout missing or moved")
	}
	if top, err := c.git(ctx, "rev-parse", "--show-toplevel"); err != nil || top != c.Path {
		return Result{}, errors.New("unexpected checkout root")
	}
	if dir, err := c.git(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir"); err != nil || dir != filepath.Join(c.root, "objects.git") {
		return Result{}, errors.New("checkout no longer belongs to this receipt")
	}
	if branch, err := c.git(ctx, "branch", "--show-current"); err != nil || branch != "" {
		return Result{}, errors.New("checkout is not detached")
	}
	current, err := c.git(ctx, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return Result{}, err
	}
	if current != head {
		if _, err := c.git(ctx, "merge-base", "--is-ancestor", head, current); err != nil {
			return Result{}, errors.New("local commit does not descend from the assigned head")
		}
	} else {
		current = ""
	}
	status, err := c.git(ctx, "status", "--porcelain", "--untracked-files=normal")
	return Result{Commit: current, Dirty: status != ""}, err
}

// The T3 server, rather than this CLI process, starts the agent's tools.
// A detached build can survive an idle thread. Refuse to release its
// checkout, and never signal a process based on a path match alone.
func (c Checkout) Busy(ctx context.Context) (bool, error) {
	inside := func(dir string) bool {
		return dir == c.Path || strings.HasPrefix(dir, c.Path+string(filepath.Separator))
	}
	if runtime.GOOS == "linux" {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			if _, err := strconv.Atoi(entry.Name()); err != nil {
				continue
			}
			dir, err := os.Readlink(filepath.Join("/proc", entry.Name(), "cwd"))
			if err == nil && inside(dir) {
				return true, nil
			}
		}
		return false, ctx.Err()
	}
	out, err := run(ctx, c.root, nil, "lsof", "-nP", "-a", "-d", "cwd", "-u", strconv.Itoa(os.Getuid()), "-Fn")
	if err != nil {
		return false, fmt.Errorf("check for active checkout processes: %w", err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		if path, ok := strings.CutPrefix(line, "n"); ok && inside(path) {
			return true, nil
		}
	}
	return false, nil
}

// Discard removes everything that is left of a fix, whatever is in it.
func (c Checkout) Discard() error { return os.RemoveAll(c.root) }

// Keep the bare object store and T3 history. Git refuses to remove a locked
// or modified worktree. Retain even ignored files and unpublished commits.
func (c Checkout) Cleanup(ctx context.Context, w v3.Work) error {
	if !c.matches(w) || !w.Acknowledged || w.Dirty || w.Commit != "" && !w.Pushed {
		return errors.New("acknowledge and reconcile the result before removing the checkout")
	}
	r, err := c.Inspect(ctx, w.Head)
	if err != nil {
		return err
	}
	left, err := c.git(ctx, "status", "--porcelain", "--ignored")
	if err != nil || r.Dirty || r.Commit != w.Commit || left != "" {
		return errors.New("local work remains, keeping checkout")
	}
	if busy, err := c.Busy(ctx); err != nil || busy {
		return errors.Join(errors.New("cannot confirm the checkout is idle, keeping it"), err)
	}
	_, err = run(ctx, c.root, nil, "git", "--git-dir=objects.git", "worktree", "remove", "--", c.Path)
	return err
}
