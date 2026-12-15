# Handing off the metered reviewer

Follow the [rollout procedure](v3-rollout.md) for host readiness, private
directories and the baseline policy. Each active writer owns one fixed list
of repositories. Independent writers can run at the same time when their
lists are disjoint. Choose one of the following ways to share the account.

## Gradual transfer

Use `--shared-primary` while v2 still needs to send primary requests. Use a
fresh private directory for each writer. Keep the earlier writer running
when adding a second, disjoint group. Repeat the exact arguments from the
check when taking ownership.

```sh
crq-v3 --dir "$metered" cutover check --repos "$repos" --shared-primary --carry-queue "$baseline"
crq-v3 --dir "$metered" cutover take --repos "$repos" --shared-primary --carry-queue "$baseline"
crq-v3 --dir "$metered" cutover rollback-check
```

V3 records a local receipt before asking v2 for the account slot. The
grant names one request and survives a crash. The writer rechecks the
grant immediately before sending. Once it has recorded the outcome, it
returns the account and preserves pacing, cooldowns and the in-flight
window. A lost reply counts once. Restart the original writer to recover
the matching comment without posting again. An unanswered request can
outlive its slot. It still blocks rollback.

`--carry-queue` freezes unsent queued and retry rounds in v2 and imports
their ordering and eligibility times. Operator holds stay in place.
Outstanding writes, reviews and fix claims must finish first. A stopped
writer's rollback removes only unchanged transfer holds.

For an unwatched repository, include it in both `--repos` and
`--new-repos`. This requires GitHub administrator access. A disabled or
excluded repository cannot use this path. Unattended fixes stay off, and
rollback restores the original unwatched state.

## Exclusive transfer

Return all shared grants before an exclusive takeover. Keep the private
directories and their journals for recovery.

For example, leave an existing primary-off pilot on its original grant.
Put the remaining repositories that need the primary together in one list.
Check that list with the same flags and policy you intend to use for takeover.

```sh
crq-v3 --dir "$metered" cutover check --repos "$repos" --metered "$baseline"
crq-v3 --dir "$metered" cutover take --repos "$repos" --metered "$baseline"
```

The account grant blocks v2 primary requests across the fleet, including
manual requests outside the list. It carries forward prior spend, the
last fire and account cooldown. V2's seven-day forecast remains advisory.
An older journal that already recorded a binding allowance keeps that
allowance. A separate primary-off writer can start or roll back without
moving the grant. Omit `--metered` for both of its commands.

## Private repositories on a summary-only plan

On a transferred private repository, a verified primary bot's generated
Free-plan footer can leave review to the required co-reviewers, as in v2.
At least one must require an answer on every head. The effective primary
status becomes `summary_only` and its mode becomes optional for that
snapshot. It supplies no answer and spends no quota. The saved policy
stays intact. A missing footer restores the usual requirement. If a
required primary was cooling down at first observation, co-review
can start immediately. The primary retains its own response window
after cooldown, shown as a reviewer-specific `deadline` if it differs.

An existing request, active review or recorded finding still matters.
An automatic-review skip on its own never permits this exception.

## Reused review summaries

CodeRabbit can start and finish a review between observations, including
before the first read after a transfer. When a clean summary reuses a
comment older than the request or confirmation, the writer can recover
the start from the comment's complete edit history. The previous revision
must introduce a new run for this exact commit in a later second than
the cutoff. Every revision must come from the same bot and the latest
text and edit time must match the PR read. The writer reads up to ten
pages of 25 revisions. Incomplete or ambiguous history leaves the old
comment unable to prove a fresh answer. If a confirmation started while
delivery was pending, a run that began before confirmation can only
settle the original request.

The journal records the recovered start with the answer. Restart and
repeated reads of that revision need no new history query. A cosmetic
edit cannot move the answer forward and removing the comment withdraws
the answer.

## Refused reviews

An account warning pauses the reviewer across the fleet. A short quota
reply uses the reported delay plus one minute, or an hour if it gives no
delay. The window starts when the bot wrote or edited the reply. A later
reaction cannot restart it. A skipped incremental review or a reply that
there are no files to review leaves a notice. The help text common to
these replies cannot establish which commit the bot reviewed.

A generated refusal that includes a new run ID and the exact reviewed commit can
retire the matching command after GitHub confirms delivery. The run must
first appear in a later second than both reservation and delivery. For
a reused comment the writer checks GitHub's edit history back to creation.
Every revision must come from the same bot. Missing, redacted, ambiguous
or incomplete history leaves the receipt pending. Refusals and cancellations
use the same limit as clean reviews, up to ten pages of 25 revisions.
The latest revision must match the observed body and its
edit time. Other metadata may advance GitHub's update time independently.
Reusing a run ID across comments disqualifies that run.
The writer checks edit history only after confirming delivery. A countdown
edit still updates the account cooldown.
A refusal cannot settle a running
review, erase the charge or count as a review answer. After cooldown,
normal policy and the round deadline
decide whether another command is eligible. An undated warning or a
message with no matching run leaves the receipt pending.

Closing a PR alone never retires a posted command. If the bot replaces an
active review with a cancellation because the PR closed, the writer checks
the complete edit history of that comment. The immediately preceding
revision must introduce a new run on the same full commit after delivery.
If a walkthrough exists, its assessment must also name the closed head.
When cancellation precedes the first walkthrough, the generated footer
follows the failure directly and the preceding revision supplies the commit.
This retires the attempt and preserves its charge without creating an answer
or an account cooldown.

## Before takeover

A pending v2 write can still reach GitHub even after its lease ends.
Inspect the exact ID reported by the check with
`crq debug recover-v2-write "$write_id"`. Follow the
[v2 recovery steps](v3-rollout.md) only after confirming the sender has
stopped and verifying the outcome. Repeat the check before taking ownership.

## After takeover

An imported PR can have historical trigger comments with no reliable
timestamp or head. The writer holds that PR. Read the IDs and reviewer
names over the active writer's private socket.

```sh
crq-v3 --dir "$metered" reconcile-v2 "$repo" "$pr"
```

Compare each comment ID with the original GitHub conversation, reviewer
activity and the private frozen export. Verify that each request has
finished or was canceled. A missing comment or elapsed deadline alone
does not establish that. Keep the evidence privately. Use the exact head
and every listed ID, comma-separated, then record how you checked them.

```sh
crq-v3 --dir "$metered" reconcile-v2 "$repo" "$pr" "$head" --ids "$ids" --reason "$evidence"
```

The command rechecks the live grant and GitHub snapshot. On older
journals, `needs_receipt_refresh` means an undated command may have hidden
an earlier review. Reconciliation removes the synthetic cutoff and reads
GitHub again with the hold in place. If a review is still active or a read
fails, inspect the PR again before retrying.

A head change can leave an old GitHub check marked as running even after
its cancellation. If the output includes `cancel_prior`, verify **each**
listed prior run was canceled, then include `--cancel-prior "$digest"` with
that exact value and record how you verified the cancellations in the reason.
A live check on the current head or an outstanding v3 receipt must settle
first. Changes to the listed runs invalidate the digest.

Success records a SHA-256 digest of the verification request and leaves
the PR held. It grants no review verdict. If `held_in_v2` is true,
inspect the separate operator or budget hold in the frozen export.
Only after that restriction has been cleared should the operator run
`crq-v3 --dir "$metered" unhold "$repo" "$pr" "$head"`.

## Returning ownership

Drain the writer, stop it and keep its directory on the original host.
Run `crq-v3 --dir "$metered" cutover rollback-check` before
`crq-v3 --dir "$metered" cutover rollback`. The stopped journal provides
the delivery IDs and new spend. Restoring v2 preserves later cooldowns,
prior charges and unrelated grants. Never clear an enrollment marker by hand.
