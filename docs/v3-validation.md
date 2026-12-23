# Isolated validation for automatic fixes

Use a Linux validation profile when a [fixer](v3-fixer-fleet.md)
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
  "allowed_paths": ["internal/app/", "cmd/app/main.go"],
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
arguments as separate strings where the runner permits them.

| Prefix | Example |
| --- | --- |
| `go test` or `go vet` | `["go", "test", "./..."]` |
| `bun test` | `["bun", "test", "tests"]` |
| `node --test` | `["node", "--test", "test/app.test.js"]` |
| `python3 -m unittest` or `python3 -m pytest` | `["python3", "-m", "unittest", "discover"]` |
| `vitest run` | `["vitest", "run"]` |
| Native TypeScript | `["tsc", "--noEmit", "-p", "tsconfig.app.json"]` |
| Biome | `["biome", "check", "."]` |
| Qt Quick Test | `["qmltestrunner", "-input", "tests"]` |

Go, Bun, Node and Python default to `/usr/bin`. The `toolchains` object
maps a tool in use to an absolute, canonical installation root containing
`bin/<tool>`. Use dedicated installations with no credentials or project data.
The root, `bin` directory and executable must be free of symlinks and group or
other write permissions. For Go, the whole SDK is visible read-only at `/sdk`.
For Bun and Node only the selected executable is bound. Python uses the system
installation. The operator controls the host tools and their updates. The
profile digest pins the JSON, leaving the installed tools under that trust
boundary.

On Linux, `crq fixer --fleet "$config" --check-host` verifies the
profile and probes an empty sandbox before a repository has a writer.
Compare the reported `validator_sha256` with `sha256sum "$profile"`.
Then exercise the [actual checks](#try-the-profile-offline) against the
intended commit. Node 22's built-in TypeScript loader can exhaust the
sandbox's virtual address space before it collects any tests. This
invocation worked with Node 22.23.5 on tests that need only type stripping.

```json
["node", "--test", "--disable-wasm-trap-handler", "--test-concurrency=1",
 "--v8-pool-size=2", "--max-old-space-size=512", "tests/inbox.test.ts"]
```

### Check Qt Quick logic without a desktop

Use `"toolchains":{"qmltestrunner":"/usr/lib/qt6"}` on a host with Qt 6
and its QML test modules installed there. The fixed command runs the
`tests` directory with the offscreen platform and software renderer.
The runner must exit successfully and report at least one non-skipped
test or benchmark in its JUnit XML output (up to 4 MiB). Setup and cleanup
methods do not count. The sandbox has no display socket, desktop session
or graphics device.
Limit the profile's paths to components these tests exercise. Effects
that require a GPU, desktop integration and skipped cases still need
separate verification.

### Check a frontend

Use a pinned [JavaScript package archive](#supply-offline-test-packages)
for Vitest and for projects whose types come from dependencies. A profile
can run tests, type checking and lint on the same read-only source.

```json
{
  "version": 1,
  "repo": "example/web",
  "allowed_paths": ["src/"],
  "commands": [
    ["vitest", "run"],
    ["tsc", "--noEmit"],
    ["biome", "check", "."]
  ],
  "toolchains": {"tsc": "/opt/ts7", "biome": "/opt/biome"},
  "dependencies": {
    "archive": "/opt/checks/web.tar",
    "sha256": "replace with the archive's lowercase SHA-256"
  }
}
```

- `vitest run` takes no extra flags. Node launches the pinned
  `node_modules/vitest/vitest.mjs` directly with the runner config loader,
  two workers, a temporary module cache and `passWithNoTests=false`.
  The archive must contain that file before the fixer claims work.
  Inline WebAssembly bounds checks keep the process within the address
  space limit. The tested combination is Vitest 5.0.5 and Node 22.23.5.
  A local Node 26.13.1 build aborted under the same limits. Test the
  selected Node build with `validate` before enabling a fixer.
- `tsc --noEmit` accepts an optional `-p` or `--project` and one relative
  config path. Use a dedicated native TypeScript 7 installation. Copy the
  compiler and its adjacent declaration files from the reviewed native
  package's `lib/` to `/opt/ts7/bin/`. The sandbox mounts this whole
  directory read-only. Keep all unrelated files out of it.
- `biome check` and `biome check .` run the native `bin/biome` from a
  dedicated installation. Only that executable is mounted. Use lint as a
  supplement to behavioral tests. Neither tool accepts write flags.

## Limit changes to tested source

Use `allowed_paths` when the checks cover only part of the repository.
In the Go example, the fixer can publish a change to `internal/app/cache.go`
or `cmd/app/main.go`. It must retain changes to `cmd/app/flags.go`, a nested
app, root test tooling or fixtures outside those paths for manual review.

- A trailing `/` permits the files below that directory at any depth.
  Each other entry permits one file. Matching is literal and case-sensitive.
- Rules, findings and changed files under a permitted directory must use
  repository-relative paths with forward slashes. Omit `./`, `..`, empty
  components, `.git`, `\`, `:`, control characters, the Unicode replacement
  character and surrounding whitespace in each component. A rule for `src/`
  therefore excludes `src/test:case.json`. Rules also reject the glob
  characters `*?[]`. The fixer never passes a rule to Git as a pathspec.
- Supply a nonempty list with no repeated or overlapping entries. Omit the
  field to keep the previous unrestricted scope. Trusted executable
  validators also keep their previous scope. The sensitive-file checks
  always apply.

The fixer sends a finding with a missing or out-of-scope location to
manual review. The writer checks the same rules when claiming and after
refreshing the PR before launch. Upgrade the writer before starting a
scoped fixer. Older writers reject the extra field on the local socket.

The publisher compares every worker commit since the assigned PR head,
including merges against each parent. It checks additions, deletions, both
ends of renames and edits reverted in a later commit. A scoped profile
permits changes only to regular files. A change involving a symlink or
submodule on either side requires manual review. Editing the allowlist
changes the profile digest and cannot broaden an existing receipt.

For a stack update the coordinator builds the merge itself. It checks
the changes relative to the existing child and walks the incoming history.
An unchanged file already on the child can stay outside `allowed_paths`.

The sandbox still sees the full candidate. The list limits which changes
may be published and does not measure test coverage. Keep the permitted
paths narrow enough to exclude untested projects and test infrastructure.

## Supply offline test packages

For a JavaScript project or a single-package Python project, prepare an uncompressed
tar file from a **trusted, reviewed lockfile** on the validation host.
Start with a clean staging directory, separate from PRs and developer
checkouts. Check the download sources and package integrity. Disable install
scripts and source builds. Keep secrets, configuration and caches out of
the archive. The test sandbox can read all packaged files.

| Commands | Required files at the archive root | Read-only package path |
| --- | --- | --- |
| Bun, Node, Vitest, TypeScript or Biome | `package.json`, `bun.lock`, `node_modules/` | `/node_modules` |
| Python | `pyproject.toml`, `uv.lock`, `site-packages/` | `/site-packages` |

For JavaScript, run these commands from a staging directory containing just
the two reviewed input files. Set `OUT` to an operator-controlled output
directory outside it.

```sh
umask 077
bun install --frozen-lockfile --ignore-scripts --backend=copyfile
tar --exclude=.bin -cf "$OUT/tests.tar" package.json bun.lock node_modules
sha256sum "$OUT/tests.tar"
```

For Python, prepare the matching system Python version's packages with
`uv sync --locked --no-install-project --no-build --link-mode copy`
and the project's test extra. Include only the `site-packages` directory
from the environment alongside the two input files. Review any `.pth` files
as code. Use UTF-8 and keep path entries inside `site-packages`. Python
processes the files in order inside the sandbox before importing the runner.
Each bundled path takes precedence over system packages as soon as it is added.
Application imports then search `/work` and `/work/src`. Without a bundle,
the runner uses the system packages and adds just `/work`.

Add `dependencies` to the JSON profile using the absolute path and
the complete lowercase SHA-256 from the previous step.

```json
{
  "version": 1,
  "repo": "example/app",
  "commands": [["bun", "test"]],
  "dependencies": {
    "archive": "/opt/crq/app/tests.tar",
    "sha256": "replace-with-the-64-hex-digit-archive-digest"
  }
}
```

For a publishing fixer with a bundle, the host check verifies the archive.
When the fixer selects a PR it also fetches the exact branch tip into private
temporary storage and checks the inputs before claiming work. A mismatch
reports `manual_review` without reserving a receipt or launching a worker.
The running fixer skips that commit on later scans so other PRs can proceed.
After updating the profile, restart the fixer to load it and reconsider the
commit. Neither `--check` nor `--check-host` fetches PR source.

The receipt checkout uses the same fetched commit. Publication repeats the
archive verification and checks the finished tree before running its tests.
By default (`"lock_source":"project"`) both project files must match the
bundle byte for byte. A change needs a new reviewed bundle and profile.
Keep each input file under 8 MiB. The archive and its contents must each
fit within 512 MiB and 65,536 entries. Use regular files and directories
only, with no links, duplicate paths or undeclared entries. See below
for the additional inputs required for Bun workspaces.

Package files lose all executable bits by default. If a test needs a
packaged helper, verify the exact binary and its provenance when building
the bundle. List its literal archive path under `dependencies`. For esbuild
on Linux x86-64, add `"executables": ["node_modules/@esbuild/linux-x64/bin/esbuild"]`
alongside the archive path and digest.

Each entry must be a distinct, nonempty regular file below the package
directory with owner execute set in the archive. Missing files, directories,
links and globs fail preflight. Only the listed files regain owner execute
after the archive digest matches. The package mount stays read-only.

### Additional dependency files

If a test environment also depends on `requirements.txt` or an application
manifest, include the reviewed files at their repository paths in each
archive. List them in `dependencies.inputs` in the profile.

```json
{
  "dependencies": {
    "archive": "/opt/crq/app/tests.tar",
    "sha256": "replace-with-the-64-hex-digit-archive-digest",
    "inputs": ["requirements.txt", "app/manifest.json"]
  }
}
```

Add the files to the tar command by name, without entries for their
parent directories. Use distinct, literal repository-relative paths.
Keep the lock, the root package manifest, Bun workspace manifests and
the installed packages out of this list. They have separate checks.
The host checks each archive for every listed file. Both the PR head
and the proposed commit must match these files byte for byte, including
when `lock_source` is `operator`. A missing file or a link anywhere in
its path stops validation. The validator does not discover transitive
inputs. Include any referenced files used to build the bundle.

### Branches with different project locks

If several PRs need different dependencies, replace `archive` and `sha256`
with `archives`. Pin two to four bundles. Use `sha256sum uv.lock` or
`sha256sum bun.lock` on each reviewed input for its `lock_sha256`.

```json
{
  "archives": [
    {
      "archive": "/opt/crq/app/current.tar",
      "sha256": "sha256-of-current-tar",
      "lock_sha256": "sha256-of-current-lock"
    },
    {
      "archive": "/opt/crq/app/next.tar",
      "sha256": "sha256-of-next-tar",
      "lock_sha256": "sha256-of-next-lock"
    }
  ]
}
```

Use this object as `dependencies`. Replace each digest with 64 lowercase
hex digits. Host preflight checks every archive and its enclosed lock.
Each project lock must be distinct. Operator-supplied locks use a single
archive. Commands, allowed paths and executable helpers apply to every branch.

The exact project lock selects one archive before checking all manifests.
An unknown lock, a mismatched input or a test failure stops validation.
The fixer never tries a different bundle after a failure. Publication
also requires the lock to match the assigned commit, even if the proposed
change switches to another listed lock.

### Bun workspaces with one hoisted install

The root `package.json` can list literal workspace directories, for example
`"workspaces": ["api", "tools/cli"]`. Start with the root manifest, the
committed `bun.lock` and every listed `package.json` in its original directory.
Use a hoisted install only if the checks work with one shared `node_modules`.

```sh
umask 077
bun install --frozen-lockfile --ignore-scripts --backend=copyfile --linker=hoisted
tar --exclude=.bin --exclude=node_modules/@example/api --exclude=node_modules/@example/cli \
  -cf "$OUT/tests.tar" package.json bun.lock api/package.json tools/cli/package.json node_modules
sha256sum "$OUT/tests.tar"
```

Replace the exclusions with the workspace links created by Bun. Never follow
them into project source. Include `node_modules/` even if removing the links
leaves it empty. Run `validate` on a known-good commit to confirm
the tests work without those links. Preflight requires a JSON root manifest
and exactly one packaged manifest per workspace. Candidate manifests must
match byte for byte, including for members outside `allowed_paths`. A linked
directory, local package install or separate lock on a workspace path stops
validation. Declare `workspaces` only at the root, exactly once. Globs,
workspace objects, operator locks for workspaces and
projects that need linked packages require a separate plan.

### Single-package projects without a committed lockfile

If the root manifest describes all dependencies for the checks, you can
pin a test environment separately. Copy the trusted `package.json` or
`pyproject.toml` into an empty staging directory. Resolve once with
`bun install --ignore-scripts --backend=copyfile` or `uv lock --no-build`.
Review the package sources, versions and hashes. Use the resulting lock
in the same frozen installation and archive steps above. Keep it alongside
the unchanged manifest **inside the archive**.

Set `"lock_source":"operator"` inside `dependencies`. The archive hash
pins the test environment. Every candidate must still match its packaged
manifest exactly. The check stops when the project supplies its own root
lock, including a switch to a recognized alternative such as `yarn.lock`,
`poetry.lock` or `pylock.test.toml`. For `bun.lock` or `uv.lock`, switch
back to project mode and prepare a new archive. Other package managers
need a separate validation plan.
The worker never resolves or downloads packages. Use this option only
for root packages without workspace members. Pin any other files used
by the installer as [additional dependency files](#additional-dependency-files).

## Try the profile offline

Before spending a worker attempt, exercise the checks against a pinned
commit in a trusted local clone or mirror. Repeat this with a known
failing commit to make sure the checks catch the relevant regression.

```sh
crq validate example/app "$LOCAL_REPO" "$FULL_COMMIT_SHA" /absolute/path/example-app.json
```

The command exports the exact commit to a private directory and runs
the same isolated checks used before publication. Uncommitted edits in
the source directory are excluded. It needs no writer, model or GitHub
login. A successful result identifies the commit and profile digest.
This command has no assigned base, so it cannot check the worker's changed
paths. It neither verifies remote ownership nor grants permission to push.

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
[deployment decision](v3-fixer-fleet.md#what-a-push-needs).

Use offline tests. Include required dependencies in the candidate, trusted
toolchain or pinned archive. A test that needs downloads, a host cache, the Git history or
writes to the source tree will fail. Commands cannot share generated files.
The operator is responsible for selecting checks that actually exercise the
change.

- The combined wall-time budget defaults to 300 seconds and accepts 1–1800.
- Each command gets 512 MiB of temporary space and 64 MiB of shared memory.
- `memory_gib` is the address space each process may use, from 4 to 64 GiB and 4
  unless set. The type check of a large project can need more. Bun always gets at
  least 16 GiB, as its engine reserves address space it never touches.
- Linux process limits cap CPU time at the configured number of seconds,
  an individual file at 128 MiB, open descriptors at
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
the local work. Inspect `crq status OWNER/REPO PR` and follow the
[receipt recovery instructions](v3.md#opt-in-t3-fixes) before any manual
retry. Changing the profile never authorizes a second push.
