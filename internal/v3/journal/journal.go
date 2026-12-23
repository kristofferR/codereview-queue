// Package journal runs the v3 projection under a single writer. Each complete
// line is a replayable event. Nothing is acknowledged before the log is synced.
package journal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

type Store struct {
	mu     sync.RWMutex
	dir    string
	file   *os.File
	state  *v3.State
	err    error
	size   int64  // of the file
	trimAt int64  // size at which to start a new file
	from   uint64 // sequence the file starts after
}

// Open holds the writer lock through recovery and until Close.
func Open(dir string) (*Store, error) {
	file, err := openLocked(dir)
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, file: file}
	if err := s.recover(); err != nil {
		file.Close()
		return nil, fmt.Errorf("recover %s: %w", file.Name(), err)
	}
	return s, nil
}

func (s *Store) recover() (err error) {
	if s.state, err = restore(s.file); err != nil {
		return err
	}
	info, err := s.file.Stat()
	if err != nil {
		return err
	}
	s.size = info.Size()
	from, snapshot, err := start(io.NewSectionReader(s.file, 0, s.size))
	s.setStart(from, snapshot)
	return err
}

func restore(file *os.File) (*v3.State, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	end := size
	var last [1]byte
	if size > 0 {
		if _, err := file.ReadAt(last[:], size-1); err != nil {
			return nil, err
		}
	}
	// An interrupted append may leave a prefix of the final JSON value. Keep
	// a complete value missing only the newline, especially a request handed
	// off to a worker. Never truncate a complete but incompatible record.
	missingLF := size > 0 && last[0] != '\n'
	if missingLF {
		buf := make([]byte, min(size, int64(v3.MaxRecordSize)+1))
		if _, err := file.ReadAt(buf, size-int64(len(buf))); err != nil {
			return nil, err
		}
		tail := buf[bytes.LastIndexByte(buf, '\n')+1:]
		if len(tail) > v3.MaxRecordSize {
			return nil, errors.New("oversized journal tail")
		}
		if err := v3.Decode(tail, &v3.Event{}); errors.Is(err, io.ErrUnexpectedEOF) {
			// A snapshot is only moved into place complete. Dropping a
			// damaged one would forget every receipt it stands for.
			if bytes.Contains(tail[:min(len(tail), 128)], []byte(`"restore":`)) {
				return nil, errors.New("damaged snapshot, restore a backup")
			}
			end -= int64(len(tail))
		}
	}
	state, err := v3.Replay(io.NewSectionReader(file, 0, end))
	if err != nil {
		return nil, err
	}
	switch {
	case end < size:
		err = file.Truncate(end)
	case missingLF:
		_, err = file.Write([]byte{'\n'})
	}
	if err != nil {
		return nil, err
	}
	return state, file.Sync()
}

// Read holds a read lock for fn. Do not mutate or retain the state or its
// contents, or call back into the store.
func (s *Store) Read(fn func(*v3.State)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fn(s.state)
}

// Size is how large the journal is, and how large it gets before it starts over
// from a snapshot.
func (s *Store) Size() (size, limit int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.size, s.trimAt
}

// Apply records an event, using the writer clock when At is absent.
func (s *Store) Apply(e v3.Event) error {
	_, err := s.update(e, nil, nil)
	return err
}

// Update selects and records one event atomically and returns its durable
// sequence number, or zero on failure. fn borrows the state on
// the same terms as Read. Returning an error aborts without writing.
func (s *Store) Update(fn func(*v3.State, time.Time) (v3.Event, error)) (uint64, error) {
	return s.update(v3.Event{}, fn, nil)
}

// UpdateAndRead is Update with a read of the committed state before any
// subsequent event can change it. The callback borrows state as in Read.
func (s *Store) UpdateAndRead(fn func(*v3.State, time.Time) (v3.Event, error), read func(*v3.State)) (uint64, error) {
	return s.update(v3.Event{}, fn, read)
}

func (s *Store) update(e v3.Event, fn func(*v3.State, time.Time) (v3.Event, error), read func(*v3.State)) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	if e.At.IsZero() {
		now := time.Now().UTC()
		if now.Before(s.state.Now) {
			now = s.state.Now.UTC()
		}
		if fn != nil {
			var err error
			e, err = fn(s.state, now)
			if err != nil {
				return 0, err
			}
		}
		e.At = now
	}

	if e.Version != 0 && e.Version != v3.JournalVersion {
		return 0, errors.New("new journal records require the current version")
	}
	e.Version = v3.JournalVersion
	data, err := json.Marshal(e)
	if err != nil {
		return 0, err
	}
	if len(data) > v3.MaxRecordSize {
		return 0, errors.New("oversized journal event")
	}
	// Validate the exact representation replay will see. This also detaches
	// maps, slices and pointers the caller may reuse after Apply returns.
	var record v3.Event
	if err := v3.Decode(data, &record); err != nil {
		return 0, err
	}
	if record.Restore != nil {
		return 0, errors.New("a snapshot only starts a journal")
	}
	if err := s.state.Check(record); err != nil {
		return 0, err
	}
	if _, err = s.file.Write(append(data, '\n')); err == nil {
		err = s.file.Sync()
	}
	if err != nil {
		// Commit status is uncertain. A later append could turn a recoverable
		// partial tail into corruption or grant the same handoff twice.
		s.err = fmt.Errorf("journal write failed, reopen before continuing: %w", err)
		return 0, s.err
	}
	s.size += int64(len(data)) + 1
	seq := s.state.Accept(record)
	if read != nil {
		read(s.state)
	}
	if s.size >= s.trimAt {
		s.trim()
	}
	return seq, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file, s.err = nil, os.ErrClosed
	return err
}
