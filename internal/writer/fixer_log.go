package writer

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// maxFixLog is how much of one fix is kept: its beginning and its end.
const maxFixLog = 2 << 20

// fixLogGap stands where the middle of a long log was left out.
const fixLogGap = "\n… the middle was left out …\n"

func fixLogPath(dir string, receipt uint64) string {
	return filepath.Join(dir, "fixes", fmt.Sprintf("%d.log", receipt))
}

// hasLog reports a log that a page may show. The fixer's file can keep them to
// the machine.
func (c *control) hasLog(receipt uint64) bool {
	f := c.fixerStatus()
	if f == nil || !f.Logs {
		return false
	}
	info, err := os.Lstat(fixLogPath(c.dir, receipt))
	return err == nil && info.Mode().IsRegular()
}

// fixLog is untrusted text. A model and a repository's own checks wrote in it.
type fixLog struct {
	Receipt   uint64 `json:"receipt"`
	Text      string `json:"text"`
	Bytes     int    `json:"bytes"`
	Truncated bool   `json:"truncated"`
	Live      bool   `json:"live"`
}

func (c *control) serveLog(w http.ResponseWriter, r *http.Request) {
	// It can hold private source, so another site must not be able to ask.
	if r.Header.Get("X-CRQ-Dashboard") != "1" {
		http.Error(w, "a page has to ask for this itself", http.StatusForbidden)
		return
	}
	receipt, err := strconv.ParseUint(r.PathValue("receipt"), 10, 64)
	if err != nil || !c.hasLog(receipt) {
		w.Header().Set(codeHeader, "unknown")
		http.Error(w, "there is no log of this fix here", http.StatusNotFound)
		return
	}
	c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) { return c.fixLog(s, receipt) })
}

func (c *control) fixLog(s *v3.State, receipt uint64) (*fixLog, error) {
	file, err := os.Open(fixLogPath(c.dir, receipt))
	if err != nil {
		return nil, errUnknown // it was the oldest, and is gone now
	}
	defer file.Close()
	text, err := io.ReadAll(io.LimitReader(file, 2*maxFixLog))
	if err != nil {
		return nil, err
	}
	out := &fixLog{Receipt: receipt, Text: strings.ToValidUTF8(string(text), "\uFFFD"), Bytes: len(text), Truncated: strings.Contains(string(text), fixLogGap)}
	for _, j := range s.Jobs {
		if w := j.Work; w != nil && w.Receipt == receipt && v3.AutomatedRunner(w.Runner) {
			out.Live = j.Fixes()[0].Ended.IsZero()
		}
	}
	return out, nil
}
