package journal

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Every start replays the whole file, so it may not grow without end. Past
// trimSize the writer replaces it by one that starts with a snapshot, and
// keeps the old file compressed. A large snapshot waits until as much again
// has been recorded after it.
const (
	trimSize     = 8 << 20
	keepSegments = 8
)

const segmentGlob = "events.*.jsonl.gz"

// segmentName sorts by the sequence a segment starts after. A retry after a
// crash therefore replaces its own unfinished work.
func segmentName(from uint64) string { return fmt.Sprintf("events.%012d.jsonl.gz", from) }

// start reads which sequence the file begins after, and how much of it is
// the snapshot that says so.
func start(r io.Reader) (from uint64, size int64, err error) {
	line, err := bufio.NewReader(r).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return 0, 0, err
	}
	var first struct {
		Restore *struct{ Seq uint64 }
	}
	if len(line) == 0 || json.Unmarshal(line, &first) != nil || first.Restore == nil {
		return 0, 0, nil // replay judges the record itself
	}
	return first.Restore.Seq, int64(len(line)), nil
}

func (s *Store) setStart(from uint64, snapshot int64) {
	s.from, s.trimAt = from, max(trimSize, 2*snapshot)
}

// trim runs after a record is durable. A failure costs only disk space, so
// the writer keeps recording to the full file and tries again later.
func (s *Store) trim() {
	snap, err := s.state.Snapshot()
	if err == nil {
		snap.Trim()
		err = s.archive()
	}
	if err == nil {
		err = s.startFrom(snap)
	}
	if err != nil {
		s.trimAt = s.size + trimSize/4
		fmt.Fprintf(os.Stderr, "crq-v3: trimming the journal: %v\n", err)
		return
	}
	if old, err := segments(s.dir); err == nil && len(old) > keepSegments {
		for _, name := range old[:len(old)-keepSegments] {
			os.Remove(filepath.Join(s.dir, name))
		}
	}
}

// segments lists the file names, oldest first.
func segments(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	var names []string
	for _, f := range files {
		if ok, _ := filepath.Match(segmentGlob, f.Name()); ok {
			names = append(names, f.Name())
		}
	}
	return names, err
}

// archive keeps the current file as a compressed segment. It is on disk
// before the journal lets go of the original.
func (s *Store) archive() error {
	path := filepath.Join(s.dir, segmentName(s.from))
	return replaceFile(path, func(f *os.File) error {
		z := gzip.NewWriter(f)
		if _, err := io.Copy(z, io.NewSectionReader(s.file, 0, s.size)); err != nil {
			return err
		}
		return z.Close()
	}, nil)
}

type trace struct {
	io.Reader
	files []*os.File
}

func (t *trace) Close() error {
	var err error
	for _, f := range t.files {
		err = errors.Join(err, f.Close())
	}
	return err
}

// Trace opens recorded history for replay without taking the writer lock.
// A file is a journal or one of its compressed segments. A directory is all
// a writer kept, oldest first.
func Trace(path string) (io.ReadCloser, error) {
	t := &trace{}
	info, err := os.Stat(path)
	if err == nil && !info.IsDir() {
		t.Reader, err = t.open(path)
	} else if err == nil {
		err = t.openAll(path)
	}
	if err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

func (t *trace) open(path string) (io.Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	t.files = append(t.files, f)
	if filepath.Ext(path) == ".gz" {
		return gzip.NewReader(f)
	}
	return f, nil
}

func (t *trace) openAll(dir string) error {
	// Open the journal first. A trim in between only adds a segment that
	// starts where this file does.
	current, err := t.open(filepath.Join(dir, journalName))
	if err != nil {
		return err
	}
	var head bytes.Buffer
	from, _, err := start(io.TeeReader(current, &head))
	if err != nil {
		return err
	}
	names, err := segments(dir)
	if err != nil {
		return err
	}
	var parts []io.Reader
	for _, name := range names {
		if name >= segmentName(from) {
			break
		}
		r, err := t.open(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		parts = append(parts, r)
	}
	t.Reader = io.MultiReader(append(parts, &head, current)...)
	return nil
}
