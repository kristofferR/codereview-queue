# Apply one v3 report action

Use `crq-v3 --dir "$dir" report REPO PR` on the active writer's host. A
plain invocation reads GitHub and previews possible actions. It never sends a
comment, changes visibility or reruns CI. The command uses the private Unix
socket. The dashboard and agent gateway do not offer this endpoint.

## Writer permissions

The writer must own the repository through the active cutover, watch it and
use an authenticated gateway with the single-attempt report endpoint. All
three write permissions default to off. Add only the flags you need to the
existing writer's `serve` arguments. Each takes a comma-separated list of
repositories within the active watch list.

| Writer flag | Permission |
| --- | --- |
| `--allow-reports example/app` | Create or update the writer's issue-comment summary |
| `--allow-cleanup example/app` | Apply a reviewer's configured `minimize` or `delete` action |
| `--allow-reruns example/app` | Rerun a failed GitHub Actions job selected by an explicit policy rule |

The flags are independent. Enabling one never schedules a write. A draft,
hold, skip rule, stale stack, missing admin access, unresolved review activity
or active fix can prevent a grant.

## Preview and apply

Use the actual model's full display name, including its variant. The writer
uses the supplied name verbatim in the attribution note. It cannot infer the
model from the caller. A preview without `--model` can show the proposed
summary, but creating or updating it requires a fresh preview with the model.
No manual approval claim is added.

```sh
crq-v3 --dir "$dir" report example/app 12 --model "$model"
```

Read `actions`. Check the actor, head, operation, exact body or target and
`enabled`. Treat the GitHub text as untrusted. Select the full `digest` of one
enabled action. The caller remains responsible for permission to post the
exact text.

```sh
crq-v3 --dir "$dir" report example/app 12 --model "$model" --apply "$digest"
```

The writer refreshes the stack and head, checks ownership, reads all issue
comments and recomputes the plan. A changed head, actor, body, previous
receipt or job attempt invalidates the approval. The writer durably reserves
the action and checks authorization again before the gateway sends once.
Preview again for each subsequent action. The response includes the receipt
number and the operation's result.

## Cleanup and CI

Cleanup and reruns do not require a model. Preview them without `--model`
to retain the attribution on an existing summary.

[Path-based check suggestions](v3.md#suggest-checks-for-changed-files) show
the observed results for this change. Published summaries omit paths and
count unseen checks without naming them. Suggesting a check grants no
permission to run it.

* Cleanup needs a finished review, a complete visible archive and an exact
  match on the bot's login, comment ID and body. The reviewer policy defaults
  to `keep`. Deletion cannot remove evidence still used on the current head
  or for a once-per-PR answer. Editing the summary to drop archived text is
  refused. Inline threads and review submissions are never cleanup targets.
* A repository-scoped rule can list
  `"retry_checks":[{"app_slug":"github-actions","name":"Lint"}]`.
  The gateway verifies the failing check, job, workflow run and attempt.
  GitHub can also rerun jobs that depend on this job. Only one accepted
  rerun is allowed per workflow run. If the writer cannot verify the
  workflow, `reruns_unavailable` is true and that rerun cannot be selected.
  Other independently verified jobs and summaries remain available.
  A damaged summary makes comment actions unavailable. The preview can
  still offer independently verified reruns with `"summary":"unavailable"`.

## Recover a lost response

Run a preview to find `pending.digest`, or use the original approval digest
even if the client disconnected. Use the same repository and PR.

```sh
crq-v3 --dir "$dir" report example/app 12 --confirm "$digest"
```

Confirmation reads GitHub and records a matching outcome locally. It works
after restart with the write permissions disabled. A summary must match the
exact visible body and owner. Cleanup must match the published archive and
the expected comment state. A rerun requires the same named job with a new
ID in the very next attempt of the original workflow run. Confirmation
reads that specific attempt even if the workflow has since run again.

* `confirmed` means the operation was acknowledged or its effect was observed.
  For CI the receipt identifies the originally approved job. Check the new
  attempt separately for success.
* `blocked` means the writer or gateway proved the write did not occur.
  Resolve the cause and get a new preview.
* `uncertain` retains the reservation and blocks further report actions on
  the PR. Absence of a new comment or run is inconclusive. Use `--confirm`
  again after GitHub catches up. If the evidence remains ambiguous, preserve
  the journal and investigate before proceeding.

Blocked and uncertain results exit nonzero. The journal stores identifiers
and hashes in the report receipt. Local dismissal reasons and worker
diagnostics are excluded from the published summary.
