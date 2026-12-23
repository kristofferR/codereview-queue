package writer

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// fixerStatus is what the fixer's own file on this machine allows. The fixer
// writes it beside the journal, so crq serve knows it also while none runs.
// A page has no login. It may choose from this, and nothing else.
type fixerStatus struct {
	Machine     string       `json:"machine"`
	Since       time.Time    `json:"since"`
	File        string       `json:"file"`
	MaxAttempts int          `json:"max_attempts"`
	Logs        bool         `json:"logs"`
	Models      []fixerModel `json:"models"`
	Entries     []fixerEntry `json:"entries"`
}

// fixerModel is a model that may be chosen. It fits the entries that use the
// same provider.
type fixerModel struct {
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	Provider string   `json:"provider"`
	Efforts  []string `json:"efforts"`
}

// fixerEntry is how one entry of the file fixes, without what it may do.
type fixerEntry struct {
	Repo     string `json:"repo"` // owner/repo, owner/* or *
	Provider string `json:"provider"`
	Model    string `json:"model"` // unless another one is chosen
	Publish  bool   `json:"publish,omitempty"`
	Checks   bool   `json:"checks,omitempty"` // those on GitHub decide, nothing runs here
}

// fixerProblem is something a person has to change for a repository.
type fixerProblem struct {
	Repo string `json:"repo"`
	Text string `json:"text"`
}

func fixerStatusPath(dir string) string { return filepath.Join(dir, "fixer.json") }

const maxFixerStatus = 4 << 20

// fleetLock is held by whoever wrote that file, as long as it runs.
func fleetLock(dir string) string { return filepath.Join(dir, "fixer-fleet.lock") }

func (c *control) fleetRuns() bool {
	return c.dir != "" && errors.Is(checkFixerLock(fleetLock(c.dir)), errHasFixer)
}

// write replaces the file as a whole, because crq serve reads it at any time.
func (f fixerStatus) write(dir string) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(data) > maxFixerStatus {
		return errors.New("the fixer's file names more repositories and models than crq keeps track of")
	}
	path := fixerStatusPath(dir)
	if err := os.WriteFile(path+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// fixerStatus is nil if no fixer has run on this machine.
func (c *control) fixerStatus() *fixerStatus {
	if c.dir == "" {
		return nil
	}
	info, err := os.Lstat(fixerStatusPath(c.dir))
	if err != nil {
		return nil
	}
	c.allowed.Lock()
	defer c.allowed.Unlock()
	if was := c.allowed.read; was == nil || !os.SameFile(info, was) || !info.ModTime().Equal(was.ModTime()) || info.Size() != was.Size() {
		var f fixerStatus
		if known, err := privateRecord(fixerStatusPath(c.dir), maxFixerStatus, &f); !known || err != nil {
			return nil
		}
		c.allowed.read, c.allowed.status = info, &f
	}
	return c.allowed.status
}

// allowedFixes keeps the last answer, because every pull request asks for it.
type allowedFixes struct {
	sync.Mutex
	read   os.FileInfo
	status *fixerStatus
}

// entry is the one that covers repo. The most precise one counts as a whole.
func (f *fixerStatus) entry(repo string) *fixerEntry {
	if f == nil {
		return nil
	}
	owner, _, _ := strings.Cut(repo, "/")
	for _, name := range []string{repo, owner + "/*", v3.Everywhere} {
		if i := slices.IndexFunc(f.Entries, func(e fixerEntry) bool { return e.Repo == name }); i >= 0 {
			return &f.Entries[i]
		}
	}
	return nil
}

// noChecks is why nothing is fixed where the checks on GitHub decide.
const noChecks = "has no checks on GitHub that could tell whether a fix is right"

// allows checks what somebody chose for a repository, an owner or everywhere.
func (f *fixerStatus) allows(repo string, chosen v3.Fixes) error {
	if chosen.Model == "" && chosen.Effort == "" { // its file decides both
		return nil
	}
	if f == nil {
		return errors.New("no fixer has run on this machine yet, so crq does not know which models it allows. Start one first, with crq fixer --fleet FILE")
	}
	if len(f.Models) == 0 {
		return fmt.Errorf("%s names no models to choose from, add them there under models", f.File)
	}
	entry := f.entry(repo)
	var fit []fixerModel
	for _, m := range f.Models {
		if entry == nil || entry.Provider == m.Provider {
			fit = append(fit, m)
		}
	}
	if chosen.Model != "" {
		named := slices.DeleteFunc(slices.Clone(fit), func(m fixerModel) bool { return m.Name != chosen.Model })
		if len(named) == 0 {
			return fmt.Errorf("the fixer on %s does not allow the model %s here. It allows %s", f.Machine, chosen.Model, listed(fit, func(m fixerModel) string { return m.Name }))
		}
		fit = named
	} else if entry != nil {
		fit = slices.DeleteFunc(fit, func(m fixerModel) bool { return m.Name != entry.Model })
	}
	if chosen.Effort != "" && !slices.ContainsFunc(fit, func(m fixerModel) bool { return slices.Contains(m.Efforts, chosen.Effort) }) {
		return fmt.Errorf("the fixer on %s does not allow the effort %s with this model", f.Machine, chosen.Effort)
	}
	return nil
}

func listed[T any](list []T, name func(T) string) string {
	var out []string
	for _, v := range list {
		out = append(out, name(v))
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, ", ")
}

// problems adds what does not fit between the settings and the fixer's file.
func (f *fixerStatus) problems(s *v3.State) []fixerProblem {
	out := []fixerProblem{}
	if f == nil {
		return out
	}
	for _, r := range s.Repos() {
		if !s.FixesUnattended(r.Repo) {
			continue
		}
		add := func(format string, args ...any) {
			out = append(out, fixerProblem{r.Repo, fmt.Sprintf(format, args...)})
		}
		entry := f.entry(r.Repo)
		if entry == nil {
			add("Automatic fixes are on, but no entry in %s covers it. Add one there for %s, or for *.", f.File, r.Repo)
			continue
		}
		if !entry.Publish {
			add("A fix stays on this machine, because its entry in %s does not publish. Somebody has to push it.", f.File)
		}
		if entry.Checks && unchecked(s, r.Repo) {
			add("Nothing is fixed here, because no pull request has a check on GitHub that could tell whether a fix is right. Add one, or name a program under validate in %s.", f.File)
		}
		if err := f.allows(r.Repo, r.Fixes); err != nil {
			add("Nothing is fixed here: %s.", err)
		}
		if r.Attempts > f.MaxAttempts {
			add("It is set to %d tries, and %s allows %d.", r.Attempts, f.File, f.MaxAttempts)
		}
	}
	return out
}

// unchecked reports a repository whose open pull requests have no checks.
func unchecked(s *v3.State, repo string) bool {
	found := false
	for _, j := range s.Jobs {
		if j.Pull.Repo != repo || j.Pull.Closed || !j.HasSnapshot() {
			continue
		}
		if j.Pull.Tested() {
			return false
		}
		found = true
	}
	return found
}
