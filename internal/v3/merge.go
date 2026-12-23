package v3

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Merge records one automatic merge of one exact commit. Without a receipt
// it is the reservation. The same receipt later carries what GitHub said.
// Only the process that reserved a merge may ask GitHub for it, once. A lost
// answer is settled by reading the pull request, never by asking again.
type Merge struct {
	Target
	Base    string    `json:"base"`
	Method  string    `json:"method"`
	Receipt uint64    `json:"receipt,omitempty"`
	Status  string    `json:"status,omitempty"`  // accepted, merged or blocked
	Request string    `json:"request,omitempty"` // GitHub's ID for an accepted merge
	Commit  string    `json:"commit,omitempty"`  // on the base, when GitHub named it
	Reason  string    `json:"reason,omitempty"`
	RetryAt time.Time `json:"retry_at,omitzero"`
	// Person says that somebody chose to merge this commit. They may use another
	// method, and accept what crq itself would not.
	Person bool `json:"person,omitempty"`
}

// MergeRecord is the latest automatic merge of a pull request.
type MergeRecord struct {
	Merge
	ReservedAt time.Time `json:"reserved_at"`
	Attempts   int       `json:"attempts"` // on this head
}

const (
	MergeAccepted = "accepted"
	MergeMerged   = "merged"
	MergeBlocked  = "blocked"

	// mergePatience is how long an optional review may hold a merge.
	mergePatience = 30 * time.Minute
	// mergeAttempts bounds how often GitHub may refuse the same commit.
	mergeAttempts = 3
)

var mergeRequestID = regexp.MustCompile(`^[0-9A-Za-z-]{8,64}$`)

// ValidMergeMethod reports whether GitHub has a merge method by that name.
func ValidMergeMethod(m string) bool { return m == "merge" || m == "squash" || m == "rebase" }

// Pending says GitHub may still merge this commit.
func (m Merge) Pending() bool { return m.Status == "" || m.Status == MergeAccepted }

// LastMerge returns the latest automatic merge of a pull request.
func (s *State) LastMerge(key string) *MergeRecord {
	if j := s.Jobs[key]; j != nil && j.merge != nil {
		m := *j.merge
		return &m
	}
	return nil
}

// PendingMerges lists every reservation GitHub has not settled, oldest first.
func (s *State) PendingMerges() []MergeRecord {
	var out []MergeRecord
	for _, j := range s.Jobs {
		if j.merge != nil && j.merge.Pending() {
			out = append(out, *j.merge)
		}
	}
	slices.SortFunc(out, func(a, b MergeRecord) int { return int(a.Receipt) - int(b.Receipt) })
	return out
}

func (j *Job) merging() bool { return j.merge != nil && j.merge.Pending() }

// mergedHead says the current commit is already merged, or may be. Nothing
// new may start on it while GitHub's own view catches up.
func (j *Job) mergedHead() bool {
	return j.merging() || j.merge != nil && j.merge.Status == MergeMerged && j.merge.Head == j.Pull.Head
}

// MergeMethod is how repo's finished pull requests are merged without a
// person. It is empty until somebody turns that on.
func (s *State) MergeMethod(repo string) string {
	if !s.Owns(repo) {
		return ""
	}
	return appliesTo(s.repos, repo).Merge
}

// NextMerge picks a pull request that is ready to merge, in a repository that
// opted in.
func (s *State) NextMerge(skip func(key string) bool, now time.Time) *Merge {
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		m := Merge{Target: j.Pull.Target, Base: j.Pull.BaseBranch, Method: s.MergeMethod(j.Pull.Repo)}
		if j.Pull.Closed || m.Method == "" || skip(key) {
			continue
		}
		if _, err := s.canMerge(m, now); err == nil {
			return &m
		}
	}
	return nil
}

// CheckMerge explains why a merge may not go ahead now. A non-zero time says
// when the answer changes without any new evidence.
func (s *State) CheckMerge(m Merge, now time.Time) (time.Time, error) { return s.canMerge(m, now) }

// CanSendMerge is the writer's last check before it asks GitHub.
func (s *State) CanSendMerge(receipt uint64, now time.Time) error {
	for _, j := range s.Jobs {
		if j.merge != nil && j.merge.Receipt == receipt {
			if j.merge.Status != "" {
				return errors.New("the merge was already sent or settled")
			}
			_, err := s.mergeable(j, j.merge.Merge, now)
			return err
		}
	}
	return errors.New("no merge reservation")
}

// MergeNote describes the automatic merge of a pull request to a person, and
// says when that changes by itself.
func (s *State) MergeNote(key string, now time.Time) (string, time.Time) {
	j := s.Jobs[key]
	if j == nil {
		return "", time.Time{}
	}
	method := s.MergeMethod(j.Pull.Repo)
	switch {
	case j.merging() && j.merge.Status == MergeAccepted:
		return "GitHub is merging it", time.Time{}
	case j.merging():
		return "asked GitHub to merge, no answer yet. Merge it yourself or push a commit to move on", time.Time{}
	case j.mergedHead():
		return "merged", time.Time{}
	case method == "" || j.Pull.Closed:
		return "", time.Time{}
	}
	until, err := s.canMerge(Merge{Target: j.Pull.Target, Base: j.Pull.BaseBranch, Method: method}, now)
	if err == nil {
		return method + " on the next pass", time.Time{}
	}
	return err.Error(), until
}

func (s *State) canMerge(m Merge, now time.Time) (time.Time, error) {
	j := s.Jobs[m.Key()]
	if j == nil {
		return time.Time{}, errors.New("unknown pull request")
	}
	return s.mayMerge(j, m, now)
}

func (s *State) mayMerge(j *Job, m Merge, now time.Time) (time.Time, error) {
	if last := j.merge; last != nil {
		switch {
		case j.mergedHead():
			return time.Time{}, errors.New("already merging this pull request")
		case m.Person:
		case last.Head == m.Head && last.Attempts >= mergeAttempts:
			return time.Time{}, fmt.Errorf("not merged after %d attempts (%s), merge it yourself or push a new commit", last.Attempts, last.Reason)
		case last.Head == m.Head && now.Before(last.RetryAt):
			return last.RetryAt, errors.New(last.Reason)
		case last.Head == m.Head && last.RetryAt.IsZero():
			return time.Time{}, errors.New(last.Reason)
		}
	}
	return s.mergeable(j, m, now)
}

// mergeable holds every rule for an automatic merge apart from the state of
// the reservation itself. Merging cannot be undone, so an unknown is a no.
func (s *State) mergeable(j *Job, m Merge, now time.Time) (time.Time, error) {
	never := func(format string, args ...any) (time.Time, error) {
		return time.Time{}, fmt.Errorf(format, args...)
	}
	p := j.Pull
	if !m.Person && (m.Method == "" || m.Method != s.MergeMethod(p.Repo)) {
		return never("the repository has not chosen this merge method")
	}
	if p.Target != m.Target || !commitRE.MatchString(m.Head) || !j.VerifiedHead() || m.Base != p.BaseBranch {
		return never("the pull request changed or needs a complete GitHub observation")
	}
	switch {
	case p.Closed || p.Draft:
		return never("the pull request is closed or a draft")
	case j.Hold != "":
		return never("on hold: %s", j.Hold)
	case p.SkipReason != "":
		return never("%s", p.SkipReason)
	case !p.ManagedHead || p.HeadRepo != p.Repo:
		return never("it comes from a fork, merge it on GitHub")
	case p.Stack != "":
		return never("part of a stack, merge the whole stack with gh stack merge")
	case p.BaseBranch == "" || p.BaseBranch != p.DefaultBranch:
		return never("it does not go into the default branch, merge it on GitHub")
	}
	for _, other := range s.Jobs {
		q := other.Pull
		if q.Repo == p.Repo && q.PR != p.PR && !q.Closed && q.HeadRepo == p.Repo && q.BaseBranch == p.Branch {
			return never("%s builds on this branch, merge them in order yourself", q.Key())
		}
	}
	if w := s.workOwner(p); w != nil {
		return never("%s holds an open fix claim", w.Host)
	}
	if s.busyCommand(p.Target) || j.HasImportedRuns() || s.reportFence(p.Key()) != nil {
		return never("another action on this pull request is not settled")
	}
	d := s.evaluate(j, now, s.occupied(now))
	if d.Action != "done" {
		return never("not done: %s", d.Reason)
	}
	if m.Person { // who sees what is missing
		if !slices.ContainsFunc(d.Reviewers, func(r ReviewerStatus) bool { return r.AnsweredHead != "" }) {
			return never("no reviewer has reviewed it, merge it on GitHub if that is fine")
		}
		return time.Time{}, nil
	}
	return s.mergeReviews(j, d, now)
}

// mergeReviews is stricter than done. A decision can finish without a
// required reviewer whose account is out, whose deadline passed or who only
// wrote a summary, and on once-per-PR answers to earlier commits alone. A
// person may accept that, an automatic merge may not. An optional review
// under way gets a bounded chance to finish, even past the round's deadline.
func (s *State) mergeReviews(j *Job, d Decision, now time.Time) (time.Time, error) {
	policy := s.Policy.resolve(j.Pull, now)
	var until time.Time
	var waiting string
	reviewed := false
	for _, r := range d.Reviewers {
		if policy.reviewers[r.Name].Mode == "required" {
			if r.AnsweredHead == "" {
				return time.Time{}, fmt.Errorf("%s is required and has not reviewed this pull request (%s)", r.Name, r.Status)
			}
			reviewed = reviewed || r.AnsweredHead == j.Pull.Head
			continue
		}
		round := j.Rounds[j.Pull.Head]
		a := round.attempts[r.Name]
		since := a.requested
		if since.IsZero() && round.named(r.Name) {
			since = round.confirmedAfter(r.Name) // someone asked for this one by name
		}
		if a.current.result == "running" {
			since = a.current.observed
		} else if a.current.result != "" || since.IsZero() {
			continue // finished, refused or never asked
		}
		if end := since.Add(mergePatience); end.After(until) {
			until, waiting = end, "waiting for "+r.Name+" to finish"
		}
	}
	if !reviewed {
		return time.Time{}, errors.New("no required reviewer has reviewed this exact commit")
	}
	if now.Before(until) {
		return until, errors.New(waiting)
	}
	return time.Time{}, nil
}

func (s *State) checkMerge(m Merge, now time.Time, version uint8) error {
	if version < 21 {
		return errors.New("automatic merges require journal version 21 or later")
	}
	if !ValidMergeMethod(m.Method) || m.Person && version < 25 {
		return errors.New("unknown merge method, or a person's merge before journal version 25")
	}
	if m.Receipt == 0 {
		if m.Status != "" || m.Request != "" || m.Commit != "" || m.Reason != "" || !m.RetryAt.IsZero() {
			return errors.New("a merge reservation has no result")
		}
		_, err := s.canMerge(m, now)
		return err
	}
	j := s.Jobs[m.Key()]
	if j == nil || !j.merging() || j.merge.Receipt != m.Receipt || j.merge.Target != m.Target ||
		j.merge.Base != m.Base || j.merge.Method != m.Method || j.merge.Person != m.Person {
		return errors.New("expected the outstanding merge reservation")
	}
	none := m.Reason == "" && m.RetryAt.IsZero()
	switch m.Status {
	case MergeAccepted:
		if j.merge.Status != "" || !none || m.Commit != "" || !mergeRequestID.MatchString(m.Request) {
			return errors.New("an accepted merge needs GitHub's request ID once")
		}
	case MergeMerged:
		if !none || m.Commit != "" && !commitRE.MatchString(m.Commit) || m.Request != j.merge.Request {
			return errors.New("a finished merge has no reason and a valid commit")
		}
	case MergeBlocked:
		if m.Commit != "" || m.Request != j.merge.Request || strings.TrimSpace(m.Reason) == "" || len(m.Reason) > 256 ||
			!utf8.ValidString(m.Reason) || strings.ContainsAny(m.Reason, "\r\n\x00") || !m.RetryAt.IsZero() && !m.RetryAt.After(now) {
			return errors.New("an unmerged commit needs a short reason")
		}
	default:
		return errors.New("unknown merge result")
	}
	return nil
}

func (s *State) acceptMerge(m Merge) {
	j := s.Jobs[m.Key()]
	if m.Receipt != 0 {
		j.merge.Merge = m
		return
	}
	attempts := 1
	if j.merge != nil && j.merge.Head == m.Head {
		attempts += j.merge.Attempts
	}
	m.Receipt = s.Seq
	j.merge = &MergeRecord{Merge: m, ReservedAt: s.Now, Attempts: attempts}
}
