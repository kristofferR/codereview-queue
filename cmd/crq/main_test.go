package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// crq runs one command line, away from anything this machine really has.
func crq(t *testing.T, args ...string) (code int, out, errs string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(t.Context(), args, strings.NewReader(""), &o, &e)
	return code, o.String(), e.String()
}

func away(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for k, v := range map[string]string{"HOME": home, "CRQ_DIR": filepath.Join(home, "journal"), "CRQ_CONFIG": filepath.Join(home, "env"),
		"CRQ_SERVER_URL": "http://127.0.0.1:1", "CRQ_SERVER_TOKEN": "", "CRQ_REPO": ""} {
		t.Setenv(k, v)
	}
	return home
}

func TestCommandLine(t *testing.T) {
	away(t)
	for _, tc := range []struct {
		args string
		code int
		want string
	}{
		{"", 0, "THE QUEUE"},
		{"version", 0, version},
		{"help next", 0, "crq wait returns when there is"},
		{"hold --help", 0, "crq hold REPO PR"},
		{"loop o/r 1", 1, "gone in 3.0. Use crq next"},
		{"help autoreview", 0, "crq serve install"},
		{"nonsense", 1, `unknown command "nonsense"`},
		{"catalog --json", 0, `"coderabbit"`},
		{"--json contract", 0, `"crq/checkout"`},
		{"--json status", 1, `{"error":`},
		{"status", 1, "crq serve does not run on this machine"},
		{"why o/r 1 --json", 1, `{"error":`},
		{"hold o/r 1", 1, "usage: hold REPO PR --reason TEXT"},
		{"serve --poll 5s", 1, "flag provided but not defined"},
		{"serve install --nonsense --json", 1, `{"error":"flag provided but not defined: -nonsense"}`},
		{"auto", 1, "gone in 3.0. crq serve does this"},
		{"autofix install", 1, "gone in 3.0. crq serve finds the work"},
		{"serve install --take-over", 1, "for one start by hand"},
	} {
		code, out, errs := crq(t, strings.Fields(tc.args)...)
		if code != tc.code || !strings.Contains(out+errs, tc.want) {
			t.Errorf("crq %s: %d %.300s %.300s", tc.args, code, out, errs)
		}
	}
	for _, s := range sections {
		for _, e := range s.entries {
			if _, gone := retired[e.name]; gone || !known(e.name) {
				t.Errorf("%s is both there and gone", e.name)
			}
		}
	}
}

// Someone who only updates the program must not get an empty queue that asks
// for everything again.
func TestServeWaitsForTheMigration(t *testing.T) {
	away(t)
	t.Setenv("CRQ_REPO", "o/state")
	empty := t.TempDir() // made in advance, as a mount point would be
	for _, args := range [][]string{{"serve"}, {"serve", "--journal", empty}, {"serve", "install", "--dry-run", "--journal", empty}} {
		if code, _, errs := crq(t, args...); code != 1 || !strings.Contains(errs, "crq migrate") {
			t.Fatalf("%v: %d %s", args, code, errs)
		}
	}
}

// The settings file reaches the service, the commands and a dry run alike.
func TestSettingsFile(t *testing.T) {
	home := away(t)
	os.Unsetenv("CRQ_DIR")
	dir := filepath.Join(home, "elsewhere")
	if err := os.WriteFile(filepath.Join(home, "env"), []byte("CRQ_DRY_RUN=1\nCRQ_DIR="+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if journalDir() != dir {
		t.Fatalf("looks for the journal in %s", journalDir())
	}
	t.Chdir(home) // the service starts somewhere else
	code, out, errs := crq(t, "serve", "install", "--skip-auth-check", "--addr", "127.0.0.1:7788", "--take-over=false", "--journal", "elsewhere", "--json")
	var plan struct {
		DryRun  bool     `json:"dry_run"`
		Started bool     `json:"started"`
		Command []string `json:"command"`
	}
	if err := json.Unmarshal([]byte(out), &plan); code != 0 || err != nil || !plan.DryRun || plan.Started || strings.Join(plan.Command[1:], " ") != "serve --addr=127.0.0.1:7788 --journal "+dir {
		t.Fatalf("%d %v %s %s", code, err, out, errs)
	}
}

func TestDoctor(t *testing.T) {
	home := away(t)
	t.Setenv("PATH", t.TempDir())
	report := func() (r doctorReport) {
		code, out, errs := crq(t, "doctor")
		if err := json.Unmarshal([]byte(out), &r); code != 1 || err != nil || r.Ready { // nothing runs here
			t.Fatalf("%d %v %s", code, err, errs)
		}
		return r
	}
	// A setting that is not an address can be anything, also a secret.
	t.Setenv("CRQ_SERVER_URL", "https://me:hunter2@crq.example.test/?token=hunter3")
	if _, out, errs := crq(t, "doctor"); strings.Contains(out+errs, "hunter") {
		t.Fatal(out, errs)
	}
	t.Setenv("CRQ_SERVER_URL", "http://127.0.0.1:1")
	if r := report(); r.Ready || r.Server.Reachable || r.Server.Error == "" || len(r.Advice) == 0 {
		t.Fatalf("%+v", r)
	}
	// Another crq in the way is worth knowing about.
	if err := os.MkdirAll(filepath.Join(home, "go", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "go", "bin", "crq"), []byte("#!/bin/sh\necho 2.2.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if r := report(); len(r.OtherInstalls) != 1 || r.OtherInstalls[0].Version != "2.2.0" {
		t.Fatalf("%+v", r.OtherInstalls)
	}
}

// Without a crq here, commands go to the HTTPS server with its token. Plain
// HTTP never gets the token.
func TestCommandsReachAnotherMachine(t *testing.T) {
	away(t)
	var asked []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	t.Setenv("CRQ_SERVER_URL", srv.URL)
	t.Setenv("CRQ_SERVER_TOKEN", "secret")
	link, dir, done := connect()
	defer done()
	if _, unreachable := link.(unreachable); unreachable || dir != "" {
		t.Fatalf("%T with directory %q", link, dir)
	}
	if code, _, errs := crq(t, "propagate", "o/r", "1"); code != 1 || !strings.Contains(errs, "on the machine crq serve runs on") || len(asked) != 0 {
		t.Fatalf("%d %s, asked %v", code, errs, asked)
	}
	t.Setenv("CRQ_SERVER_URL", strings.Replace(srv.URL, "https", "http", 1))
	if code, _, _ := crq(t, "repos"); code != 1 || len(asked) != 0 {
		t.Fatalf("%d, asked %v", code, asked)
	}
}
