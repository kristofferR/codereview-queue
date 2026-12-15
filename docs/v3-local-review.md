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
