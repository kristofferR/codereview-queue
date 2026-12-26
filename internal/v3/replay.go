package v3

import (
	"bufio"
	"fmt"
	"io"
)

const (
	MaxRecordSize   = 16 << 20
	MaxSnapshotSize = 64 << 20 // the one record that stands for many
)

// Version 18 admits a manual claim past the deadline of a delivered command
// that has no review running. Version 19 follows the fleet record: reviewer
// account outages, and a fleet rule that alone selects reviewers on a
// transferred repository. Version 20 records when an account came back, and
// which check runs reported an account that could not review. Version 21 can
// own its settings: repositories, reviewers, filters and account status. It
// can also start from a Snapshot, records which pull requests merged, which
// ones the writer merged itself, which of its requests it deleted and which
// reports it published by itself, closes a finding once the bot removes it
// from its summary comment and admits commands from pull request comments.
// Version 22 names the machine and agent behind a manual claim. Version 23
// records when a pull request was opened and how large it is. Version 24 keeps
// what was set for a repository apart from what applies everywhere, and saves
// settings together. Before it, an option a record left out was off. Version
// 25 records when a person asks one reviewer again, or merges. Version 26 keeps
// a list of what happened in its snapshot. Version 27 sets how pull requests are
// fixed unattended, which may change while one is being fixed. Version 28 keeps
// what became of such fixes, and lets a fixer try more than once. Version 29 can
// cancel the review round of one commit. Version 30 knows a fix that only the
// checks on GitHub test, and waits for them. Version 31 resolves the threads that
// an unattended fix was made for. Version 32 takes T3's own thread ids, which
// have a colon. Version 33 does not count a claim against the time of reviewers
// that could not be asked during it.
const JournalVersion = 33

// Replay uses only recorded inputs and time. No config, credentials or
// network are needed. A malformed or rejected event stops the entire replay.
func Replay(r io.Reader) (*State, error) {
	return ReplayEach(r, nil)
}

// ReplayEach additionally visits each accepted record in order. The
// projection passed to visit is borrowed until the next record. A trimmed
// journal starts with a snapshot, so its first visit already sees the state
// that snapshot was taken at.
func ReplayEach(r io.Reader, visit func(*State) error) (*State, error) {
	s := New()
	// Before confirmation existed, a dismissal left stage answers and
	// deadlines intact. Keep that scheduler until the first new record.
	// Both projections share immutable event data, never mutable attempts.
	var original *State
	view := s
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 16<<10), MaxSnapshotSize+1)
	for scan.Scan() {
		var event Event
		if err := Decode(scan.Bytes(), &event); err != nil {
			return nil, fmt.Errorf("record %d: %w", s.Seq+1, err)
		}
		if event.Restore == nil && len(scan.Bytes()) > MaxRecordSize {
			return nil, fmt.Errorf("record %d: oversized", s.Seq+1)
		}
		if event.Version < s.version {
			return nil, fmt.Errorf("record %d: journal version went backwards", s.Seq+1)
		}
		if event.Version == 0 && s.Seq == 0 {
			original = New()
			original.legacy = true
		}
		if original != nil && (event.Version != 0 || event.Request != nil && original.Check(event) != nil) {
			// Some unversioned previews already issued confirmations.
			// Switch once, keeping the actual leases of earlier receipts.
			s, original = view, nil
		}
		if original == nil || event.Request == nil {
			if err := view.checkRecord(event); err != nil {
				return nil, fmt.Errorf("record %d: %w", s.Seq+1, err)
			}
		}
		s.Accept(event)
		view = s
		if original != nil {
			original.Accept(event)
			// Decisions use current evidence, but the original writer
			// determined when each handoff could release its slot.
			current := *s
			current.inFlight, current.pending = original.inFlight, original.pending
			view = &current
		}
		if visit != nil {
			if err := visit(view); err != nil {
				return nil, fmt.Errorf("record %d: %w", s.Seq, err)
			}
		}
	}
	if err := scan.Err(); err != nil {
		return nil, fmt.Errorf("record %d: %w", s.Seq+1, err)
	}
	view.sealReplayedReports()
	return view, nil
}

// Early confirmation and fix previews did not fence pre-dismissal activity
// or expired pending reviews. Only replay can recover those old grants.
func (s *State) checkRecord(e Event) error {
	err := s.Check(e)
	workGrant := e.Work != nil && (e.Work.Action == "claim" || e.Work.Action == "start")
	if err == nil || e.Version != 0 || e.Request == nil && !workGrant {
		return err
	}
	past := *s
	past.legacy = true
	return past.Check(e)
}
