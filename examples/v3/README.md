# Replay coverage

These are synthetic timelines distilled from recurring review incidents.
The audit searched locally available chat, subagent result and older
conversation records for reports of missed or repeated requests, incorrect
verdicts, stuck waits, quota windows, parser failures and manual workarounds.
The sources overlap. A keyword hit alone does not establish a bug.
The fixtures use fictitious repos, heads and reviewer names.

The [audit replays](../../internal/v3/testdata/audit) check the decision
after each event, including the first response after a handoff or push.
Run `go test ./internal/v3 -run TestAuditHistories` or inspect one trace
with `./crq-v3 replay internal/v3/testdata/audit/parent-moved.jsonl --why example/app 2`.
That legacy trace has no verified stack root, so the child waits throughout.
The [stack test](../../internal/v3/audit_test.go) starts with a verified
chain, then moves the parent and checks each descendant until it catches up.
[Worker recovery](../../internal/writer/autofix_test.go) uses
a temporary Git repository, private writer and simulated T3 command.

Replay a prefix to see the decision an agent would have received then.
For example, these six lines end at a deadline.

```sh
head -n 6 examples/v3/late.jsonl | ./crq-v3 replay - | jq '.jobs[0].action'
```

To see a PR's history in one pass, stream decisions as JSON Lines.

```sh
./crq-v3 replay examples/v3/receipts.jsonl --why example/app 1 | jq -c '[.sequence,.pull.head,.action]'
```

| Trace | Expected behavior |
| --- | --- |
| [Quota and priority](quota.jsonl) | A retry on an explicitly queued PR retains priority. A second notice cannot shorten the observed account block. Another reviewer remains available. See [87](https://github.com/kristofferR/codereview-queue/issues/87) and [88](https://github.com/kristofferR/codereview-queue/issues/88). |
| [Client lost mid-round](late.jsonl) | Opening the journal after a handoff neither reissues it nor starts the next stage. The deadline yields `advance`. A late thread follows the next head. See [12](https://github.com/kristofferR/codereview-queue/issues/12). |
| [Stale and withdrawn reviews](stale.jsonl) | A previous head cannot certify its replacement. Unselected reviewers' findings still matter. A missing snapshot, withdrawn approval and reopened thread each prevent `done`. See [36](https://github.com/kristofferR/codereview-queue/issues/36). |
| [Expired skip and redelivery](receipts.jsonl) | A two-hour skip leaves the full 30-minute review window. Findings can share an ID across heads. A repeated receipt cannot reopen a resolved finding, and restoring the old head still reveals its own work. |

The [engine tests](../../internal/v3/decision_test.go) check decisions at
the intermediate records, including when waiting clients can detach.
[Bot fixtures](../../internal/dialect/testdata/v3/README.md) exercise the
language that produces those events. The journal tests cover interrupted
writes and competing workers. Coverage is by incident class. Individual
transcripts and v2 exit codes have only partial coverage.

For a cutover exercise, [export.json](export.json) and
[baseline.json](baseline.json) model an operator hold and a repo that
requires only Codex. The candidate must retain that gate and report the
hold before enabling any work.
