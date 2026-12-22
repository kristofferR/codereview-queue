package writer

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3/shadow"
)

// Emit one compact JSON object per invocation, suitable for appending to JSONL.
func shadowCommand(args []string, in io.Reader, out io.Writer) error {
	enc := json.NewEncoder(out)
	if len(args) == 2 && args[0] == "--summary" {
		return shadowInput(args[1], in, func(r io.Reader) error {
			result, err := shadow.Summarize(r)
			if err != nil {
				return err
			}
			return enc.Encode(result)
		})
	}
	var repo string
	if len(args) == 4 && args[2] == "--repo" && args[3] != "" {
		repo, args = strings.ToLower(args[3]), args[:2]
	}
	if len(args) != 2 || args[0] == "-" && args[1] == "-" || strings.HasPrefix(args[0], "--") || strings.HasPrefix(args[1], "--") {
		return errors.New("expected V2_EXPORT V3_STATUS [--repo owner/repo] or --summary REPORTS.jsonl, using stdin only once")
	}
	var old state.State
	var now shadow.Snapshot
	if err := shadowInput(args[0], in, decodeShadow(&old, "expected one complete v2 debug state export")); err != nil {
		return err
	}
	if err := shadowInput(args[1], in, decodeShadow(&now, "expected one complete v3 status snapshot")); err != nil {
		return err
	}
	report, err := shadow.Compare(&old, now, repo)
	if err != nil {
		return err
	}
	return enc.Encode(report)
}

// An incomplete capture, a second object or a bad gzip checksum must not
// silently turn into a comparison against a different sample.
func decodeShadow(dst any, message string) func(io.Reader) error {
	return func(r io.Reader) error {
		d := json.NewDecoder(r)
		if d.Decode(dst) != nil || d.Decode(new(json.RawMessage)) != io.EOF {
			return errors.New(message)
		}
		return nil
	}
}

func shadowInput(path string, in io.Reader, read func(io.Reader) error) error {
	if path == "-" {
		return read(in)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if !strings.HasSuffix(path, ".gz") {
		return read(f)
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer z.Close()
	return read(z)
}
