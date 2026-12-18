# Moving a repository to v3

Keep the v2 gateway running throughout the transfer. Upgrade every v2
`serve`, `autoreview` and `autofix` process to a build with writer capability
21 or later before taking ownership. Before relying on automatic accounting
for reviews that race a merge, upgrade every v2 command, watcher and worker
that can post, adopt or retire a review to capability 22 or later. During a
rolling upgrade an earlier adopter may have charged a command without tagging
the pending request. A merge alone cannot settle it. Verify the actual
processes on both hosts.
Wait for their capability reports and any active reviews, claims, merges
or cleanup to settle. A missing report alone cannot prove an old process
has stopped. Do not delete leases or force an enrollment through.

If a pending v2 write blocks a transfer, inspect the reported operation with
`crq debug recover-v2-write ID`. This reads GitHub without repeating the
operation. Check the recorded host and sender, the exact PR and any visible
comments. A missing comment or expired lease cannot prove that a request
failed. Only after confirming that the sender has stopped and reconciling
its result, run `crq debug recover-v2-write ID --confirm-stopped-and-reconciled
--reason "how the outcome was verified"`. Then run the takeover check again.
For an ID starting with `claim-`, follow the
[expired co-review claim procedure](v3-claim-recovery.md). It also covers
a completed or archived round that retained an old trigger lease.

Build `./cmd/crq` and `./cmd/crq-v3` as separate executables. The v2
binary remains the gateway and the agent entry point. Keep the v3 journal
on one host in a mode 0700 directory outside any synchronized checkout.
Use a different directory for each shadow, pilot or fleet writer.
From a reviewed checkout, `CRQ_INSTALL_SOURCE_DIR="$PWD" CRQ_INSTALL_V3=1 ./install.sh`
installs both binaries and the agent skill without restarting any daemon.

## Compare in shadow mode

Use a host baseline that includes the active primary. The
[example](../examples/v3/baseline.json) shows the rule shape. For live
use, start with `crq-v3 catalog` and supply permanent unscoped rules
matching the actual enabled reviewers, requirements, pacing and review-once
settings. Match the host's skip authors, labels and PR body marker to
any fleet overrides. Shadow uses those local exclusions without reading
live v2 state. Excluded PRs cannot qualify as a pilot cycle. A login-only
reviewer cannot issue a command. Keep the export,
status snapshots, comparison reports and journal private.

```sh
umask 077
crq debug state > "$private/v2.json"
crq-v3 migrate "$private/v2.json" "$baseline" | jq -e .policy > "$private/shadow.json"
crq-v3 --dir "$shadow" serve --watch "$repos" --listen 127.0.0.1:7788
```

From another terminal, apply the preview once and capture pairs close in time.

```sh
crq-v3 --dir "$shadow" policy "$private/shadow.json"
crq debug state > "$private/v2.json"
crq-v3 --dir "$shadow" status > "$private/v3.json"
crq-v3 shadow "$private/v2.json" "$private/v3.json" >> "$private/reports.jsonl"
crq-v3 shadow --summary "$private/reports.jsonl"
```

The comparison also accepts gzip files and `--repo owner/repo`. Review
coverage and capture gaps before interpreting agreement. Check different
heads, lost holds, possible duplicate requests, withdrawn evidence and
unverified stacks individually. A complete discovery scan can still have
unverified PRs. A historical completion may prevent another post without
proving the current head is clean. On a transferred private repository,
`summary_only` can leave the primary optional for this decision while its
rule still requires it. Comparison checks the underlying rule and the
mandatory current-head stand-in. Only the stand-in supplies an answer.
The shadow cannot spend a review on its own. Keep all agent routes on v2
during this observation.

Use `crq requests --window 1h` on the shared gateway to measure traffic.
Shadow reads appear under `crq-v3-shadow@host`. Active writer and
ownership requests appear under `crq-v3@host`.

### Verify a day of gateway traffic

`crq requests | jq .day` reports up to 1,440 completed minutes for the
current gateway process, independent of `--window`. The interval includes
`start` and excludes `end`. Neither the partial startup minute nor the
current minute counts. After a restart the interval starts over. An older
gateway omits this field.

`all` includes `v3_shadow` and `v3_active`. Each group has a `total` and,
once an hour is available, a `peak_hour`. Each peak is the largest count
for that counter in any consecutive 60 minutes. Peaks can occur at
different times. Use the combined peak directly. Adding the group peaks
or adding overlapping hourly samples can overstate usage.

`rest` and `graphql` count charged requests using the same classification
as the detailed rows. GraphQL points vary by query. The lowest observed
remaining allowances come from GitHub headers across all callers.
Missing observations leave the corresponding minimum absent. Check
`refused` and `failed` separately. A complete interval includes idle
minutes, so compare it with the shadow scans and active writer uptime
before drawing conclusions about a rollout.

```sh
crq requests | jq -e '.day | select(.complete) |
  {start, end, all, v3_shadow, v3_active, lowest_core_remaining, lowest_graphql_remaining}'
```

## Transfer a pilot

Use the exact lowercase repository list for this writer. Start with a
repository whose primary is disabled. Leave `--metered` off for that pilot.
For a gradual migration with metered reviews on both versions, use
`--shared-primary` on both `check` and `take`. See the
[account handover guide](v3-account.md) for the optional queue transfer
and new repository flags. To transfer the entire metered fleet, first
return any shared grants. Then give the entire account to a single
writer in one transaction using `--metered` on both `check` and `take`.
Other v2 metered commands will stop while this grant exists. Keep separate
non-metered pilots out of that list. See [account handover](v3-account.md)
for independent grants, recovery of ambiguous v2 commands and rollback.

For a final comparison under the exact proposed policy, add `--observe`
to `check`. Use the same scope, baseline and transfer flags you intend to
use later. Check `crq repos list` on each host first. An enrollment from
`CRQ_REPOS` can exist on only one host. Run the check there and include
that host in the handover plan. Reserve `--new-repos` for repositories
outside v2 on **every** host. Keep the output private.

```sh
repos=example/app
crq-v3 --dir "$pilot" cutover check --observe --repos "$repos" "$baseline" > "$private/preview.json"
jq '.observation | {command_offers, reports: [.reports[] | {repo, coverage, counts, alerts}]}' "$private/preview.json"
```

The command reads the current v2 revision, simulates the transfer in
memory, then checks the open PRs through the shadow gateway caller.
Each repository gets its own [shadow comparison](#compare-in-shadow-mode).
Temporary queue barriers stay out of the comparison. Operator holds
remain in force. An empty listing gives no evidence of a passing review.
Investigate alerts, different heads and unverified jobs before transfer.
Use repeated shadow samples for changes over time.

`command_offers` shows at most one candidate per reviewer across the
scope. A live send still requires the normal account reservation and
final GitHub checks. The preview never claims a slot, posts a comment,
writes a journal or changes v2. It requires the same open PR count on
every page and that many distinct PRs. It stops on an incomplete read,
a PR closing during observation, more than 120 open PRs or a two-minute
observation timeout. Retry the check or use a smaller scope.
`take` rejects `--observe` and `--fixer-report` and repeats the ownership
checks independently.

### Compare finding locations with the proposed worker

`observation.fix_checks` lists the PRs that reached `fix` in the simulation.
`automatic_blocked` covers the queue and managed-branch checks. A
`codex_problem` describes missing or unsuitable evidence for the proposal
runner. Neither field contains the review body or its file path.

For file coverage, save the [host check](v3-fixer-fleet.md#before-transferring-a-repository)
on the intended worker. Pass that private JSON report to the observing host.

```sh
crq-v3 fixer --fleet "$config" --check-host > "$private/host.json"
crq-v3 --dir "$pilot" cutover check --observe --fixer-report "$private/host.json" \
  --repos "$repos" "$baseline" | jq '.observation.fix_checks'
```

A failed host check can still supply a report. Each matching entry shows
the configured `runner`, any `host_problems` count, `excluded_pr` if the
PR is outside the worker's list, and the validator digest when configured.
Only profiles with explicit `allowed_paths` give an `in_scope` count out of
`findings`. Zero matches and missing coverage are distinct. A matching file
can still have stale evidence. Refresh the report after any change.
This comparison reads no checkout and grants no launch or publication rights.

### Transfer and activate the writer

```sh
repos=example/app
crq-v3 --dir "$pilot" cutover check --repos "$repos" "$baseline"
crq-v3 --dir "$pilot" cutover take --repos "$repos" "$baseline" > "$private/grant.json"
id="$(jq -er .id "$private/grant.json")"
crq-v3 --dir "$pilot" cutover rollback-check
crq-v3 --dir "$pilot" serve --active "$id" --watch "$repos" --listen 127.0.0.1:7789
```

`check` reads the gateway, simulates the ownership transaction and validates
the seed. `take` saves the previous enrollments, disables v2 for the entire
scope in a shared compare-and-swap, saves the exact frozen export and
creates the journal. It does not start a writer. Keep the returned ID.
The active writer verifies the original directory, host, export, repository
list and current ownership. Its ID incorporates a salted digest of the local
OS machine ID. A backup on another machine cannot activate the grant even
if that machine has the same hostname. Keep the original host available for
rollback. The imported policy stays fixed for this transfer. Operators can
[add scoped rules](v3.md#rules-on-a-transferred-writer) within those
permissions on the private writer socket. When fleet
exclusions change, restart the v3 writer to refresh the affected observations.
A failed or interrupted takeover may have fenced the repositories. Inspect
the saved handover and current enrollment before proceeding. Keep the
directory for recovery.

The migration preview and rollback rehearsal retain v2's seven-day usage
count and fair-use forecast. New transfers enforce the account cooldown,
slot, pacing and configured spending budgets. Exceeding the forecast alone
does not delay a review. Existing journals with a recorded weekly cap keep
enforcing that cap on replay and restart.

The sender reserves a command in the journal, verifies current GitHub evidence
and v2 ownership again and sends through the single-attempt gateway. GitHub
cannot atomically condition a comment on a branch head. A matching comment
can recover an uncertain response after restart. A confirmed refusal
releases the reservation without charging it. A GitHub throttle pauses
all new comments until the recorded retry time. Missing or edited receipts
stay reserved. Inspect `commands` and `pending_reviews` in `status`.
Never send the command by hand to clear a wait.
After upgrading, an already confirmed, silent Codex request can qualify
for [one automatic retry](v3.md#unanswered-codex-requests) on the same commit.
Both receipts remain visible in `commands` and share one outstanding review.
The metered slot lasts at most the v2 in-flight timeout from the original
post. An unanswered receipt still blocks rollback and fixes for that head.

Install the [agent route](v3-agent.md) only after verifying the active
writer and its private socket. Confirm that `crq feedback` names the expected
PR and full head on each client. Use the [second machine instructions](v3-agent.md#use-a-second-machine)
if the checkout and the writer are on different hosts. Run one real review, fix, authorized push and fresh review
before expanding the rollout. Check that other repositories still use v2.
A PR with no findings tests the review path alone.

## Unattended fixes

Before fencing the repository, [check the proposed host](v3-fixer-fleet.md#before-transferring-a-repository)
with `crq-v3 fixer --fleet "$config" --check-host`. Leave v2 in place
while addressing local setup failures. Run the full `--check` after transfer.

For a transferred repository, `crq autofix list` shows `v3_owner: true`
and `enabled: false` because v2 cannot launch a fix. Check
`configured_enabled` for the shared switch. V3 also requires permission
in the import and a host on the active writer's allowlist.
Pick a runner before allowing a host to claim work. The writer enforces the
choice for both explicit and unattended fixes.

- `--allow-autofix "example/app@buildhost:codex"` permits the
  [bounded proposal runner](v3-codex.md). It receives excerpts for located
  findings. Only the coordinator can edit the checkout.
- `--allow-autofix "example/app@buildhost:t3"` permits a T3 session. An omitted
  suffix also selects T3. Verify the actual provider permissions first.

Run the [fleet readiness check](v3-fixer-fleet.md) and inspect active
claims before transferring any more repositories. Start with one eligible
PR and one worker. This example launches a T3 worker and keeps its result local.

```sh
crq-v3 --dir "$pilot" fixer example/app --provider "$provider" --model "$model" \
  --effort high --prs 12 --concurrency 1 --once
```

Omit `--once` for continuous operation. Each attempt owns its receipt and
private detached checkout. A question, ambiguous push, failed validation or
recoverable interruption leaves the work available for inspection. Use the
[receipt recovery commands](v3.md#opt-in-t3-fixes). A cancellation request
alone cannot prove T3 stopped.

Only enable `--publish --validate "$validator"` after reviewing a real
result, testing a known failure and checking deployment triggers. Use an
[isolated JSON validation profile](v3-validation.md) for either runner.
The proposal runner requires one. Keep the approved profile, optional
dependency archive and toolchains outside the checkout.

For compatibility T3 can also use an operator-trusted absolute executable. A
private copy of the verified bytes runs each time. Use absolute paths to
any companion files. The validator
receives no arguments and runs in a disposable worktree at the proposed
commit with a temporary home, `PATH`, `CRQ_REPO`, `CRQ_PR`, `CRQ_BASE`
(the original PR head) and `CRQ_COMMIT`. It must finish successfully within
30 minutes and leave a clean worktree. The executable must stay unchanged.
This process runs as the operator. A temporary home and a clean environment
do not isolate the filesystem. Sandbox tests that execute repository code.
The T3 worker also needs a trusted project and a restricted provider profile.
Check its actual permissions. A checkout path and a prompt cannot restrict
an agent's access to the host.

For both runners the publisher verifies
the receipt, branch, base, current remote head and fast-forward ancestry.
It never force-pushes. A single-use publication grant lasts six minutes.
The writer refuses a conflicting hold or acknowledgement while Git is
publishing, and Git must stop before the grant expires. Recheck the remote
head after an interruption. Expiry alone never authorizes another push.
A subsequent GitHub observation must confirm the exact new head before cleanup.

## Return ownership to v2

Drain the fixer and reconcile every receipt, pending review and cooldown.
Stop the active writer. Archive its complete private directory, including
`handover.json`, `frozen-v2.json`, `events.jsonl` and any retained checkouts.
Keep it at the original path for rollback. Use the exact frozen bytes for
offline rehearsal. Never restore an old export over a newer fleet state.

```sh
crq-v3 rehearse "$pilot/frozen-v2.json" "$baseline" "$pilot/events.jsonl"
crq-v3 --dir "$pilot" cutover rollback-check
crq-v3 --dir "$pilot" cutover rollback
```

For a fenced journal, `rehearse` keeps full fleet history under
`frozen_v2`. Read `rollback.repos` for the transfer scope. The rehearsal
tries the PR and receipt transfer on a private copy of the export. When
`rollback.holds_projected` is true, `rollback.held` includes any PR that
would be parked on return. If the transfer fails, the list includes only
holds recorded in the export and journal. Inspect `rollback.blockers` for
the reason.

For a shared account transfer, `rollback.shared_primary` verifies the
initial registration in the frozen export. The rehearsal reports account
cooldowns and pacing separately from the ordinary v2 slot hold. Use the
live check to verify that the writer returned its last borrowed slot.

Rehearsal always uses the last journal timestamp. For a cooldown, wait
until the relevant time in `rollback.recheck_after`, then run the live
`cutover rollback-check` with the v3 writer stopped. Replaying the same
files cannot advance the clock. A primary-off pilot leaves the metered
account and work on other repositories with v2. Keep that gateway running.

The live check requires the exclusive journal lock. Rollback restores
enrollments and transfers spend, holds and command history in one v2
transaction. It can park a PR for reconciliation instead of inventing a
clean verdict. Inspect those holds, confirm v2 ownership and remove only
the routes for that transfer. An old writer cannot reclaim a released grant.
Use a fresh directory for any subsequent transfer.
