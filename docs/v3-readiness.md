# Is a repository ready for v3?

Decide separately for reviews, interactive fixes and unattended pushes.
Moving a repository stops its v2 fixer. If that fixer is in use, keep v2
in charge until its replacement can handle the work you depend on.
The [rollout guide](v3-rollout.md) has the commands for each step.

## Evidence to collect before a transfer

1. **Compare the same commits.** [Run shadow](v3-rollout.md#compare-in-shadow-mode)
   with the current reviewer settings and exclusions. Check coverage, read
   failures, holds, unanswered commands and mismatched heads before counting
   agreement. An empty repository can test discovery. Use a real open PR to
   verify that a review reaches the expected decision.
2. **Check capacity.** [Measure gateway traffic](v3-rollout.md#verify-a-day-of-gateway-traffic)
   while all intended consumers are running. Check the metered reviewer's
   [account window](v3-account.md) separately. A long queue can exhaust a
   mandatory review deadline before dispatch. Choose a [deadline policy](v3.md#review-deadlines)
   for that reviewer. Keep a required fallback if a timed skip is acceptable. Use
   [offline replay](v3.md#replay-and-cutover) to compare a proposed window
   with the current rules and preserve evidence of the original decision.
3. **Preview ownership.** Run [cutover check](v3-rollout.md#transfer-a-pilot)
   with `--observe` and the intended scope. Inspect incomplete comparisons,
   held work and [pending v2 writes](v3-account.md#before-takeover).
   In a mixed fleet verify every process that can post or retire work,
   including one-shot clients. For a gradual transfer of metered repositories,
   use [shared account slots](v3-account.md#gradual-transfer).
4. **Prove the fix path if needed.** Run the
   [host checks](v3-fixer-fleet.md#before-transferring-a-repository) under
   the intended worker account. Compare the report with
   [current findings](v3-rollout.md#compare-finding-locations-with-the-proposed-worker).
   Run [`crq-v3 validate`](v3-validation.md) with the exact branch SHA.
   Repeat with the SHA of a disposable local commit containing a known
   regression. Check that the intended test fails. Uncommitted edits
   never enter the exported test tree. A default-branch
   pass can hide a changed lockfile, missing workspace or new test dependency.
   Review the file list, branch permissions and consequences of a push.

## What the pilot proves

After the approved transfer, keep private copies of the frozen export
and journal. Use the [offline rehearsal](v3.md#replay-and-cutover) to
identify blockers. Treat the hold list as projected only when
`rollback.holds_projected` is true. Only the
[stopped writer check](v3-rollout.md#return-ownership-to-v2) can confirm
that live handback is available.

**Reviews.** Verify `crq why REPO PR` from each client. Match the
observed head, completed reviews, findings and merge checks against GitHub.
A review-only pilot can finish here.

**Interactive fixes.** Use [`crq next`](v3-agent.md) in the owning
checkout. Follow a real finding through a saved fix and an authorized
fast-forward. Check the acknowledgement and fresh review on the new head.

**Unattended fixes.** Start with [one worker and one PR](v3-fixer-fleet.md)
with publication disabled. Inspect the assigned evidence and the actual
patch. Only enable publication after verifying the runner's permissions,
the exact validator and the target branch. Before expanding publication,
verify one authorized worker push, match the remote head to the validated
commit and check that the writer acknowledged the receipt. Verify the new
head's review separately.

[Stack updates](v3-stacks.md),
[comment cleanup and CI reruns](v3-reports.md) have separate permissions.
PR merges remain operator decisions unless a repository opts in to
[automatic merging](v3-merge.md).

## Scope of the rewrite

Use these checks to evaluate the concerns in the
[v3 proposal](https://github.com/kristofferR/codereview-queue/issues/89).

| Concern | What to verify |
| --- | --- |
| [Discovery beyond 1,000 PRs](https://github.com/kristofferR/codereview-queue/issues/3) and [exclusions](https://github.com/kristofferR/codereview-queue/issues/85) | The [discovery tests](../internal/v3/github/discover_test.go) cover 1,090 PRs and partial results. Compare skipped authors, labels, drafts and body markers on the actual hosts. |
| [Bot behavior lab](https://github.com/kristofferR/codereview-queue/issues/11) | [Replay fixtures](../examples/v3/README.md) and [captured formats](../internal/dialect/testdata/v3/README.md) reproduce incidents offline. New vendor formats still need verified examples. |
| [Interrupted loops](https://github.com/kristofferR/codereview-queue/issues/12) and [agent workflow](https://github.com/kristofferR/codereview-queue/issues/42) | The writer owns the wait. Retain the [checkout receipt](v3-agent.md#discover-the-checkout-protocol) across disconnects. An expired lease can still own work. An unbound skip notice cannot settle a request or prove that a commit was reviewed. |
| [Self-heal after a push](https://github.com/kristofferR/codereview-queue/issues/36) | [Dispatch](../internal/v3/dispatch/evidence.go) uses prior activity and the configured grace period. A prior answer only satisfies a later head under an applicable once-per-PR rule. |
| [Mixed versions](https://github.com/kristofferR/codereview-queue/issues/37) and [multiple hosts](https://github.com/kristofferR/codereview-queue/issues/70) | One writer owns each repository. The [second machine](v3-agent.md#use-a-second-machine) can use an authenticated route. Worker checkout operations need access to the private control socket. V2 still owns its state and runs the shared gateway. |
| [Estimates](https://github.com/kristofferR/codereview-queue/issues/61) | [Scoped caps](v3.md#scoped-policy) charge configured estimates and block unknown prices. Use vendor records for invoices, credit balances and actual usage. |
| [Retry priority](https://github.com/kristofferR/codereview-queue/issues/87) and [early requests](https://github.com/kristofferR/codereview-queue/issues/88) | [Retry traces](../examples/v3/quota.jsonl) exercise order and cooldown. A [verified refusal](v3-account.md#refused-reviews) can retire an attempt without erasing the charge. Unrouted repositories still follow their v2 enrollment rules. |

Keep v2 compatibility in place until every affected caller and repository
has a tested replacement. A successful pilot on one repository grants no
authority to change another repository's routes or reviewer policy.
