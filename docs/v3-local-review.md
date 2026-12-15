# Review committed changes locally

Use this for a small source change before opening a PR. Supply full commit
IDs from a trusted local repository. The first command reads Git objects
only. It prints the base, head, merge base, list of source paths and a digest
of the proposed model input. It works without a queue writer or login.

```sh
base="$(git rev-parse 'origin/main^{commit}')"
head="$(git rev-parse 'HEAD^{commit}')"
crq-v3 review --source . --base "$base" --head "$head" --check
```

**Inspect the files before sending.** Running with `--model` sends the
complete old and new contents of every changed file to the selected Codex
subscription model, including lines outside the diff. Only use this for
source you can share with that provider. Filename screening cannot detect
credentials embedded in source.

Follow the [Linux Codex setup](v3-codex.md#prepare-the-linux-host) to
configure an isolated login. A reviewer never writes a commit, so omit
the two Git identity variables. Choose a model on that subscription.

```sh
crq-v3 review --source . --base "$base" --head "$head" \
  --model "$MODEL" --effort high
```

The branch comparison starts at the unique merge base of the supplied
commits. Changes that landed only on the base branch and local edits
stay out of the review. Use a complete clone with both commits already
present. The coordinator performs no fetch and gives the model no access
to the checkout or GitHub. It rejects a tool call or incomplete turn.

The input must cover all changes. It accepts 1 to 32 regular UTF-8 source
files within the [proposal path rules](../internal/v3/autofix/proposal.go).
Binary data, symlinks, submodules, unsupported files and a prompt over
256 KiB stop the run before it reaches a model. The limit includes both
versions and JSON encoding. A rename counts as a removal and an addition.

Read `result` in the JSON output. A valid report can be `clean`,
`findings` or `unavailable`. Clean and findings reports require the model
to account for every file. The coordinator binds findings to paths and
line numbers on the exact head. Line zero records an empty or removed file.
A malformed result or process error fails the command. Never interpret
`unavailable`, missing output or an error as approval.

This standalone command has a 15-minute time limit. It writes no journal
events, consumes no queue budget and leaves the checkout untouched.

## Review one queued PR

Use the named form with a standalone v3 writer. It can review manually
recorded PRs and watched same-repository branches. It is unavailable on
writers that took ownership from v2. Only a reviewer configured with a
Codex subscription model and no bot login or trigger can run this way.

For a fresh test writer, the following policy sets one slot and a budget
for one launch. The seven cents are an example estimate. `policy` replaces
the writer's entire policy. Use a clone whose `origin` matches the example
repository or substitute the actual slug throughout. For a watched PR,
skip the `event` command and use the PR number and full head from `why`.

```sh
crq-v3 policy '{"reviewers":{"audit":{"model":"gpt-6.2-sol","effort":"high","slots":1,"estimate_cents":7}},"rules":[{"id":"example","scope":{"repo":"example/app"},"reviewers":{"audit":{"mode":"required"}},"budget_cents":7,"deadline":"10m"}]}'
crq-v3 event "$(jq -nc --arg h "$head" --arg b "$base" \
  '{pull:{repo:"example/app",pr:12,head:$h,base_head:$b,merge:"ready"}}')"
id="audit-12-$head"
preview="$(crq-v3 review audit example/app 12 --source . --head "$head" --id "$id" --check)"
printf '%s\n' "$preview" | jq .
```

Check the model and file list. The same source-sharing warning applies
here. The preview makes no reservation, provider call or GitHub request.
Pass its digest to require exactly those input bytes, model, request ID
and policy revision, including the cost estimate.

```sh
digest="$(printf '%s\n' "$preview" | jq -er .scope.digest)"
crq-v3 review audit example/app 12 --source . --head "$head" --id "$id" --digest "$digest"
crq-v3 why example/app 12
```

The client checks local source and provider setup before taking a slot.
The writer refreshes watched PRs and their parents, checks the base, head,
policy, queue order and budget, then records the handoff. The worker has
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
writer with `crq-v3 --dir "$dir" event "$dir/review-$handoff.json"`.
An identical submission is safe to repeat. If the client died before it
saved a report, confirm the worker has stopped before reporting
`unavailable` through `event` with the original repository, PR, head,
reviewer and handoff number.
