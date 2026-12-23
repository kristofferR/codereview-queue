//go:build linux || darwin

package autofix

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestLog(t *testing.T) (*Log, func() string) {
	t.Helper()
	dir := t.TempDir()
	log, err := OpenLog(dir, 7)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	return log, func() string {
		t.Helper()
		text, err := os.ReadFile(LogPath(dir, 7))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
}

// Whatever a model or a test prints, no key and no terminal code gets into the
// log, also when it arrives in pieces, and none of it looks like crq's own words.
func TestLogKeepsSecretsOut(t *testing.T) {
	log, read := openTestLog(t)
	token := "ghp_" + strings.Repeat("a1B2", 9)
	log.Say("Fixing %s", "example/app#1")
	log.Show("first " + token + "\n12:00:00 Pushed.\n\x1b[31mred\x1b[0m \x1b]0;title\x07 \u202eback\r\n")
	const script = `printf 'half gho_abcdefghijkl'; sleep 0.05; echo mnopqrstuvwxyz; echo 'a https://me:hunter2@example.com/x'
printf -- '-----BEGIN OPENSSH PRIVATE KEY-----\nc2VjcmV0\n-----END OPENSSH PRIVATE KEY-----\nafter\n'
head -c 70000 /dev/zero | tr '\0' x; echo ' ghp_abcdefghijklmnopqrstuvwxyz0123456789'
echo 'Authorization: token abc123' >&2; echo 'github_pat_11ABCDEFG0abcdefghijklmnop'; printf 'no newline'`
	if err := log.run(exec.Command("/bin/sh", "-c", script)); err != nil {
		t.Fatal(err)
	}
	got := read()
	for _, secret := range []string{token, "mnopqrstuvwxyz", "hunter2", "c2VjcmV0", "abc123", "ABCDEFG", "0123456789", "xxxx", "\x1b", "\u202e", "\r", "\n12:00:00"} {
		if strings.Contains(got, secret) {
			t.Errorf("%q is in the log:\n%s", secret, got)
		}
	}
	for _, kept := range []string{" Fixing example/app#1\n", "  first [removed by crq]\n", "  12:00:00 Pushed.\n", "  red  back\n", "  after\n", "  no newline\n"} {
		if !strings.Contains(got, kept) {
			t.Errorf("%q is missing in\n%s", kept, got)
		}
	}
	if info, err := os.Stat(log.path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode(), err)
	}
}

func TestLogKeepsTheBeginningAndTheEnd(t *testing.T) {
	log, read := openTestLog(t)
	log.Say("the beginning")
	line := strings.Repeat("x", 1000)
	for range 7000 {
		log.Show(line)
	}
	log.Say("the end")
	got := read()
	if len(got) > MaxLog || strings.Count(got, LogGap) != 1 || !strings.Contains(got, "the beginning") || !strings.HasSuffix(got, "the end\n") {
		t.Fatal(len(got), strings.Count(got, LogGap), got[max(0, len(got)-100):])
	}
	log.Show("a token in a long line " + strings.Repeat("y", 2*maxLogLine) + " ghp_abcdefghijklmnopqrstuvwxyz0123456789")
	if got := read(); !strings.HasSuffix(got, leftOut+"\n") || strings.Contains(got, "yyy") {
		t.Fatal("kept a part of it")
	}
	log.Show(strings.Repeat("one piece\n", MaxLog/8))
	if got := read(); len(got) > MaxLog {
		t.Fatal("one text alone is too much", len(got))
	}
	// Where the file cannot be replaced, it stops growing instead.
	if err := os.Chmod(filepath.Dir(log.path), 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(log.path), 0700)
	for range 7000 {
		log.Show(line)
	}
	if got := read(); len(got) > MaxLog {
		t.Fatal("grew to", len(got))
	}
}

func TestLogNeverStopsAFix(t *testing.T) {
	var none *Log
	none.Say("nothing")
	none.Show("nothing")
	if err := none.run(exec.Command("true")); err != nil || none.Close() != nil {
		t.Fatal(err)
	}
	log, _ := openTestLog(t)
	if err := log.run(exec.Command("false")); err == nil {
		t.Fatal("lost a failure")
	}
	// A process that a check leaves behind keeps its output open. That is the
	// same to the check with a log and without, also where crq reads its report.
	for _, reads := range []bool{false, true} {
		for _, l := range []*Log{nil, log} {
			cmd := exec.Command("/bin/sh", "-c", "sleep 3 & echo done")
			cmd.WaitDelay = time.Millisecond
			if reads {
				cmd.Stdout = new(strings.Builder)
			}
			if err := l.run(cmd); (err != nil) != reads {
				t.Fatalf("crq reads its report: %t, log: %t, %v", reads, l != nil, err)
			}
		}
	}
	log.file.Close()
	log.Say("the disk is full")
}

// Several programs add to one log, and the date is there once a day.
func TestLogSaysTheDateOnce(t *testing.T) {
	dir := t.TempDir()
	say := func(text string) {
		t.Helper()
		log, err := OpenLog(dir, 7)
		if err != nil {
			t.Fatal(err)
		}
		log.Say("%s", text)
		log.Close()
	}
	say("one")
	yesterday := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(LogPath(dir, 7), yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	say("two")
	say("three")
	text, err := os.ReadFile(LogPath(dir, 7))
	if n := strings.Count(string(text), time.Now().Format(logDay)); err != nil || n != 2 {
		t.Fatalf("%d dates in\n%s, %v", n, text, err)
	}
}
