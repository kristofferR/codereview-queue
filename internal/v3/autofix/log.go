package autofix

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxLog is how much of one fix is kept: its beginning and its end.
	MaxLog = 2 << 20
	// LogGap stands where the middle of a long log was left out.
	LogGap = "\n… the middle was left out …\n"

	maxLogLine = 64 << 10
)

// LogPath is the log of one fix, in the journal's directory.
func LogPath(dir string, receipt uint64) string {
	return filepath.Join(dir, "fixes", fmt.Sprintf("%d.log", receipt))
}

const logDay = "2006-01-02 MST"

// Log is what a person can read about one fix, also while it runs. Models and
// repositories write in it, so secrets and terminal codes are taken out first.
// It never gets in the way of a fix: what cannot be written is lost, and a nil
// Log keeps nothing.
type Log struct {
	mu   sync.Mutex
	path string
	file *os.File
	size int64
	full bool
	day  string
}

// OpenLog goes on with a log that an earlier fixer began.
func OpenLog(dir string, receipt uint64) (*Log, error) {
	path := LogPath(dir, receipt)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	l := &Log{path: path}
	return l, l.open()
}

func (l *Log) open() error {
	file, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close())
	}
	l.file, l.size = file, info.Size()
	if l.size > 0 {
		l.day = info.ModTime().Format(logDay) // which it says already
	}
	return nil
}

func (l *Log) Close() error {
	if l == nil {
		return nil
	}
	return l.file.Close()
}

// Say writes a sentence with the time.
func (l *Log) Say(format string, args ...any) {
	if l == nil {
		return
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if day := now.Format(logDay); day != l.day {
		l.day = day
		l.write(day + "\n")
	}
	l.write(now.Format("15:04:05 ") + clean(fmt.Sprintf(format, args...)) + "\n")
}

// Show writes somebody else's text, indented so that it never looks like crq's.
func (l *Log) Show(text string) {
	if l == nil {
		return
	}
	lines := strings.Split(strings.TrimRight(clean(text), "\n"), "\n")
	for i, line := range lines {
		if len(line) > maxLogLine {
			lines[i] = leftOut
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.write("  " + strings.Join(lines, "\n  ") + "\n")
}

// write never lets the file grow beyond MaxLog. What does not fit is lost.
func (l *Log) write(text string) {
	if len(text) > MaxLog/4 { // only what somebody else wrote, whose lines are short enough
		head, tail := text[:MaxLog/8], text[len(text)-MaxLog/8:]
		text = head[:strings.LastIndexByte(head, '\n')+1] + LogGap + tail[strings.IndexByte(tail, '\n')+1:]
	}
	if l.size+int64(len(text)) > MaxLog && !l.full {
		l.shorten()
		l.full = l.size+int64(len(text)) > MaxLog // it could not
	}
	if !l.full {
		n, _ := l.file.WriteString(text)
		l.size += int64(n)
	}
}

// shorten keeps the first half and as much of the end that there is room for
// more. It replaces the file, so a reader never sees half of it.
func (l *Log) shorten() {
	text, err := os.ReadFile(l.path)
	if err != nil || len(text) < MaxLog*3/4 {
		return
	}
	head, tail := text[:MaxLog/2], text[len(text)-MaxLog/8:]
	head = head[:bytes.LastIndexByte(head, '\n')+1]
	if i := bytes.Index(text, []byte(LogGap)); i >= 0 && i < len(head) {
		head = text[:i] // it was done before
	}
	tail = tail[bytes.IndexByte(tail, '\n')+1:]
	next := l.path + ".new"
	if err := os.WriteFile(next, bytes.Join([][]byte{head, []byte(LogGap), tail}, nil), 0600); err != nil {
		return
	}
	if err := os.Rename(next, l.path); err == nil {
		l.file.Close()
		_ = l.open()
	}
}

// run is cmd.Run, with what the command says in the log. It reads that through
// a pipe of its own, so the log has no say in how or when the command ends.
func (l *Log) run(cmd *exec.Cmd) error {
	if l == nil {
		return cmd.Run()
	}
	from, to, err := os.Pipe()
	if err != nil {
		return cmd.Run()
	}
	if cmd.Stdout == nil {
		cmd.Stdout = to
	}
	cmd.Stderr = to
	done := make(chan struct{})
	go func() {
		defer close(done)
		out := &logLines{log: l}
		_, _ = io.Copy(out, from)
		out.end()
	}()
	err = cmd.Run()
	to.Close()
	// Something that it left behind can keep the pipe open.
	_ = from.SetReadDeadline(time.Now().Add(time.Second))
	<-done
	from.Close()
	return err
}

// logLines writes line by line, because a secret can arrive in two pieces. A
// line that is too long to be read by anybody is left out as a whole.
type logLines struct {
	log  *Log
	line []byte
	long bool
	key  bool // inside a private key
}

func (w *logLines) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		part, more, ends := bytes.Cut(rest, []byte{'\n'})
		if rest = more; w.long || len(w.line)+len(part) > maxLogLine {
			w.long, w.line = true, nil
		} else {
			w.line = append(w.line, part...)
		}
		if ends {
			w.end()
		}
	}
	return len(p), nil
}

func (w *logLines) end() {
	switch {
	case w.long:
		w.log.Show(leftOut)
	case w.line != nil:
		w.put(string(w.line))
	}
	w.long, w.line = false, nil
}

func (w *logLines) put(line string) {
	begins, ends := strings.Contains(line, "-----BEGIN ") && strings.Contains(line, "PRIVATE KEY"), strings.Contains(line, "-----END ")
	if w.key || begins && !ends {
		if !w.key {
			w.log.Show(removed)
		}
		w.key = !ends
		return
	}
	w.log.Show(line)
}

const (
	removed = "[removed by crq]"
	leftOut = "[a very long line was left out]"
)

// secrets are the shapes of tokens and keys that are easy to recognize.
var secrets = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----|$)` +
	`|\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|sk-[A-Za-z0-9_-]{20,}|xox[a-z]-[A-Za-z0-9-]{10,}` +
	`|(?:AKIA|ASIA)[A-Z0-9]{16}|AIza[A-Za-z0-9_-]{30,}|npm_[A-Za-z0-9]{30,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})` +
	`|(?i:\bauthorization:\s*\w+\s+)\S+|(?i:\bbearer\s+)[A-Za-z0-9._~+/=-]{16,}` +
	`|://[^\s/:@]+:[^\s/@]+@`)

var terminalCodes = regexp.MustCompile("\x1b(?:\\[[0-9;:?<=>]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[@-Z\\\\-_])")

func clean(text string) string {
	text = terminalCodes.ReplaceAllString(strings.ToValidUTF8(text, string(utf8.RuneError)), "")
	text = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return -1
		}
		return r
	}, text)
	return secrets.ReplaceAllString(text, removed)
}
