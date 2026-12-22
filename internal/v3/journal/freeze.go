package journal

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Freeze reads a journal without changing it. While release has not been
// called no writer can open it. busy says a writer already has it, and then
// the state is only what the file held a moment ago.
func Freeze(dir string) (state *v3.State, busy bool, release func() error, err error) {
	f, err := os.Open(filepath.Join(dir, journalName))
	if err != nil {
		return nil, false, nil, err
	}
	if err = lock(f); errors.Is(err, errBusy) {
		busy, err = true, nil
	}
	var data []byte
	if err == nil {
		data, err = io.ReadAll(f)
	}
	if err == nil {
		// An interrupted append leaves part of a record behind. A whole one
		// that only lacks its newline counts, as it does when reopened.
		if i := bytes.LastIndexByte(data, '\n') + 1; i < len(data) {
			if tail := v3.Decode(data[i:], &v3.Event{}); errors.Is(tail, io.ErrUnexpectedEOF) {
				data = data[:i]
			}
		}
		state, err = v3.Replay(bytes.NewReader(data))
	}
	if err != nil {
		f.Close()
		return nil, busy, nil, err
	}
	return state, busy, f.Close, nil
}
