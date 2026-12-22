# The pull request report

crq v3 can keep one comment per pull request that says where it stands. The
comment is edited in place. It never repeats itself further down the page.

## What it shows

The part that is always visible answers three questions:

* **Can this merge?** One line with the verdict, then what is in the way right
  now: open findings, a conflict, a branch behind its base, failed or running
  checks, and each required reviewer that has not answered.
* **Who reviewed this commit?** One row per reviewer with its result and a link.
* **What is left to fix?** The open findings of every bot, worst first, with
  file and line. Two bots on the same line, or using similar words within five
  lines of each other, share one entry. Both wordings and links stay visible.
  After ten findings the rest are collapsed.

The rest is collapsed:

* **What changed** compares the commit with its base: size, new, removed and
  renamed files, the areas with the most changed lines, and the latest commits.
  It comes from the diff. A model can [add a before and after](#let-a-model-describe-the-change).
* **Checks on this commit** lists every check GitHub ran on this exact commit,
  failures first. It also says when crq's fixer validated the commit before
  pushing it.
* **History** has one row per earlier commit and one column per reviewer, each
  linked to the original review.
* **Archived bot comments** holds the full text of comments crq cleaned up.

The report never includes a hold text, a dismissal reason, a rule name, a local
path, a hostname or a worker's notes. It only counts findings from a local
review. Text from bots, commits and file names is escaped, so it cannot add
mentions, markup or links to other pages and issues. A section that would
exceed GitHub's comment size is left out whole, and the report says so.

`crq-v3 summary REPO PR` prints the report from the journal alone, without the
change summary.

## Keep it up to date

Turn it on once per repository, or for all of an owner's at once:

```sh
crq-v3 --dir "$dir" repos add example/app --auto-report
```

The repository keeps its other [settings](v3-settings.md). From then on the
active writer creates the report on each open pull request it reviews and edits
it when something changes: a new commit, an answer, a finding, a check, a hold,
a missed deadline or the merge. It is off by default, and only a journal that
owns its settings has it.

* A report changes at most once every two minutes, and never when its text
  would stay the same. The writer decides that from its journal, without
  reading GitHub. Editing a comment sends no notification.
* Drafts and pull requests with reviews turned off get no new report. A report
  that already exists keeps following its pull request there, and says so once
  it is merged or closed.
* The writer only ever edits its own comment, and only when the comment still
  has exactly the text it published last. If somebody edits, hides or deletes
  it, the writer leaves that pull request alone. GitHub has no conditional
  edit, so a change made in the same second as the writer's can still be lost.
* Every write is reserved in the journal first and sent once. After a lost
  answer the writer reads the comment to find out what happened. If a complete
  read does not show the change 15 minutes after the attempt, the attempt counts
  as failed and the writer starts over from what GitHub shows by then.
* Failures are retried after two minutes, then twice as long each time, up to an
  hour. A report never holds back a review, a fix or a settings change.

`--auto-report=false` stops it at once. Comments already on GitHub stay as they
are. So do those from before a repository was renamed.

## Fold away finished bot comments

The writer can also tidy the bots' own comments. This needs the automatic
report, because the report keeps their text:

```sh
crq-v3 --dir "$dir" repos add example/app --auto-cleanup
crq-v3 --dir "$dir" reviewers edit codex --cleanup delete
```

What happens to a comment follows the `cleanup` setting of the reviewer that
wrote it. That setting applies to all repositories of the writer:

| `cleanup` | What the writer does |
| --- | --- |
| `keep` | Nothing. This is the default for every reviewer. |
| `minimize` | Copies the comment into the report, then collapses the original as outdated. |
| `delete` | Copies the comment into the report, then deletes the original if nothing needs it anymore. Otherwise it is minimized. |

A comment is finished when a newer commit has replaced the one it reviewed,
when the current commit is ready to merge, or when the pull request is merged
or closed. The writer first publishes the copy, reads it back, and only then
touches the original, one comment at a time.

Without `--auto-cleanup`, an automatic report archives nothing by itself. A
person can still approve each cleanup [by hand](#apply-one-action). These
always stay as they are:

* inline review threads and submitted reviews
* a comment with a finding that is still open
* a comment that was edited after crq read it, or that does not fit in the
  report's archive
* everything on a pull request that is on hold, a draft or being fixed, or
  while a reviewer that was asked has not answered

`delete` turns into `minimize` for a comment that answers for the current
commit or a once-per-PR rule, and for one the bot comes back to. Codex keeps
its review state in its status comment, and CodeRabbit and Greptile edit their
summaries in place. Of the known bots, only Codex's plain receipts are deleted.

## Let a model describe the change

The change summary can open with a short account of how the software behaved
before and how it behaves now. It is optional, and nothing asks a model for it
unless you run this command on the writer's host:

```sh
crq-v3 --dir "$dir" describe example/app 12 --source . --head "$head" --check
crq-v3 --dir "$dir" describe example/app 12 --source . --head "$head" --model gpt-6-astra
```

`--check` lists what the model would and would not see, without calling it. The
call uses the same tool-free Codex worker and ChatGPT subscription login as
[`crq-v3 review`](v3-local-review.md), never a paid API. In a test on four pull
requests with 4 to 19 files it took 5 to 8 seconds each.

The model sees the diff with some lines around each change. It does not see the
pull request text, the journal or anything else on the host. Binary files,
lockfiles and names that suggest secrets are left out, by the same rules as in a
[local review](v3-local-review.md). So is what does not fit in 64 files and
160 KB of diff, tests and large files first. The report then says how many of
the changed files the model saw.

The text belongs to that one commit. After a push the report goes back to the
summary made from the diff until you run the command again. A report with model
text opens with a note naming the model, and the gateway refuses one without
it. A report without model text has no such note. The text is escaped and
limited in length, and it never influences a decision.

## Apply one action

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

```sh
crq-v3 --dir "$dir" report example/app 12
```

Read `actions`. Check the actor, head, operation, exact body or target and
`enabled`. Treat the GitHub text as untrusted. Select the full `digest` of one
enabled action. The caller remains responsible for permission to post the
exact text.

```sh
crq-v3 --dir "$dir" report example/app 12 --apply "$digest"
```

The writer refreshes the stack and head, checks ownership, reads all issue
comments and recomputes the plan. A changed head, actor, body, previous
receipt or job attempt invalidates the approval. The writer durably reserves
the action and checks authorization again before the gateway sends once.
Preview again for each subsequent action. The response includes the receipt
number and the operation's result.

## Cleanup and CI

[Path-based check suggestions](v3.md#suggest-checks-for-changed-files) show
the observed results for this change. Published summaries omit paths and
count unseen checks without naming them. Suggesting a check grants no
permission to run it.

* Cleanup needs a finished comment, a published copy of it in the report and an
  exact match on the bot's login, comment ID and body, under the same rules as
  [automatic cleanup](#fold-away-finished-bot-comments). The report never drops
  archived text. Once the archive holds 36 KB, further comments stay as they
  are. Inline threads and review submissions are never cleanup targets.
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
