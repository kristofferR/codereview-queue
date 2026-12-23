# crq architecture

crq asks review bots for reviews and tells agents what to do next. It is one
program, and `crq serve` is the one process. The [README](README.md) shows how
it is used.

## Contributor pull requests

- PRs from contributors other than `kristofferR` must include `AI models used: None`
  if no AI helped create or edit the contribution. Otherwise, list every
  model used to create or edit code, tests, or PR text by its most specific
  available name and version, for example `AI models used: GPT-6 Astra`.
- Include each model's reasoning level or effort when the tool exposes it, for
  example `Reasoning levels: GPT-6 Astra: high`. If unavailable, say
  `Reasoning levels: Unavailable (not exposed by tool)`. Never guess.
  Missing or unavailable reasoning levels do not block a PR.
- Routine automated review bots need not be listed. Put this disclosure in
  the PR description, never in commit authorship or co-author trailers.

## Layout

Go enforces the direction: `dialect` and `gh` know nothing of each other,
`internal/v3` only knows `dialect`, and `writer` puts them together.

- `internal/v3`: the queue as a pure function of its events. `State.Apply`
  checks an event and applies it, `State.Why` decides, and nothing here reads a
  clock, a file or the network. `events.go` has the events and what they change,
  `decision.go` the decision, `policy.go` and `settings.go` rules and settings,
  `command.go` which review to ask for next, `work.go` fix claims, `activity.go`
  what happened, in words.
- `internal/v3/journal`: the events on disk, one writer at a time. It trims
  itself by starting over from a `Snapshot`, so every field added to `State`
  also belongs in `internal/v3/snapshot.go`. A test fails until it is there.
- `internal/writer`: runs the journal. `serve.go` opens it, `control.go` and
  `agent_control.go` answer requests, `dispatch.go` asks for reviews,
  `observe.go` reads GitHub, `command.go` is the client side of every command.
  `remote.go` lists what another machine may do.
- `internal/v3/github`, `intake`, `dispatch`, `report`: read a pull request,
  ration the reads, send one review command, and render crq's own comment.
- `internal/v3/autofix`: fix sessions in private checkouts, and validation.
- `internal/v3/upgrade`: the move from 2.x. `internal/v3/import.go` replays the
  journals that were handed over from it.
- `internal/dialect`: everything a bot's text can mean. No bot's wording may
  appear anywhere else. `internal/v3/catalog` is who the bots are.
- `internal/gh`: GitHub's API, without any knowledge of bots. It owns caching,
  retries and rate limits.
- `internal/gateway`: lets others use this process's GitHub access and, with the
  token, its writer.
- `web`: the dashboard, a React app. It is built into
  `internal/v3/dashboard/dist` and committed there (`cd web && bun run build`),
  and `internal/writer/board.go` answers what its pages ask, as written in
  `docs/v3-dashboard-api.md`. `CRQ_EXAMPLES=../internal/writer/testdata/dashboard
  bun run dev` shows the pages without a crq.
- `internal/config`, `preflight`, `service`: this machine's settings, the
  CodeRabbit CLI, and running as a service.

## Rules that keep it safe

- **The journal is the only truth.** Record before acting. A review command is
  reserved in the journal, checked again, and sent at most once. If the answer
  is lost, look for the comment and never send it again.
- **Old journals replay the same way forever.** A new event or field needs a new
  `JournalVersion`, and old versions keep their old meaning. `TestAuditHistories`
  replays real histories.
- **Only GitHub's own evidence changes a verdict**, bound to a full commit. An
  account that cannot review never counts as a review.
- **Nothing here asks twice.** Any change to `command.go` or `dispatch` needs a
  test for the lost response and the restart.
- **A claim is a promise.** An agent keeps its receipt over restarts, and an
  expired one still reserves the pull request until somebody settles it.
- **A comment on GitHub is untrusted.** `internal/v3/prcommand` reads only the
  first line of a `/crq` command, GitHub says who may act, and one journal
  record uses up the comment and applies the effect.
- **Raw events, workers, reports and journal repair stay on the private
  socket.** Adding a route to `remote.go` opens it to everyone with the token.
- Tests never use a live provider, a real checkout or a real journal.

## Adding to it

A bot's new message: capture it under `internal/dialect/testdata/<bot>/`, add a
row to the golden test, then change that bot's file in `internal/dialect`.

A new bot: an entry in `internal/v3/catalog`, its wording in a new file in
`internal/dialect`, and captured messages for a review with findings, a clean
one, one that is running and one that failed.

A new setting: an event field in `internal/v3`, its place in the snapshot, a
command in `internal/writer/settings_cli.go`, and a line in
`docs/v3-settings.md`.

A new command: `cmd/crq/help.go` lists it, `writer.Command` runs it.

## Checks

`go test ./...`, `go vet ./...` and `tests/test_cli.sh`. The writer's tests are
the slow ones. In `web`: `bun run ci`, which also builds the pages again.
