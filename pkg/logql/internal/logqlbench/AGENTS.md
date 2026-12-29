# AGENTS.md

Instructions for coding agents working in this directory.

`BenchmarkLogQLMetricQueries` compares LogQL metric-query execution across three scenarios:

- Chunks with timestamp-first sample order
- Chunks with stream-first order
- Data objects (always stream-first)

Each scenario runs the same set of query shapes with different artificial store latencies. The
benchmark pins `GOMAXPROCS` to 1, so the comparison measures CPU wall time rather than how much a
scenario benefits from parallelism.

## Running the benchmark

```bash
go test -bench BenchmarkLogQLMetricQueries ./pkg/logql/internal/logqlbench/... > bench.out
```

The first run builds the fixture into a content-addressed cache under `os.TempDir()`. Later runs
reuse it as long as the fixture parameters do not change.

Narrow to one or a few leaves with `-bench`, matching the hierarchical name
`query=<expr> (<description>)/scenario=<name>/latency=<name>`:

```bash
go test -bench 'BenchmarkLogQLMetricQueries/query=sum.*high_input.*/scenario=dataobj' \
    ./pkg/logql/internal/logqlbench/...
```

Each case reports:

- `ns/op`, `allocs/op`: the standard Go benchmark time and allocations.
- `store_reqs/op`: object-store calls made to answer the query.
- `store_bytes/op`: bytes read from the object store.
- `intermediate_series_peak`: the largest number of label sets one querier job held while it
  evaluated the query, from `res.Statistics`, taken as the maximum over the benchmark iterations
  rather than a per-iteration average. It shows how far a shape outgrows its output.
- `store_max_parallel`: peak object-store reads in flight at once, over all iterations. The results
  table reports it at `latency=250ms`. Read it only with injected latency, because a read with no
  delay can end before another starts.

All three `store_*` metrics skip index reads (keys with the prefix `index`): the TSDB index of the
chunk store and the metastore of the data-object store. Index reads also get no injected latency.

## Measuring the intermediate series limit

`BenchmarkIntermediateSeriesLimit` runs the high-cardinality shapes, plus a low-cardinality control,
with the intermediate series limit off and on. The limit it turns on is too high to fail a query, so
the difference is the cost of the limit check. The benchmark fails if a shape no longer holds the
number of series it is meant to.

```bash
go test -run '^$' -bench BenchmarkIntermediateSeriesLimit -count 10 -timeout 60m \
    ./pkg/logql/internal/logqlbench/ > limit.out
benchstat -col /limit limit.out
```

The counter also runs with the limit off. To measure its cost, remove its calls from `pkg/logql`, run
only the `/limit=off` cases, and compare them with the `/limit=off` cases of an unchanged build.

## Measuring peak memory

`ns/op` and `allocs/op` describe total work, not how much memory a scenario holds at once. For
peak RSS, use loki-toolbox's `memory-peak-bench`, which runs one benchmark leaf per process so the
peak belongs to a single leaf:

```bash
cd <path-to-loki-toolbox>
go run ./cmd/loki-toolbox pracucci/memory-peak-bench \
    -bench 'BenchmarkLogQLMetricQueries/query=.*high_input.*/scenario=dataobj-stream-first' \
    -samples 3 \
    <path-to-loki>/pkg/logql/internal/logqlbench
```

This benchmark builds each scenario's store lazily (`sync.OnceValues`) and registers its cleanup
on the top-level `*testing.B`, so selecting a single scenario with `-bench` keeps the others
unbuilt and out of the measured peak.

## Measuring the memory of intermediate series

`BenchmarkIntermediateSeriesMemory` measures the peak live heap of queries that hold a known number
of series, to fit the memory each series costs. Its leaves are named
`iterator=<name>/series=<shape>/span=<duration>/range=<duration>`. Each case reports `live-B`, and
all but the `iterator=reference` cases report the rest:

- `live-B`: the peak live heap of the query, above the heap before it.
- `read_series`: the series in the lines the query reads. The label extractor keeps the labels of
  each one until the query ends.
- `retained_series`: the series that entered any window. The batch iterator, used when the step is
  not larger than the range, keeps them until it closes.
- `windowed_series`: the series in the fullest window.
- `overflow_points`: the points in that window beyond the 1,024 that each series has room for. It is
  0 for the streaming iterator, which keeps no points.

The benchmark computes the series from the fixture's timestamps, and fails if the query reports a
different peak. `live-B` includes the chunks of the store. The `iterator=reference` case with the same
`series` and `span` shows how much that is. The `series=generated` cases do not use the store.

Run it under `memory-peak-bench`, so that each leaf starts from a clean heap:

```bash
cd <path-to-loki-toolbox>
go run ./cmd/loki-toolbox pracucci/memory-peak-bench \
    -bench BenchmarkIntermediateSeriesMemory \
    -samples 3 \
    <path-to-loki>/pkg/logql/internal/logqlbench
```

The benchmark forces GCs, which lowers the peak RSS that `memory-peak-bench` adds. Set
`LOGQLBENCH_FORCE_GC=false` to measure the RSS of normal GC pacing. `live-B` is then less accurate.

## Generating the PR results tables

`report/` is a separate command. It turns `go test -bench` output into the two markdown tables
showing a comparison between scenarios.

```bash
go run ./pkg/logql/internal/logqlbench/report bench.out
```

It also reads from stdin if given no argument. Values average across any duplicate
(query, scenario, latency) lines, so a `-count>1` run reports correctly too. The two peak metrics,
`store_max_parallel` and `intermediate_series_peak`, take the maximum instead.
