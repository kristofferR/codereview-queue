//go:build linux || darwin

package writer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

func TestDescribeCurrentCommit(t *testing.T) {
	dir, review, _ := reviewFixture(t)
	head := review[6]
	args := []string{"O/R", "1", "--source", ".", "--head", head}
	calls := 0
	worker := describer{check: func(context.Context) error { return nil },
		run: func(in autofix.DescribeInput, _ context.Context, m autofix.Model, _ time.Time) (v3.ChangeText, error) {
			calls++
			if in.Scope().Head != head || m.Provider != "codex" || m.Name != "gpt-6-astra" || m.Effort != "low" {
				t.Error("wrong input or model", m)
			}
			return v3.ChangeText{Before: "The file was empty.", After: "It has content.", Seen: 1, Files: 1}, nil
		}}
	describe := func(w describer, more ...string) (string, error) {
		var out bytes.Buffer
		err := describeCommand(t.Context(), dir, append(args, more...), &out, w)
		return out.String(), err
	}
	if scope, err := describe(worker, "--check"); err != nil || calls != 0 || !strings.Contains(scope, "a.go") || strings.Contains(scope, "private content") {
		t.Fatalf("the preview called a model or showed source: %v %s", err, scope)
	}
	broken := worker
	broken.check = func(context.Context) error { return errors.New("no subscription login") }
	if _, err := describe(broken, "--model", "gpt-6-astra"); err == nil || calls != 0 {
		t.Fatal("asked a model without the subscription")
	}
	if _, err := describe(worker, "--model", "gpt-6-astra", "--effort", "low"); err != nil || calls != 1 {
		t.Fatal(err)
	}
	if s := cli(t, dir, "summary", "o/r", "1"); !strings.HasPrefix(s, "> [!NOTE]\n> 🤖 **GPT-6-Astra wrote the description of this change**") || !strings.Contains(s, "**After:** It has content.") {
		t.Fatalf("description missing from the report:\n%s", s)
	}
	args[5] = strings.Repeat("0", 40)
	if err := describeCommand(t.Context(), dir, append(args, "--model", "gpt-6-astra"), io.Discard, worker); err == nil || calls != 1 {
		t.Fatal("described another commit")
	}
}
