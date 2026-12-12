package v3

import (
	"bufio"
	"fmt"
	"io"
)

const MaxRecordSize = 16 << 20

// Replay uses only recorded inputs and time. No config, credentials or
// network are needed. A malformed or rejected event stops the entire replay.
func Replay(r io.Reader) (*State, error) {
	return ReplayEach(r, nil)
}

// ReplayEach additionally visits each accepted record in order. The
// projection passed to visit is borrowed until the next record.
func ReplayEach(r io.Reader, visit func(*State) error) (*State, error) {
	s := New()
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 16<<10), MaxRecordSize+1)
	for scan.Scan() {
		var event Event
		if err := Decode(scan.Bytes(), &event); err != nil {
			return nil, fmt.Errorf("record %d: %w", s.Seq+1, err)
		}
		if _, err := s.Apply(event); err != nil {
			return nil, fmt.Errorf("record %d: %w", s.Seq+1, err)
		}
		if visit != nil {
			if err := visit(s); err != nil {
				return nil, fmt.Errorf("record %d: %w", s.Seq, err)
			}
		}
	}
	if err := scan.Err(); err != nil {
		return nil, fmt.Errorf("record %d: %w", s.Seq+1, err)
	}
	return s, nil
}
