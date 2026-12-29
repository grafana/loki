# LogQL declarative test scripts syntax

The `testdata/*.logqltest` scripts alongside this package are declarative correctness tests for LogQL
**metric and log-selection** queries. Each `.logqltest` file loads some log streams and evaluates
queries against absolute, hand-specified expected results. Scripts are run by `TestLogQLScripts`
through the real `logql.Engine` and querier over a filesystem-backed chunk store (TSDB index), so
the full storage read path and parsing/extraction pipeline are exercised end to end.

The format is adapted from Prometheus' [`promqltest`](https://github.com/prometheus/prometheus/tree/main/promql/promqltest)
DSL.

For syntax highlighting of `.logqltest` files in GoLand, VS Code or Zed, see `tools/syntax/logqltest`
in the `grafana/loki-toolbox` repository.

## Commands

A script is a sequence of `load`, `clear` and `eval` commands. Blank lines separate blocks, and
`#` starts a comment (ignored to end of line, except inside `"…"` or `` `…` `` quotes).

### `clear`

Resets all loaded streams, so the next `load` starts from a clean slate. Use it to isolate
independent scenarios within one file (see `testdata/AGENTS.md`).

### `load`

Loads log entries into the chunk store. Each indented line places entries on one stream:

```
load
  <stream-selector>  "<line>"  @ <start>  [repeat every <step> for <count>]  [metadata key1="value1" key2="value2"]
```

- `<stream-selector>` — a LogQL stream selector, e.g. `{app="foo", env="prod"}`.
- `"<line>"` — the log line. Use double quotes, or backticks (`` `<line>` ``) for a raw line that
  itself contains `"`, e.g. a JSON object for the `json` / `unpack` parsers. Neither form unescapes.
- `@ <start>` — **required** timestamp of the entry, as a Go duration offset from the script
  epoch (`t=0`), e.g. `@ 0s`, `@ 90s`, `@ 1m30s`. Repeat the selector on multiple lines to
  place entries at arbitrary different times.
- `[repeat every <step> for <count>]` — optional; generate `<count>` entries, the first at
  `@ <start>` and each `<step>` apart. The **square brackets are literal syntax**. Example:
  `@ 0s [repeat every 10s for 6]` → entries at 0,10,20,30,40,50s.
- `[metadata key1="value1" key2="value2"]` — optional structured metadata attached to the
  generated entries, as space-separated `key="value"` pairs (a key may itself be double-quoted
  if it contains whitespace). The **square brackets are literal syntax**.
- `{{.i}}` anywhere in the line is replaced with the 0-based index of the generated entry, e.g.
  `"value={{.i}}"` produces `value=0`, `value=1`, … — handy for `unwrap` scenarios.

`load` blocks are additive and may be interleaved with `eval` commands.

### `eval`

Evaluates a query and checks its result. `instant`/`range` are for a metric query (results of
type vector/scalar/matrix); `select` is for a log-selection query (results of type streams — see
"Log-selection window" below), which has no notion of a step.

```
eval instant at <time> <logql>
  <expected series...>

eval range from <t0> to <t1> step <step> <logql>
  <expected series...>

eval select from <t0> to <t1> <forward|backward> <logql>
  <expected streams...>
```

- Times (`<time>`, `<t0>`, `<t1>`, `<step>`) are Go durations offset from the script epoch.
- `forward` / `backward` — **required** on `select`, and `select` only: the order log lines are
  returned in, which is the order the expected block is written in (see "Log-selection direction"
  below).
- Expected results follow on indented lines. The block ends at a blank line, a dedented line,
  or EOF.

### `limits`

A `limits` line inside an `eval` block sets per-tenant limits for that eval only:

```
eval instant at 60s count_over_time({app=~"a|b|c"}[1m])
  limits max_query_series=2
  expect fail msg: maximum number of series (2) reached
```

- Pairs are `<key>=<value>`, space-separated, all on one line. Every value is a positive integer.
- Known keys: `max_query_series` and `max_query_intermediate_series`. Loki never applies an
  intermediate series limit below the series limit, so set both to fail a query on the intermediate one.
- `max_query_intermediate_series` is a per-job limit, so a sharded stack counts per shard while a
  direct stack counts the whole query. Pick a limit that fails (or passes) however the series spread
  over the shards. The harness makes four shards for every 8-hour index split a query's range
  crosses, so `n` series always leave some shard holding at least `ceil(n / shards)`. A window of a
  minute or two crosses at most one boundary, which is eight shards; a longer window needs its own
  bound.
- The limits apply on every stack, in the querier and in the query-frontend, and replace the
  stack's own limit for that eval.
- An unknown or repeated key, or a second `limits` line in the same block, fails the script.

## Expected results

- **Vector** (instant queries): one line per series, `{labels} <value>`.
- **Scalar** (e.g. `1 + 2`): a single line with just the number.
- **Matrix** (range queries): one line per series, `{labels} <p0> <p1> …`, one point per step
  from `<t0>` to `<t1>`. Use `_` for a step with no point.
- **Streams** (log-selection queries, e.g. `{app="foo"} |= "bar"`): one line per log entry,
  `{labels} "<line>" @ <ts>  [metadata key1="value1" …]  [parsed key1="value1" …]` (or
  `` `<line>` `` for a raw line).
  Several lines sharing the same `{labels}` belong to one stream and are checked as an exact,
  ordered sequence — a stream's line order is meaningful (it follows the query direction), unlike
  the set of series in a vector/matrix. Distinct label sets are compared as a set
  (order-independent), like series.
  `{labels}` holds the **stream labels alone**; the two optional clauses carry the other label
  categories — see "Categorized labels" below.

Point syntax (from promqltest):

- plain floats: `6`, `1.5`, `-2`
- `NaN`, `+Inf` / `Inf`, `-Inf`
- `_` — a gap (no point at that step; matrices only)
- `<base>[±<step>]x<count>` — expands to `count+1` points: `2+3x2` → `2 5 8`; `1-1x2` → `1 0 -1`;
  `4x3` → `4 4 4 4`

Label sets are compared as sets (order-independent). Note that a **metric** query promotes
**structured metadata into the result label set**, so a stream loaded with
`[metadata detected_level="info"]` produces series labelled `{…, detected_level="info"}`. A
log-selection query does not — see "Structured Metadata and Parsed Fields" below.

An **empty-value label is significant**: `{app="a", age=""}` asserts that `age` is present with an
empty value (e.g. from a `json` expression whose path is missing, or `logfmt --keep-empty`), which is
distinct from omitting `age` entirely.

### Structured Metadata and Parsed Fields

A LogQL label belongs to one of three categories: a **stream** label from the selector, a
**structured metadata** label attached at ingest, or a **parsed** label a pipeline stage extracted.
Log-selection results keep the three apart, so an expected line writes the stream labels in
`{labels}` and pins the other two with an optional `[metadata …]` / `[parsed …]` clause — the same
`key="value"` syntax as a `load` line's metadata, again with **literal square brackets**:

```
load
  {app="a"} "boom" @ 10s [metadata lvl="error" trace_id="abc"]
  {app="a"} "fine" @ 20s

eval select from 0 to 30s forward {app="a"}
  {app="a"} "boom" @ 10s [metadata lvl="error" trace_id="abc"]
  {app="a"} "fine" @ 20s
```

- Each clause is the **complete** expected set for its category, compared order-independently. A
  line written **without** a clause asserts the entry carries nothing in that category — so `"fine"`
  above has no metadata, and neither line has a parsed label.
- Both entries share one stream. Metadata stays out of the stream labels, so a high-cardinality
  value like `trace_id` does not split the result into one stream per line.
- Writing the categories apart is what catches a label that moves between them. `| label_format`
  reads a metadata label and writes a **parsed** one:

  ```
  eval select from 0 to 30s forward {app="a"} | label_format level=lvl
    {app="a"} "boom" @ 10s [metadata trace_id="abc"] [parsed level="error"]
  ```

  `lvl` has left the metadata and `level` has appeared in the parsed labels, while `{app="a"}` is
  unchanged.
- The clauses are ordered, `[metadata …]` before `[parsed …]`. The other way round is an error, not
  a silently dropped clause.
- An empty value is significant here too: `[metadata lvl=""]` asserts `lvl` is present and empty,
  distinct from an absent `lvl`.
- Both clauses are for `eval select` only; a metric query has no per-entry labels, and asserts
  metadata through its result label set instead.

Results only come back in categories because the harness **asks for them that way**. Every
[execution stack](#execution-stacks) sends the `categorize-labels` response encoding flag
(`X-Loki-Response-Encoding-Flags: categorize-labels`) on a query, as Grafana's Loki datasource does
on every data query — Explore, dashboards, and alerting alike. So these scripts assert the shape a
Grafana user actually sees, not the plain-API default.

Without the flag Loki merges all three categories into one label set: the example above would return
`{app="a", lvl="error", trace_id="abc"}` and `{app="a"}` as **two** streams, with nothing on an entry
to say which category a label came from. The flag is set in two places, since it is read twice:

- The query-frontend stacks put it on the HTTP request *and* its context (`exec_query_frontend.go`).
  The frontend's response encoder reads the header to write the categories into the JSON; the
  querier reads the context copy — forwarded through `QueryRequestWrap` — to categorize at all.
- The direct stack injects it straight into the engine's context (`exec_direct.go`), since it has no
  frontend in front of it.

The flag applies to log-selection queries only, so metric results are untouched.

Every `eval` must assert exactly one kind of result — series, log streams, a scalar,
`expect empty`, or `expect fail`; otherwise the harness errors (a forgotten expected block would
otherwise pass vacuously on an empty result). This result is the default of the eval. `expect fail`
lines [scoped to some stacks](#failures-on-some-stacks) can be added to it, or replace it when they
cover every stack.

### Log-selection window

A log-selection query's window is **start-inclusive, end-exclusive**: `[t0, t1)` for
`eval select`, and `[T−30s, T)` for `eval instant at T` (a fixed 30s look-back). This is the
opposite of a metric range vector's `(start, end]` — a line exactly at `t1` (or at the instant
`T`) falls **outside** the window:

```
load
  {app="foo"} "in range"    @ 10s
  {app="foo"} "at boundary" @ 20s

eval select from 0 to 20s forward {app="foo"}
  {app="foo"} "in range" @ 10s
```

### Log-selection direction

Every `eval select` states its direction between the window and the query: `forward` reads the
window oldest line first, `backward` newest line first.

```
load
  {app="foo"} "1st" @ 10s
  {app="foo"} "2nd" @ 20s

eval select from 0 to 30s backward {app="foo"}
  {app="foo"} "2nd" @ 20s
  {app="foo"} "1st" @ 10s
```

The direction only changes the order lines come back in, never which lines match: the window
bounds and the pipeline are unaffected. Expected lines within one stream are compared in the order
they are written, so a `backward` block lists them newest first. Streams themselves are still
compared as a set, and each is ordered independently.

### Empty results

To assert that a query returns no series or streams — e.g. `absent_over_time` over present data,
a comparison whose sides never match, or a selector matching no stream — use `expect empty`:

```
eval instant at 60s count_over_time({app="missing"}[1m])
  expect empty
```

### Failure assertions

To assert that a query fails on every stack (at parse or evaluation time), use `expect fail`:

```
eval instant at 0s count_over_time({app="foo"})
  expect fail
```

Optionally match the error: `expect fail msg: <substring>` or `expect fail regex: <re>`. An eval
takes one such line, plus any that are scoped to some stacks.

#### Failures on some stacks

A query can legitimately fail on some [execution stacks](#execution-stacks) only, or fail with
different messages. For example, each shard counts its own series against a limit. Name the stacks
before the message:

```
expect fail [on <stacks>] [msg: <substring> | regex: <re>]
```

`<stacks>` is an exact stack name in double quotes, or one of these groups:

| Group | Stacks |
|---|---|
| `direct` | the `direct (…)` stacks |
| `query-frontend` | the `query-frontend + query-scheduler (…)` stacks |
| `sharded` | the query-frontend stacks with sharding |
| `unsharded` | the direct stacks and the query-frontend stacks without sharding |

Here the unsharded stacks fail, and the sharded stacks return `{} 3`:

```
eval instant at 60s count(count_over_time({app=~"a|bar|db"}[1m]))
  limits max_query_series=1 max_query_intermediate_series=2
  expect fail on unsharded msg: maximum number of intermediate series (2) reached
  {} 3
```

- The unscoped expectation is the default. It applies to every stack that no scoped line covers.
- A scoped line replaces the default for its stacks. The order of the lines has no effect.
- Two scoped lines can't cover the same stack, even when one names a group and the other a stack.
- Every stack needs an expectation, and a default that no stack uses is an error. So leave the
  default out when the scoped lines cover every stack, and only then.
- The query-frontend stacks skip an eval that expects a scalar. So a scalar default is also unused,
  and an error, when the scoped lines cover every direct stack.
- The stacks come before the message. A message that ends in ` on <group>` or ` on "<stack>"` is an
  error.
- `expect values-toleration` and `skip values-comparison` can't name a stack that expects a failure.

### Ordered results

Series are compared as a set (order-independent) by default. Prefix an instant query's expected
block with `expect ordered` to compare series **positionally** — needed for `sort` / `sort_desc`:

```
eval instant at 60s sort(count_over_time({app=~"a|b"}[1m]))
  expect ordered
  {app="a"} 1
  {app="b"} 2
```

`expect ordered` is instant-only; use distinct, non-`NaN` values so the order is unambiguous.

### Relaxing or skipping value comparison on some stacks

Every query runs on multiple [execution stacks](#execution-stacks). Loosen the comparison, or skip
it, when some stacks legitimately return different values. Keep every other stack exact.

Both directives take `<stacks>`: an exact stack name in double quotes, or a
[stack group](#failures-on-some-stacks).

`expect values-toleration <epsilon> on <stacks>` compares values on the named stacks, but with
`<epsilon>` in place of the default `1e-9` tolerance. Use this when a stack's result is
approximate, but the query still exercises a real assertion — e.g. a sharded query whose value goes
through a probabilistic sketch:

```
eval instant at 60s quantile_over_time(0.5, {app="a"} | logfmt | unwrap v [1m]) by (pod)
  expect values-toleration 0.02 on sharded
  {pod="1"} 3
  {pod="2"} 15
```

- `<epsilon>` is a plain positive, finite number, the same dual absolute/relative bound the
  default `1e-9` uses: a match if the absolute difference is within `<epsilon>`, or the
  difference relative to the larger magnitude is.
- May repeat with other stacks. Two directives can't cover the same stack, even when one names a
  group and the other a stack.

`skip values-comparison on <stacks>` drops the value check entirely for the named stacks:

```
eval instant at 60s some_query_with_a_nondeterministic_value({app="a"}[1m])
  skip values-comparison on sharded
  {app="a"} 3
```

- May repeat with other stacks, under the same rule: two directives can't cover the same stack.
- A named stack still runs the query, must not error, and is still checked for series/stream
  count, sample/line count, timestamps, and categorized labels. Only the float value comparison
  (or, for a log-selection query, the log line text) is skipped.

A stack can have `skip values-comparison` or `expect values-toleration`, not both — they're
contradictory ("don't compare" vs. "compare, loosely").

## Execution stacks

Each `eval` runs on multiple execution stacks:

- `direct (timestamp-first)` — the query runs straight through `logql.Engine` and the production
  querier over the chunk store.
- `direct (stream-first)` — the same, with stream-first execution enabled.
- `direct (dataobj)` — the direct stack with stream-first execution and data objects on. The
  stack has no query-frontend, so it marks every query as eligible for data objects itself. The
  querier reads the stream-first parts of a query from data objects and every other part from
  chunks. A query with a stream-first part that returns data must read data-object rows, or the
  eval fails. The check skips a query with another source of samples, such as `vector()` or a range
  aggregation that is not stream-first, because that source does not read data objects.
- `query-frontend + query-scheduler (no sharding, timestamp-first)` — a real frontend, scheduler, and querier loop.
- `query-frontend + query-scheduler (sharding, timestamp-first)` — the same loop with query sharding on.
- `query-frontend + query-scheduler (sharding, timestamp-first, logline)` — the sharded timestamp-first
  loop with the production Logline hint middleware over stored chunks.
  Only eligible queries receive hints; unsupported queries, instant metric queries, and
  `absent_over_time` intentionally bypass hints.
- `query-frontend + query-scheduler (sharding, stream-first)` — the same loop with query sharding
  and stream-first execution on.
- `query-frontend + query-scheduler (sharding, dataobj)` — the sharded stream-first loop over the
  `direct (dataobj)` querier. The frontend has data objects on, so it decides which queries a
  querier may read from data objects.
- `query-frontend + query-scheduler (sharding, dataobj and chunk)` — the same, but the querier reads
  the samples before 90s from chunks.
- `query-frontend + query-scheduler (sharding, dataobj, metastore gateway)` — the same, but the
  querier resolves the sections of the index runs via a metastore gateway.
- `query-frontend + query-scheduler (no sharding, timestamp-first, max query series cutoff)` — the
  unsharded loop with max query series cutoff on in every engine.

The logline fixture (`store_logline.go`) uses the production `builder.NewBuilder`, `ProcessStream`,
`Prepare`, and `Upload` path, with `Clear` for cleanup. It publishes indexes and their metadata through
the production store rather than handcrafting them, using the default index version and a 16s
document interval. Before the next `eval` after an additive `load` or `clear`, `scriptStores.setStreams`
rebuilds a shared snapshot of the current streams and synchronously polls the logline store, including
for empty data. The logline stack runs without an ingester, Kafka builder service, or caches.

Every stack runs with the default series limit of a tenant, which no script reaches.

A stack with another stack-wide series limit is built with a `stackOption` such as
`withMaxQuerySeries` (`exec.go`). A stack-wide limit that makes some queries fail would
need a scoped `expect fail` line in every eval that reaches it, so don't add such a stack to
`stackDefs`. Compare how each eval ends on two stacks instead, with
`runScript`, as
`TestLogQLScripts_ShouldEndEveryEvalTheSameWayOnTheDirectAndUnshardedQueryFrontendStacks` does.
`TestLogQLScripts_ShouldNotChangeAnyOutcomeWithTheMaxQuerySeriesCutoff` does the same with
max query series cutoff disabled and enabled.

## Example

```
load
  {app="foo"} "level=info status=200"  @ 10s [repeat every 10s for 6]
  {app="bar"} "level=error status=500" @ 10s [repeat every 10s for 6] [metadata detected_level="error"]

eval instant at 60s sum by (app) (count_over_time({app=~"foo|bar"}[1m]))
  {app="foo"} 6
  {app="bar"} 6

eval range from 0 to 60s step 30s count_over_time({app="foo"}[30s])
  {app="foo"} _ 3 3

eval select from 0 to 60s forward {app="foo"} |= "status=200"
  {app="foo"} "level=info status=200" @ 10s
  {app="foo"} "level=info status=200" @ 20s
  {app="foo"} "level=info status=200" @ 30s
  {app="foo"} "level=info status=200" @ 40s
  {app="foo"} "level=info status=200" @ 50s

eval select from 0 to 20s forward {app="bar"}
  {app="bar"} "level=error status=500" @ 10s [metadata detected_level="error"]
```

## Scope

Metric queries (results of type vector / scalar / matrix) and log-selection queries (results of
type streams — a stream selector with optional line/label filters, parsers, and formatters).
Tailing and `expect ordered` for streams are not yet supported.
