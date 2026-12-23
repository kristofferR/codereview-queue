# Review committed changes locally

Use this for a change before opening a PR. Supply full commit IDs from a
trusted local repository. The first command reads Git objects only. It prints
the base, head and merge base, which files the model would see and which not,
and a digest of the proposed model input. It works without a queue writer or
login.

```sh
base="$(git rev-parse 'origin/main^{commit}')"
head="$(git rev-parse 'HEAD^{commit}')"
crq review --source . --base "$base" --head "$head" --check
```

**Inspect the files before sending.** Running with `--model` sends the old and
new contents of the changed files to the selected Codex subscription model,
including lines outside the diff. Only use this for source you can share with
that provider. The names that are left out are a precaution. They cannot detect
credentials embedded in other files.

Follow the [Linux Codex setup](v3-codex.md#prepare-the-linux-host) to
configure an isolated login. A reviewer never writes a commit, so omit
the two Git identity variables. Choose a model on that subscription.

```sh
crq review --source . --base "$base" --head "$head" \
  --model "$MODEL" --effort high
```

The branch comparison starts at the unique merge base of the supplied
commits. Changes that landed only on the base branch and local edits
stay out of the review. Use a complete clone with both commits already
present. The coordinator performs no fetch and gives the model no access
to the checkout or GitHub. It rejects a tool call or incomplete turn.

The model can read every UTF-8 text file: code, documents, configuration,
workflows, scripts. Symlinks and submodules appear as Git shows them. A rename
counts as a removal and an addition.

The input is limited to 640 KiB, set by `MaxReviewInput` in
[review_input.go](../internal/v3/autofix/review_input.go). That fits the
smallest context of the subscription models. As long as there is room, the
model gets the complete text of each file before and after. When there is not:

1. The largest files become diffs, one at a time, with 40 lines around each
   change. `as_diff` lists them.
2. If that is not enough, the largest diffs keep 10 lines instead.
3. What still does not fit is left out.

If only the mode of a file changed, its text is sent as well while there is
room.

Nothing disappears silently. `not_shown` names each file that was left out with
the reason, starting with those that rule out a clean result. The model gets
the same list:

| Reason | Can the result be `clean`? |
| --- | --- |
| Binary file | Yes |
| Generated lockfile, for example `go.sum` or `bun.lock`, unless it is a symlink | Yes |
| Changed from text to binary or back | No |
| Name suggests secrets, for example `.env`, `.envrc`, `*.pem`, `.docker/config.json`, `*.tfstate` or `secrets.yaml` | No |
| Text that is not UTF-8 | No |
| Too large, also as a diff | No |

Code, scripts and documents with `secret` or `credential` in the name are shown.
If no file can be shown at all, the command stops before it reaches a model.

Read `result` in the JSON output. A valid report can be `clean`,
`findings` or `unavailable`. Clean and findings reports require the model
to account for every file it was shown. `clean` also requires that every text
change was shown, at least as a diff. Otherwise the result is `unavailable`,
and `body` says why. Findings count either way. `body` also lists what the
model did not see.

A finding must point at a line of the exact head that the model was shown.
Line zero is for a file without any such line: an empty or removed one, or one
where the model only learned that the mode changed. A malformed result or
process error fails the command. Never interpret `unavailable`, missing output
or an error as approval.

This standalone command has a 15-minute time limit. It writes no journal
events, consumes no queue budget and leaves the checkout untouched.

## Review one queued PR

The named form answers for a pull request in the queue, on the machine `crq
serve` runs on. Only a reviewer configured with a Codex subscription model and
no bot login or trigger can run this way.

Nothing starts it by itself, so `crq why` gives the command as the reason, or
the command for the pull request that is before this one in the queue. Once no
other required reviewer can answer first, `crq next` and `crq wait` say
`blocked` with that same reason.

This adds one with a single slot, and a budget of one launch for one
repository. The seven cents are an example estimate.

```sh
crq reviewers edit audit --model gpt-6.2-sol --effort high --slots 1 --cents 7
crq rule set audit example/app --require audit --budget-cents 7 --deadline 10m
id="audit-12-$head"
preview="$(crq review audit example/app 12 --source . --head "$head" --id "$id" --check)"
printf '%s\n' "$preview" | jq .
```

Check the model, the files and what is left out. An entry with `blocks_clean`
means that the review can report findings but not pass. The same source-sharing warning applies
here. The preview makes no reservation, provider call or GitHub request.
Pass its digest to require exactly those input bytes, model, request ID
and policy revision, including the cost estimate.

```sh
digest="$(printf '%s\n' "$preview" | jq -er .scope.digest)"
crq review audit example/app 12 --source . --head "$head" --id "$id" --digest "$digest"
crq why example/app 12
```

If findings of this reviewer were dismissed on the pull request before, the
model gets the latest 30 with what it said then and the reasons. The preview
lists them under `dismissed`. They count as data, like the code. The model is
told not to report the same issue again without new evidence, and to say what is
new if it does.

The client checks local source and provider setup before taking a slot.
The writer refreshes watched PRs and their parents, checks the base, head,
policy, queue order and budget, then records the request. The worker has
at most 15 minutes or the remaining review window, whichever is shorter.
An interrupted model call spends the estimate and reports `unavailable`.
If the base changes under an unchanged head, the old model verdict and
findings no longer apply. Rebasing to a new head on the same base branch
preserves a prior answer for an explicit once-per-PR rule.
The old report can still settle its receipt. Check remaining
budget and preview the new comparison with a fresh ID. A saved report
retains its original completion time for deadline checks.
Only the writer decides whether the PR is ready.

**Recovery**. Reuse the same ID after a lost reply. A replay returns the
original receipt without launching again. Check `status` for pending
reviews. If delivery fails, submit the saved private report to the same
writer with `crq event "$dir/review-$handoff.json"`.
An identical submission is safe to repeat. If the client died before it
saved a report, confirm the worker has stopped before reporting
`unavailable` through `event` with the original repository, PR, head,
reviewer and handoff number.
