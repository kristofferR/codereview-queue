# Performance baseline for v3

V2 repeatedly decodes the whole fleet. With 250 PRs, a warm read of an
unchanged revision took 26 ms and allocated 8.9 MB. Changing one warning
took 40 ms and allocated 23 MB. Keeping a decoded projection in the writer
lets clients ask for one decision without loading the fleet on every call.

## Reproduce the v2 measurements

```sh
go test -p 4 -run='^$' -bench='^BenchmarkV2' -benchmem -cpu=1 -benchtime=500ms -count=3 \
  ./internal/state ./internal/crq ./internal/serve
```

These are median times and allocated bytes per operation on Go 1.26.7,
Linux amd64, Intel Core i9-13900K. Synthetic states, a loopback Git data server
and the checked-in dialect corpus keep the benchmarks independent of live
GitHub traffic and fleet credentials. Network latency and real fleet load
will change the timings.

### State

Both fixtures include 50 archived rounds, three co-reviewers on completed
rounds and per-PR evidence and command indexes. The indented snapshots are
about 243 kB for 30 repositories and 730 kB for 80 repositories.

| Operation | 60 rounds | 250 rounds |
| --- | ---: | ---: |
| Decode and normalize | 7.78 ms / 1.56 MB | 22.49 ms / 4.45 MB |
| Clone via JSON | 7.47 ms / 2.16 MB | 20.92 ms / 6.46 MB |
| Normalize an already normalized state | 0.14 ms / 89 kB | 0.38 ms / 242 kB |
| Encode indented JSON | 2.76 ms / 1.14 MB | 8.36 ms / 3.43 MB |
| Load with a warm Git object cache | 9.01 ms / 3.40 MB | 25.61 ms / 8.86 MB |
| Update one warning through the store | 13.74 ms / 8.18 MB | 40.41 ms / 22.69 MB |

The cache avoids downloading unchanged objects. The store still decodes the
JSON and rebuilds the indexes. Load and update include the local test server.
In a two-second profile of the larger decode,
`captureUnknown` and its callees accounted for 41% of sampled CPU time and
53% of allocated bytes. That code preserves unrecognized fields across
mixed-version writers. A single writer can validate each incoming event
and replay the journal only on recovery.

```sh
out="$(mktemp -d)"
go test -p 4 -run='^$' -bench='BenchmarkV2State/250-rounds/Decode' -cpu=1 -benchtime=2s \
  -o "$out/state.test" -cpuprofile="$out/cpu" -memprofile="$out/mem" ./internal/state
go tool pprof -top -cum "$out/state.test" "$out/cpu"
go tool pprof -top -cum -alloc_space "$out/state.test" "$out/mem"
```

### Observation and dashboard

| Operation | Time | Allocated |
| --- | ---: | ---: |
| Observe a reviewing PR with 30 comments, 6 reviews and 10 checks | 90 µs | 100 kB |
| Observe the same PR while queued, including command adoption | 90 µs | 106 kB |
| Read feedback including observation and 20 review threads | 1.06 ms | 559 kB |
| Resolve settings, enrollment and solver for 50 repos with defaults | 108 µs | 71 kB |
| Same lookups with two fleet environment overrides | 3.05 ms | 7.37 MB |
| Build overview for 50 repos and 150 rounds | 101 µs | 99 kB |
| Refresh unchanged dashboard, no subscribers | 308 µs | 264 kB |
| Refresh unchanged dashboard, one subscriber | 240 µs | 195 kB |

- In separate two-second CPU profiles, `Classifier.Classify` accounted for
  70% of observation time. Regular expression matching accounted for 45% of
  feedback time. Reuse parsed evidence across reads of the same review.
- The configuration fixture supplies 60 extra environment entries. With
  overrides, `WithFleet` copies and reparses the map repeatedly. Parse policy
  once per change and evaluate the typed rules for each PR.
- The refresh fixture holds state and time constant and uses a fixed reviewer
  list. It excludes store loads and configuration resolution. With no listeners,
  `Server.refresh` still calls `broadcast` and encodes a second copy of the
  snapshot. Skip this work when there is no consumer.

### Process startup

The compiled v2 CLI took a median 2.24 ms for `version` and 2.29 ms for `help`
over 25 subprocess invocations each, after one warm-up, with an empty
temporary home and output discarded. Both exit before loading configuration.
Measure commands that read a PR separately from startup.

## v3 writer

```sh
go test -p 4 -run='^$' -bench='^BenchmarkV3' -benchmem -cpu=1 -benchtime=500ms -count=3 ./internal/v3
```

The v3 fixture uses the same fleet sizes, 50 superseded heads, ten pending
jobs and four required reviewers. Other jobs have four short answers. The
records intentionally omit most of the text a real bot would send. Each
number is a median of three samples on the same machine as the v2 baseline.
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

These operations do different work from the v2 store. The writer tracks
outstanding claims, skips answered jobs during selection and pays the JSON
decode cost once at startup. A first run with 250 jobs that resolved the
whole policy before skipping answered jobs took 329 µs and allocated 496 kB
per selection. A full overview and recovery still scale with the amount of
data. Recovery excludes disk I/O, file locking and sync.

A separate process test used a temporary writer with 250 pending PRs and two
reviewers. Over 25 invocations of a compiled binary after one warm-up, median
times were 3.4 ms for `help`, 4.1 ms for `why`, 3.9 ms for `next` and 5.4 ms
for `status`, with output discarded. These include process startup and, for
live commands, the socket round trip. They exclude GitHub traffic.
