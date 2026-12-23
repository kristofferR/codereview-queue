package v3

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// Tidy says what became of a request comment nothing needs any more. The
// command keeps it for good, so a comment that is gone still counts as a
// request that was made.
type Tidy struct {
	Handoff uint64    `json:"handoff"`
	Status  string    `json:"status"`
	Reason  string    `json:"reason,omitempty"`
	RetryAt time.Time `json:"retry_at,omitzero"`
}

const (
	TidyReserved = "reserved" // the comment may already be gone
	TidyDeleted  = "deleted"
	TidySkipped  = "skipped" // somebody else edited, wrote or removed it
	TidyBlocked  = "blocked" // still there, try again later
)

// Removed says the writer deleted the comment, or may have.
func (c Command) Removed() bool {
	return c.Tidy != nil && (c.Tidy.Status == TidyReserved || c.Tidy.Status == TidyDeleted)
}

// NextTidy returns the spent request comments of one pull request, including
// any deletion whose answer was lost.
func (s *State) NextTidy(skip func(key string) bool, now time.Time) []Command {
	var out []Command
	for _, c := range s.Commands() {
		if len(out) > 0 && c.Key() != out[0].Key() || skip(c.Key()) {
			continue
		}
		if c.Tidy != nil && c.Tidy.Status == TidyReserved && s.Owns(c.Repo) || s.canTidy(c, now) == nil {
			out = append(out, c)
		}
	}
	return out
}

// CanDelete is the writer's last check of a reserved deletion.
func (s *State) CanDelete(handoff uint64) error {
	c, ok := s.commands[handoff]
	if !ok || c.Tidy == nil || c.Tidy.Status != TidyReserved {
		return errors.New("no reserved deletion")
	}
	return s.spent(c)
}

func (s *State) canTidy(c Command, now time.Time) error {
	if t := c.Tidy; t != nil && (t.Status != TidyBlocked || now.Before(t.RetryAt)) {
		return errors.New("already tidied")
	}
	return s.spent(c)
}

// spent says nothing reads this request comment any more. Until a request is
// settled its comment can still be needed: to recover a lost reply, to check
// a silent reviewer's reaction before the one retry, or to date a refusal
// against it. A retry and its original settle together.
func (s *State) spent(c Command) error {
	j := s.Jobs[c.Key()]
	if !s.Owns(c.Repo) || appliesTo(s.repos, c.Repo).KeepRequests || c.Unconfirmed() || c.Outcome.CommentID <= 0 {
		return errors.New("no request comment to delete here")
	}
	if j == nil || !j.VerifiedHead() || j.Pull.Closed || j.Hold != "" {
		return errors.New("needs an open pull request that is not on hold")
	}
	for id, req := range s.pending {
		other, sent := s.commands[id] // a local review has no command
		if req.Key() == c.Key() && (id == c.Handoff || id == c.RetryOf || sent && other.Unconfirmed()) {
			return errors.New("the request is not settled")
		}
	}
	if r := j.Rounds[c.Head]; r != nil && r.attempts[c.Reviewer].current.result == "running" {
		return errors.New("the reviewer is still working")
	}
	return nil
}

func (s *State) checkTidy(t Tidy, now time.Time, version uint8) error {
	if version < 21 {
		return errors.New("deleted request comments require journal version 21 or later")
	}
	c, ok := s.commands[t.Handoff]
	if !ok {
		return errors.New("unknown review command")
	}
	reserved := c.Tidy != nil && c.Tidy.Status == TidyReserved
	reason := strings.TrimSpace(t.Reason) != "" && len(t.Reason) <= 256 && utf8.ValidString(t.Reason) && !strings.ContainsAny(t.Reason, "\r\n\x00")
	switch {
	case t.Status == TidyReserved && !reserved && t.Reason == "" && t.RetryAt.IsZero():
	case t.Status == TidyDeleted && reserved && t.Reason == "" && t.RetryAt.IsZero():
	case t.Status == TidySkipped && reason && t.RetryAt.IsZero():
	case t.Status == TidyBlocked && reserved && reason && t.RetryAt.After(now):
	default:
		return errors.New("invalid request comment result")
	}
	if reserved {
		return nil // the outcome stands whatever happened since
	}
	return s.canTidy(c, now)
}

func (s *State) acceptTidy(t Tidy) {
	c := s.commands[t.Handoff]
	c.Tidy = &t
	s.commands[t.Handoff] = c
}
