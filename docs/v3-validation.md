# Isolated validation for automatic fixes

Use a Linux validation profile when a [v3 fixer](v3-rollout.md#unattended-fixes)
runs repository tests before pushing a commit. Codex publication requires this
profile. T3 also accepts a trusted operator executable for compatibility.
An executable runs with the operator's filesystem access and must provide its
own isolation for repository code.

## Configure one repository

Keep the profile **outside the checkout**, in an operator-controlled directory.
Use an absolute path ending in `.json`. Each profile names one exact lowercase
`owner/repo`. The [example](../examples/v3/validation.json) uses Python.
A Go repository with a dedicated SDK could use this profile.

```json
{
  "version": 1,
  "repo": "example/app",
  "commands": [
    ["go", "test", "./..."],
    ["go", "vet", "./..."]
  ],
  "toolchains": {"go": "/opt/go"},
  "timeout_seconds": 300
}
```

Supply the file as `--publish --validate /absolute/path/example-app.json` on
the enabled fixer host. Omit both flags to keep results local. A profile must
be a regular file up to 64 KiB with no group or other write permission.
The receipt records the path and SHA-256 digest of the profile bytes. Even a
formatting edit changes that identity. The fixer checks the repository again
when reading the approved bytes for publication. Invalid JSON, duplicate or
unknown keys and changed profiles stop the operation.

Each command is an argument vector. There is no shell interpolation. Choose
one to eight commands using these prefixes and append runner-specific
arguments as separate strings.

| Prefix | Example |
| --- | --- |
| `go test` or `go vet` | `["go", "test", "./..."]` |
| `bun test` | `["bun", "test", "tests"]` |
| `node --test` | `["node", "--test", "test/app.test.js"]` |
| `python3 -m unittest` or `python3 -m pytest` | `["python3", "-m", "unittest", "discover"]` |

By default each tool comes from `/usr/bin`. The optional `toolchains` object
maps a tool in use to an absolute, canonical installation root containing
`bin/<tool>`. Use dedicated installations with no credentials or project data.
The root, `bin` directory and executable must be free of symlinks and group or
other write permissions. For Go, the whole SDK is visible read-only at `/sdk`.
For Bun and Node only the selected executable is bound. Python uses the system
installation. The operator controls the host tools and their updates. The
profile digest pins the JSON, leaving the installed tools under that trust
boundary.

## Try the profile offline

Before spending a worker attempt, exercise the checks against a pinned
commit in a trusted local clone or mirror. Repeat this with a known
failing commit to make sure the checks catch the relevant regression.

```sh
crq-v3 validate example/app "$LOCAL_REPO" "$FULL_COMMIT_SHA" /absolute/path/example-app.json
```

The command exports the exact commit to a private directory and runs
the same isolated checks used before publication. Uncommitted edits in
the source directory are excluded. It needs no writer, model or GitHub
login. A successful result identifies the commit and profile digest.
It neither verifies remote ownership nor grants permission to push.

## What a check can see

Linux needs `/usr/bin/bwrap`, `/usr/bin/prlimit` and permission to create
unprivileged namespaces. The fixer probes an empty sandbox before claiming
work. An unsupported host fails closed. A `.json` file is never executed as a
host program.

Each command gets a separate sandbox containing the proposed files read-only
at `/work` without Git metadata, system binaries and libraries, a private
`/proc` and `/dev`, and any designated toolchain. It starts in `/work` with a
clean environment and fresh `HOME=/tmp/home`. Host home directories, credentials,
the control socket and network interfaces outside the namespace are absent.
The process has no effective capabilities and cannot create another user
namespace. This boundary covers the validator. Worker access is a separate
[deployment decision](v3-rollout.md#unattended-fixes).

Use offline tests. Include required dependencies in the candidate or trusted
toolchain. A test that needs downloads, a host cache, the Git history or
writes to the source tree will fail. Commands cannot share generated files.
The operator is responsible for selecting checks that actually exercise the
change.

- The combined wall-time budget defaults to 300 seconds and accepts 1–1800.
- Each command gets 512 MiB of temporary space and 64 MiB of shared memory.
- Linux process limits cap CPU time at the configured number of seconds,
  address space at 4 GiB, an individual file at 128 MiB, open descriptors at
  256 and user processes at 128. Core dumps are disabled. Address space and
  CPU limits apply per process. Use host resource controls for an aggregate
  job budget.

## Publication and recovery

Every command must exit successfully. The fixer reports which step failed
and keeps repository-controlled output out of its log. Before either kind of
validator runs, the publisher checks the full commit range for sensitive
paths. Changes to CI workflows, access and agent configuration, Git control
files, environment files or common key and credential files require manual
review, even when a later commit renamed or removed the file. This path
check cannot detect secrets embedded in ordinary source files.

The writer independently checks the PR, policy and ownership before issuing
a single-use push grant. A failed, expired or ambiguous attempt retains
the local work. Inspect `crq-v3 status OWNER/REPO PR` and follow the
[receipt recovery instructions](v3.md#opt-in-t3-fixes) before any manual
retry. Changing the profile never authorizes a second push.
