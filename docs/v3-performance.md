# Performance

Median times and allocated bytes per operation on Go 1.26.7, Linux amd64, Intel
Core i9-13900K. The data is synthetic, so network latency and real use change
the timings. For comparison, 2.x took 26 ms and 8.9 MB to read an unchanged
state with 250 pull requests, because every command decoded all of it.

## Decisions

```sh
go test -p 4 -run='^$' -bench='^BenchmarkV3' -benchmem -cpu=1 -benchtime=500ms -count=3 ./internal/v3
```

The fixture has 60 or 250 pull requests, 50 superseded heads, ten pending
jobs and four required reviewers. Other jobs have four short answers. The
records intentionally omit most of the text a real bot would send. Each
number is a median of three samples.
The in-memory queries use a version 14 journal and a single reviewer rule.

| Operation | 60 jobs | 250 jobs |
| --- | ---: | ---: |
| Explain one job in memory | 0.99 µs / 1.1 kB | 1.01 µs / 1.1 kB |
| Select a job for one reviewer | 5.3 µs / 3.1 kB | 12.3 µs / 4.1 kB |
| Build all decisions | 77 µs / 132 kB | 318 µs / 529 kB |
| Replay the current journal from memory | 1.28 ms / 1.20 MB | 3.79 ms / 3.54 MB |
| Replay an unversioned journal from memory | 1.61 ms / 1.78 MB | 5.02 ms / 5.38 MB |

The writer reuses the first matching rule's reviewer selections until a
second rule adds or overrides a selection. At 250 jobs, this reduced the
allocation for all decisions from 729 kB to 529 kB. Selection time also
depends on the order in which Go visits the pending jobs. Recovery of
unversioned records maintains a second projection to preserve the slot
deadlines of handoffs granted under the original rules.

The writer tracks outstanding claims, skips answered jobs during selection and
pays the JSON decode cost once at startup. A first run with 250 jobs that resolved the
whole policy before skipping answered jobs took 329 µs and allocated 496 kB
per selection. A full overview and recovery still scale with the amount of
data. Recovery excludes disk I/O, file locking and sync.

A separate process test used a temporary writer with 250 pending PRs and two
reviewers. Over 25 invocations of a compiled binary after one warm-up, median
times were 3.4 ms for `help`, 4.1 ms for `why`, 3.9 ms for `next` and 5.4 ms
for `status`, with output discarded. These include process startup and, for
live commands, the socket round trip. They exclude GitHub traffic.
