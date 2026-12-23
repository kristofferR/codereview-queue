package writer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

// Logs are kept for the last hundred fixes, and for two weeks.
const (
	keepLogs    = 100
	keepLogsFor = 14 * 24 * time.Hour
)

// logTask writes down what the worker is asked to do.
func (c coordinator) logTask(d v3.Decision) {
	log := c.checkout.Log
	log.Say("The checkout is ready. This is what it has to fix:")
	var list strings.Builder
	findings, reviews := d.Findings, d.FixEvidence
	if d.Work != nil && d.Work.Runner == "codex" {
		if f, r, err := autofix.Sources(d); err == nil {
			findings, reviews = f, r
		}
	}
	for _, f := range findings {
		if f.Path != "" {
			fmt.Fprintf(&list, "%s:%d ", f.Path, f.Line)
		}
		fmt.Fprintln(&list, f.Title)
	}
	for _, check := range d.Pull.Checks {
		if check.State == "fail" {
			fmt.Fprintln(&list, "The check "+check.Name+" fails.")
		}
	}
	if d.Pull.Conflict {
		fmt.Fprintln(&list, "It conflicts with "+d.Pull.BaseBranch+".")
	}
	log.Show(list.String())
	for _, r := range reviews {
		log.Say("%s wrote:", v3.ReviewerTitle(r.Reviewer))
		log.Show(r.Body)
	}
}

// fixEnd is how a fix ended that crq settled itself.
type fixEnd struct {
	Outcome  string
	Unpushed bool // its checkout has the only copy of something
}

// logDone ends a log, and says so to whoever follows or tidies it.
func (f fixer) logDone(receipt uint64, end fixEnd) {
	_ = reserveFix(f.markerPath(receipt)+".done", end)
}

const published = "published"

// tidyFixes removes old logs, and what fixes left on this machine. A commit that
// was not pushed stays as long as a log at least, however many fixes there were
// since, and for good if a person still has to push it. What a person settled is
// theirs.
func tidyFixes(ctx context.Context, dir string, jobs []v3.Decision, now time.Time) error {
	open := map[uint64]bool{}
	for _, d := range jobs {
		if d.Work != nil && !d.Work.Acknowledged {
			open[d.Work.Receipt] = true
		}
	}
	old := func(info os.FileInfo) bool { return now.Sub(info.ModTime()) > keepLogsFor }
	logs, err := receiptsIn(filepath.Join(dir, "fixes"), "", ".log")
	logs = slices.DeleteFunc(logs, func(receipt uint64) bool { return open[receipt] })
	for i, receipt := range slices.Backward(logs) {
		path := autofix.LogPath(dir, receipt)
		info, statErr := os.Lstat(path)
		done, _ := fixRecord(fixer{dir: dir}.markerPath(receipt)+".done", nil)
		if statErr == nil && (old(info) || done && len(logs)-i > keepLogs) {
			err = errors.Join(err, os.Remove(path))
		}
	}
	ended, endedErr := receiptsIn(dir, "fixer-", ".done")
	err = errors.Join(err, endedErr)
	for _, receipt := range ended {
		record, end := fixer{dir: dir}.markerPath(receipt), fixEnd{}
		info, statErr := os.Lstat(record + ".done")
		if ok, readErr := fixRecord(record+".done", &end); !ok || readErr != nil || statErr != nil {
			err = errors.Join(err, readErr)
			continue
		}
		if end.Unpushed && (end.Outcome == v3.OutcomeKept || !old(info)) {
			continue
		}
		if leftErr := discardFix(ctx, dir, receipt); leftErr != nil {
			err = errors.Join(err, leftErr) // it is looked at again next time
			continue
		}
		if _, statErr := os.Lstat(autofix.LogPath(dir, receipt)); !errors.Is(statErr, os.ErrNotExist) {
			continue // its log still needs to know that it ended
		}
		for _, part := range []string{record, record + ".publish", record + ".validated", filepath.Join(dir, fmt.Sprintf("proposal-%d.lock", receipt)), record + ".done"} {
			if removeErr := os.Remove(part); !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, removeErr)
			}
		}
	}
	return err
}

// receiptsIn finds files that are named after a receipt, the oldest first.
func receiptsIn(dir, before, after string) ([]uint64, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var out []uint64
	for _, file := range files {
		name, starts := strings.CutPrefix(file.Name(), before)
		name, ends := strings.CutSuffix(name, after)
		if receipt, parseErr := strconv.ParseUint(name, 10, 64); starts && ends && parseErr == nil {
			out = append(out, receipt)
		}
	}
	slices.Sort(out)
	return out, err
}

func discardFix(ctx context.Context, dir string, receipt uint64) error {
	left, err := autofix.Local(dir, receipt)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Dir(left.Path)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if busy, err := left.Busy(ctx); err != nil || busy {
		return errors.Join(fmt.Errorf("something still uses the checkout of the fix %d", receipt), err)
	}
	return left.Discard()
}

// fixLogCommand prints the log of a fix on this machine.
func fixLogCommand(ctx context.Context, dir string, args []string, out io.Writer) error {
	usage := errors.New("usage: crq fixer log RECEIPT [--follow]")
	follow := len(args) == 2 && args[1] == "--follow"
	if len(args) == 0 || len(args) == 2 && !follow || len(args) > 2 {
		return usage
	}
	receipt, err := strconv.ParseUint(args[0], 10, 64)
	if err != nil {
		return usage
	}
	path := autofix.LogPath(dir, receipt)
	var was os.FileInfo
	for seen := int64(0); ; {
		done, _ := fixRecord(fixer{dir: dir}.markerPath(receipt)+".done", nil)
		file, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("there is no log of the fix %d in %s", receipt, filepath.Dir(path))
		}
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err == nil && was != nil && !os.SameFile(was, info) {
			// Its middle was just left out. The beginning is still the same, and
			// what comes after it is new, or was shown a moment ago.
			var text []byte
			text, err = io.ReadAll(io.LimitReader(file, 2*autofix.MaxLog))
			seen = min(seen, int64(max(0, strings.Index(string(text), autofix.LogGap))))
		}
		if was = info; err == nil {
			_, err = file.Seek(seen, io.SeekStart)
		}
		if err == nil {
			var n int64
			n, err = io.Copy(out, file)
			seen += n
		}
		if err := errors.Join(err, file.Close()); err != nil || !follow || done {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// hasLog reports a log that a page may show. The fixer's file can keep them to
// the machine.
func (c *control) hasLog(receipt uint64) bool {
	f := c.fixerStatus()
	if f == nil || !f.Logs {
		return false
	}
	info, err := os.Lstat(autofix.LogPath(c.dir, receipt))
	return err == nil && info.Mode().IsRegular()
}

// fixLog is untrusted text. A model and a repository's own checks wrote in it.
type fixLog struct {
	Receipt   uint64 `json:"receipt"`
	Text      string `json:"text"`
	Bytes     int    `json:"bytes"`
	Truncated bool   `json:"truncated"`
	Live      bool   `json:"live"`
}

func (c *control) serveLog(w http.ResponseWriter, r *http.Request) {
	// It can hold private source, so another site must not be able to ask.
	if r.Header.Get("X-CRQ-Dashboard") != "1" {
		http.Error(w, "a page has to ask for this itself", http.StatusForbidden)
		return
	}
	receipt, err := strconv.ParseUint(r.PathValue("receipt"), 10, 64)
	if err != nil || !c.hasLog(receipt) {
		w.Header().Set(codeHeader, "unknown")
		http.Error(w, "there is no log of this fix here", http.StatusNotFound)
		return
	}
	c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) { return c.fixLog(s, receipt) })
}

func (c *control) fixLog(s *v3.State, receipt uint64) (*fixLog, error) {
	file, err := os.Open(autofix.LogPath(c.dir, receipt))
	if err != nil {
		return nil, errUnknown // it was the oldest, and is gone now
	}
	defer file.Close()
	text, err := io.ReadAll(io.LimitReader(file, 2*autofix.MaxLog))
	if err != nil {
		return nil, err
	}
	out := &fixLog{Receipt: receipt, Text: strings.ToValidUTF8(string(text), "\uFFFD"), Bytes: len(text), Truncated: strings.Contains(string(text), autofix.LogGap)}
	for _, j := range s.Jobs {
		if w := j.Work; w != nil && w.Receipt == receipt && v3.AutomatedRunner(w.Runner) {
			out.Live = j.Fixes()[0].Ended.IsZero()
		}
	}
	return out, nil
}
