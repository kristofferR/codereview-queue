package v3

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// PRCommand records one `/crq` comment on a pull request. The record uses up
// the comment and applies its effect in one step, so a crash can neither run
// it twice nor leave half of it. It never holds what the person typed, only
// the command's name and the name of a reviewer this policy already knows.
type PRCommand struct {
	Target
	CommentID int64     `json:"comment_id"`
	CreatedAt time.Time `json:"created_at"`
	Author    string    `json:"author"`             // GitHub's word, never the comment's
	Name      string    `json:"name,omitempty"`     // empty when the comment named no command
	Reviewer  string    `json:"reviewer,omitempty"` // only for a re-review of one reviewer
	Refused   string    `json:"refused,omitempty"`  // why it did not run
}

const (
	CommandReview   = "review"
	CommandReReview = "re-review"
	CommandExplain  = "explain"
	CommandStop     = "stop"
	CommandResume   = "resume"
	CommandCancel   = "cancel" // from journal version 29 on
)

// PRCommandWindow is how long after it was written a comment can still run.
// It keeps old comments from acting when the feature is first enabled or the
// writer was down, and bounds how long a used comment has to be remembered.
const PRCommandWindow = time.Hour

const (
	RefusedAccess          = "no_write_access"
	RefusedEdited          = "edited"
	RefusedUnknownCommand  = "unknown_command"
	RefusedUnknownReviewer = "unknown_reviewer"
	RefusedHeld            = "on_hold"
	RefusedNotHeld         = "not_on_hold"
	RefusedNewerHold       = "newer_hold"
	RefusedOperatorHold    = "operator_hold"
	RefusedExcluded        = "excluded"
	RefusedBehind          = "behind"
	RefusedNothingOwed     = "nothing_owed"
	RefusedFindings        = "open_findings"
	RefusedConfirmed       = "already_confirmed"
	RefusedOnePass         = "one_pass"
	RefusedFixing          = "fix_in_progress"
	RefusedNoAnswer        = "no_answer_yet"
	RefusedCannotAsk       = "cannot_ask"
	RefusedMerging         = "merging"
	RefusedNoRound         = "no_round"
	RefusedCancelled       = "round_cancelled"
	RefusedNewerCommit     = "newer_commit"
)

// PRCommandRefusals lists every reason, so the wording can be checked for gaps.
var PRCommandRefusals = []string{RefusedAccess, RefusedEdited, RefusedUnknownCommand, RefusedUnknownReviewer, RefusedHeld,
	RefusedNotHeld, RefusedNewerHold, RefusedOperatorHold, RefusedExcluded, RefusedBehind, RefusedNothingOwed,
	RefusedFindings, RefusedConfirmed, RefusedOnePass, RefusedFixing, RefusedNoAnswer, RefusedCannotAsk, RefusedMerging, RefusedNoRound, RefusedCancelled, RefusedNewerCommit}

var errPRCommandLater = errors.New("the pull request is being verified or published, the command waits")

func (s *State) PRCommandHandled(commentID int64) bool {
	_, handled := s.prCommands[commentID]
	return handled
}

// PRCommandRefusal says why c cannot run at now, or "" if it can. An error
// means that is not known yet, so the comment must stay unused. Only what the
// writer already does by itself or for its operator is ever allowed here.
func (s *State) PRCommandRefusal(c PRCommand, now time.Time) (string, error) {
	j := s.Jobs[c.Key()]
	owner := s.workOwner(j.Pull)
	switch c.Name {
	case CommandStop, CommandResume:
		if owner != nil && owner.publishing(now) {
			return "", errPRCommandLater
		}
		switch {
		case c.Name == CommandStop && j.Hold != "":
			return RefusedHeld, nil
		case c.Name == CommandStop && j.merging():
			return RefusedMerging, nil
		case c.Name == CommandStop:
			return "", nil
		case j.Hold == "":
			return RefusedNotHeld, nil
		case j.Hold == ImportedCommandHold:
			return RefusedOperatorHold, nil
		case c.CreatedAt.Before(j.heldAt):
			return RefusedNewerHold, nil
		}
		return "", nil
	}
	if !j.VerifiedHead() {
		return "", errPRCommandLater
	}
	if c.Name == CommandExplain {
		return "", nil
	}
	cancelled := j.Rounds[c.Head].isCancelled()
	if c.Name == CommandCancel {
		switch {
		case owner != nil && owner.publishing(now):
			return "", errPRCommandLater
		case j.mergedHead():
			return RefusedMerging, nil
		case !c.CreatedAt.After(j.headSince):
			return RefusedNewerCommit, nil // it may be about the one before
		case cancelled:
			return RefusedCancelled, nil
		case !s.inReview(j, now):
			return RefusedNoRound, nil
		}
		return "", nil
	}
	d := s.reviewDecision(j, now, s.occupied(now))
	switch {
	case j.mergedHead():
		return RefusedMerging, nil
	case j.Hold != "":
		return RefusedHeld, nil
	case d.Pull.Draft || d.Pull.SkipReason != "" || d.Pull.ObservationOnly:
		return RefusedExcluded, nil
	case cancelled && c.Name == CommandReview && c.CreatedAt.After(j.Rounds[c.Head].cancelled):
		return "", nil // it goes on
	case cancelled:
		return RefusedCancelled, nil
	case d.Pull.Behind || d.Unverified:
		return RefusedBehind, nil
	}
	if c.Name == CommandReview {
		if slices.ContainsFunc(d.Reviewers, func(r ReviewerStatus) bool { return r.Mode == "required" && r.AnsweredHead == "" }) {
			return "", nil
		}
		return RefusedNothingOwed, nil
	}
	asked := func(r ReviewerStatus) bool { return c.Reviewer == "" || r.Name == c.Reviewer }
	configured := s.Policy.resolve(j.Pull, now).reviewers // a skipped reviewer shows as optional
	switch {
	case !slices.ContainsFunc(d.Reviewers, asked):
		return RefusedUnknownReviewer, nil
	case len(d.Findings) > 0:
		return RefusedFindings, nil // settling the last one starts the fresh pass
	case j.Rounds[c.Head].confirmationSeq != 0:
		return RefusedConfirmed, nil
	case d.OnePass:
		return RefusedOnePass, nil
	case owner != nil:
		return RefusedFixing, nil
	case !slices.ContainsFunc(d.Reviewers, func(r ReviewerStatus) bool { return asked(r) && r.AnsweredHead == c.Head }):
		return RefusedNoAnswer, nil
	case slices.ContainsFunc(d.Reviewers, func(r ReviewerStatus) bool {
		cfg := s.Policy.Reviewers[r.Name]
		return (r.Name == c.Reviewer || c.Reviewer == "" && configured[r.Name].Mode == "required") && cfg.Command == "" && cfg.Model == ""
	}):
		return RefusedCannotAsk, nil // its answer would be dropped with no way to get another
	}
	return "", nil
}

func (s *State) checkPRCommand(c PRCommand, now time.Time, version uint8) error {
	if version < 21 {
		return errors.New("pull request commands require journal version 21 or later")
	}
	if !s.TakesCommands(c.Repo) {
		return errors.New("this repository does not take pull request commands")
	}
	if c.CommentID <= 0 || !reportActor.MatchString(c.Author) || c.CreatedAt.After(now.Add(time.Minute)) ||
		!c.CreatedAt.After(now.Add(-PRCommandWindow)) {
		return errors.New("a pull request command needs a recent comment by a known author")
	}
	if s.PRCommandHandled(c.CommentID) {
		return errors.New("this comment was already handled")
	}
	if j := s.Jobs[c.Key()]; j == nil || j.Pull.Target != c.Target || j.Pull.Closed {
		return errors.New("a pull request command needs the current open head")
	}
	known := slices.Contains([]string{CommandReview, CommandReReview, CommandExplain, CommandStop, CommandResume}, c.Name) || c.Name == CommandCancel && version >= 29
	if _, reviewer := s.Policy.Reviewers[c.Reviewer]; !known && (c.Name != "" || c.Refused == "") ||
		c.Reviewer != "" && (!reviewer || c.Name != CommandReReview) {
		return errors.New("unknown pull request command or reviewer")
	}
	if c.Refused != "" {
		if !slices.Contains(PRCommandRefusals, c.Refused) {
			return errors.New("unknown reason for refusing a pull request command")
		}
		return nil
	}
	refused, err := s.PRCommandRefusal(c, now)
	if err == nil && refused != "" {
		err = fmt.Errorf("pull request command refused: %s", refused)
	}
	return err
}

func (s *State) acceptPRCommand(c PRCommand) {
	maps.DeleteFunc(s.prCommands, func(_ int64, at time.Time) bool { return !at.After(s.Now.Add(-PRCommandWindow)) })
	s.prCommands[c.CommentID] = c.CreatedAt
	if c.Refused != "" {
		return
	}
	j := s.Jobs[c.Key()]
	switch c.Name {
	case CommandReview:
		if j.Rounds[c.Head].isCancelled() {
			s.acceptCancel(Cancel{Target: c.Target, Undo: true})
		}
		j.Rounds[c.Head].Priority = s.Seq
	case CommandCancel:
		s.acceptCancel(Cancel{Target: c.Target})
		j.Rounds[c.Head].cancelled = c.CreatedAt // a review comment right after it is newer
	case CommandReReview:
		j.Revision = s.Seq
		j.Rounds[c.Head].legacyPass = nil
		s.confirm(j, c.Reviewer)
	case CommandStop:
		// Agents read hold reasons. Point at the comment rather than
		// carrying a stranger's words into a prompt.
		j.Hold = fmt.Sprintf("stopped by %s in https://github.com/%s/pull/%d#issuecomment-%d", c.Author, c.Repo, c.PR, c.CommentID)
		j.heldAt = c.CreatedAt
		s.activate(j)
	case CommandResume:
		j.Hold = ""
		s.activate(j)
	}
}
