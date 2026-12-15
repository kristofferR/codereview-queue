# Recover an abandoned co-review claim

A refused trigger can leave a retry delay behind after cancellation.
During [v3 takeover](v3-rollout.md), a `claim-…` ID identifies one
expired co-review claim on a terminal or archived v2 round. Keep the
gateway and current daemons running. The ID is valid only for the exact
round, reviewer and claim shown by the check.

Inspect the full ID from the takeover error.

```sh
crq debug recover-v2-write "$claim_id"
```

Check the repository, PR, head, reviewer, timestamp and visible comment
IDs. `actor` identifies the authenticated GitHub administrator. The old
claim does not identify its sender. Check the relevant hosts and GitHub
conversation to establish that the original posting attempt ended and
its outcome is accounted for. Expiry and an empty comment list alone
cannot establish this.

Leave the claim in place if the output includes `blocked` or the outcome
is unclear. A live owner, pending write, unverified writer, changed
repository, or ambiguous trigger prevents recovery. Each matching trigger
must be an unedited comment by the authenticated account, with an ID
recorded for that reviewer on exactly one terminal round of this PR.
The check includes earlier repository names, commands replaced by retries,
and registry defaults and aliases for disabled reviewers. Check any
historical custom commands that are no longer in the configuration yourself.

Only after an operator verifies the outcome, run

```sh
crq debug recover-v2-write "$claim_id" --confirm-stopped-and-reconciled \
  --reason "$verification_evidence"
```

The command checks GitHub again, then rechecks the claim and its owners
inside the shared state update. It clears only that claim. Existing
comments, command receipts, pending writes, holds and leases stay intact.
Run the takeover check again. If the ID changed, inspect the new ID
before deciding whether to confirm it.
