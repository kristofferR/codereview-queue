# Handing off the metered reviewer

Follow the [rollout procedure](v3-rollout.md) for host readiness, private
directories and the baseline policy. Each active writer owns one fixed list
of repositories. Independent writers can run at the same time when their
lists are disjoint and at most one owns the metered account.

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
crq-v3 --dir "$pilot" reconcile-v2 "$repo" "$pr"
```

Compare each comment ID with the original GitHub conversation, reviewer
activity and the private frozen export. Verify that each request has
finished or was canceled. A missing comment or elapsed deadline alone
does not establish that. Keep the evidence privately. Use the exact head
and every listed ID, comma-separated, then record how you checked them.

```sh
crq-v3 --dir "$pilot" reconcile-v2 "$repo" "$pr" "$head" --ids "$ids" --reason "$evidence"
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
`crq-v3 --dir "$pilot" unhold "$repo" "$pr" "$head"`.

## Returning ownership

Drain the writer, stop it and keep its directory on the original host.
Run `crq-v3 --dir "$metered" cutover rollback-check` before
`crq-v3 --dir "$metered" cutover rollback`. The stopped journal provides
the delivery IDs and new spend. Restoring v2 preserves later cooldowns,
prior charges and unrelated grants. Never clear an enrollment marker by hand.
