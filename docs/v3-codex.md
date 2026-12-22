# Run a bounded Codex fix

Use the Codex runner for small, located review findings on a trusted
repository. The coordinator owns Git, checkout access, the writer socket
and the publication decision. Codex receives review evidence and source
excerpts over stdin and proposes exact text replacements. The coordinator
checks the proposal and commits it locally. An explicit `autofix` invocation
always leaves publication to the operator.

## Prepare the Linux host

The runner requires Bubblewrap, unprivileged namespaces and a reviewed
`/usr/bin/codex` build (0.177.4 or 0.179.0). Use a separate login for this worker.
Create an empty directory outside the checkout, writer directory and your
normal Codex home, with permissions `0700`. Use an absolute, canonical path.

```sh
export CRQ_V3_CODEX_HOME="$HOME/.local/share/crq/worker-codex"
export CRQ_V3_GIT_NAME="example-maintainer"
export CRQ_V3_GIT_EMAIL="example-maintainer@users.noreply.github.com"
install -d -m 700 "$CRQ_V3_CODEX_HOME"
CODEX_HOME="$CRQ_V3_CODEX_HOME" /usr/bin/codex login
```

Choose ChatGPT sign-in. Leave personal settings, project instructions,
rules, hooks and MCP configuration out of this directory. Configure your
public GitHub username and noreply address on the coordinator. Keep login
material out of the fleet file, prompt and checkout.

An operator must allow the exact repository, host and runner on the writer,
for example `--allow-autofix example/app@buildhost:codex`. An allowlist
entry without the suffix permits T3 only. The repository must also permit
fixes. Start with a [fleet configuration](v3-fixer-fleet.md) limited to one
PR, one worker and no publishing. Run `fixer --fleet "$config" --check`
against the private writer first. The check includes the CLI version,
offline sandbox probe and local subscription login status. It cannot prove
the model is available or the subscription has quota.

## Try one eligible head

Use a local source repository containing the exact commit. Replace the
model name with one available on the dedicated subscription. This command
can send private source and review evidence to the provider.

```sh
crq-v3 --dir "$pilot" autofix example/app 12 --head "$HEAD_SHA" \
  --source "$LOCAL_REPO" --runner codex --provider codex \
  --model "$MODEL" --effort medium
```

The model process runs outside the checkout. The authenticated client can
connect to the provider. Its tool permissions deny network access and file
writes. The coordinator rejects tool activity, incomplete turns, ambiguous
edits, overlapping replacements and changes outside the supplied excerpts.
It rechecks the Git blobs and the receipt before applying a proposal.

Up to 32 findings may refer to up to eight tracked UTF-8 source files
(2 MiB each). The combined prompt is limited to 256 KiB. Larger inputs,
disputed replies and findings without usable source locations need manual
review. A check failure or conflict alone supplies no editable source.

## Inspect and recover

Use `autofix example/app 12 --resume N` on the same host to inspect the
receipt. It cannot replay a lost proposal. A running worker renews its
claim, checks cancellation and stops after at most 15 minutes of inference.
Use `--cancel N` to request cancellation. If the coordinator disappeared,
inspect the retained checkout and verify the process stopped before
`--abandon N --reason TEXT` after lease expiry. Review any edits or
commit before `--ack N --reason TEXT`. Acknowledgement releases the stack.
Cleanup has [separate checks](v3.md#opt-in-t3-fixes).

For unattended publication, first verify the worker and a
[repository-specific validation profile](v3-validation.md) on the fix
host. The fleet entry needs both publication and validation enabled.
An unverified head, a changed assignment, a failed check or an ambiguous
push response keeps the receipt for inspection.
