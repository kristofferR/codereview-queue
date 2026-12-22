package writer

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"testing"
)

func TestCheckoutContract(t *testing.T) {
	var spec struct {
		Version  int
		Entry    string
		Commands map[string]struct {
			Argv           []string
			AcceptsReceipt bool `json:"accepts_receipt"`
			Writes         []string
			Result         string
		}
		Receipt struct{ Argv []string }
		Actions map[string]struct {
			Then string
			Stop bool
		}
	}
	t.Setenv("HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("CRQ_DIR", "")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"contract", "--json"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &spec); err != nil || spec.Version != 2 || spec.Entry != "next" {
		t.Fatalf("checkout contract: %v %s", err, out.String())
	}
	if err := run(t.Context(), []string{"contract", "extra"}, nil, io.Discard); err == nil {
		t.Fatal("accepted unknown contract argument")
	}
	for _, action := range []string{"fix", "hold", "wait", "push", "blocked", "done"} {
		step := spec.Actions[action]
		if action == "blocked" || action == "done" {
			if !step.Stop || step.Then != "" {
				t.Fatalf("unexpected continuation after %s", action)
			}
		} else if step.Stop || spec.Commands[step.Then].Result != "action" {
			t.Fatalf("no checkout step after %s", action)
		}
	}

	// Exercise the published argument vectors, including receipt reuse.
	f := newAgentFixture(t, true)
	for _, key := range []string{"CRQ_V3_AGENT_ID", "T3CODE_THREAD_ID", "CODEX_THREAD_ID"} {
		t.Setenv(key, "")
	}
	f.seed(f.findings("Example body", "one", "two"))
	values := map[string]string{"REPO": "o/r", "PR": "1", "FINDING_ID": "one", "REASON": "intended behaviour"}
	invoke := func(op string) []byte {
		t.Helper()
		c, ok := spec.Commands[op]
		if !ok || len(c.Argv) == 0 || c.Argv[0] != op || !agentInvocation(op, ForAgents(op, c.Argv[1:])) {
			t.Fatalf("unknown operation %q", op)
		}
		args := append([]string(nil), c.Argv...)
		if c.AcceptsReceipt && values["RECEIPT"] != "" {
			args = append(args, spec.Receipt.Argv...)
		}
		for i, key := range args {
			if val, ok := values[key]; ok {
				args[i] = val
			}
		}
		return []byte(cli(t, f.dir, append([]string{op}, ForAgents(op, args[1:])...)...))
	}
	for _, op := range []string{"why", "status", "feedback"} {
		var result struct{ Head string }
		if c := spec.Commands[op]; len(c.Writes) != 0 || c.Result == "action" || json.Unmarshal(invoke(op), &result) != nil || result.Head != f.p.Head {
			t.Fatalf("%s inspection failed", op)
		}
	}
	if f.reads.Load() != 0 {
		t.Fatal("inspection initiated a refresh")
	}
	var next agentReport
	if err := json.Unmarshal(invoke(spec.Entry), &next); err != nil || next.Action != "fix" || next.Receipt == 0 {
		t.Fatalf("no claim: %+v %v", next, err)
	}
	values["RECEIPT"] = strconv.FormatUint(next.Receipt, 10)
	var result agentReport
	if err := json.Unmarshal(invoke(spec.Actions["hold"].Then), &result); err != nil || result.Receipt != next.Receipt || result.Action != "fix" {
		t.Fatal("wait did not retain claim", err)
	}
	if err := json.Unmarshal(invoke("dismiss"), &result); err != nil || len(dismissedIDs(result)) != 1 {
		t.Fatal("did not record dismissal", err)
	}
	result = agentReport{}
	if err := json.Unmarshal(invoke("unclaim"), &result); err != nil || result.Work == nil || !result.Work.Acknowledged || result.Receipt != 0 {
		t.Fatal("did not release claim", err)
	}
}
