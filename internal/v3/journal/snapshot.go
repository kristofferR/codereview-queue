package journal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

const journalName = "events.jsonl"

// Create starts a fresh journal from a snapshot, for a writer that takes over
// from others, and opens it. Like any restart, that leaves a report the last
// writer was sending to be confirmed, never sent again or written off.
func Create(dir string, snap *v3.Snapshot) (*Store, error) {
	s, err := Open(dir)
	if err != nil {
		return nil, err
	}
	if s.size != 0 {
		err = errors.New("a snapshot needs a fresh journal")
	} else {
		err = s.startFrom(snap)
	}
	if err := errors.Join(err, s.Close()); err != nil {
		return nil, err
	}
	return Open(dir)
}

// startFrom replaces the journal by one that begins with snap. Until the
// rename the old file is the journal, afterwards the new one is, and both
// say the same. The new file is locked before anyone can open it.
func (s *Store) startFrom(snap *v3.Snapshot) error {
	record, err := json.Marshal(v3.Event{At: snap.Now, Restore: snap, Version: v3.JournalVersion})
	if err != nil {
		return err
	}
	if len(record) > v3.MaxSnapshotSize {
		return fmt.Errorf("snapshot of %d bytes is too large", len(record))
	}
	// Continue from what the file says, exactly as a restart would.
	var event v3.Event
	if err := v3.Decode(record, &event); err != nil {
		return err
	}
	state := v3.New()
	if _, err := state.Apply(event); err != nil {
		return err
	}
	var next *os.File
	err = replaceFile(filepath.Join(s.dir, journalName), func(f *os.File) error {
		if err := lock(f); err != nil {
			return err
		}
		_, err := f.Write(append(record, '\n'))
		return err
	}, func(f *os.File) { next = f })
	if next == nil {
		return err
	}
	old := s.file
	s.file, s.state, s.size = next, state, int64(len(record))+1
	s.setStart(snap.Seq, s.size)
	old.Close()
	if err != nil {
		// The new file is in place, but its name may not survive a power
		// loss. A record written to it could then vanish.
		s.err = fmt.Errorf("journal replacement is uncertain, reopen before continuing: %w", err)
	}
	return s.err
}

// replaceFile writes a private file beside path and moves it there in one
// step. Once moved, the open file goes to keep, or is closed.
func replaceFile(path string, write func(*os.File) error, keep func(*os.File)) error {
	temp := path + ".new"
	// Only the journal's owner gets here, so a leftover is from a crash.
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	if err = write(f); err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = os.Rename(temp, path)
	}
	if err != nil {
		f.Close()
		os.Remove(temp)
		return err
	}
	if keep != nil {
		keep(f)
	} else if err := f.Close(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
