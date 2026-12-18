# pkg/logline/queryfrontend/

## What this package does

This package integrates the **logline index** into **Loki's query-range pipeline**. It
injects two middlewares around Loki's existing `queryrangebase` middleware stack to skip
or attach hint ranges for time intervals that the logline index proves contain no matching log lines.

## Architecture: Two-layer middleware

```
  Prefetch MW → [Loki: limits → query size limiter → SplitByInterval → cache → shard → ...] → Filter MW → queriers
```

1. **Prefetch middleware** (`loglinePrefetchHandler`): Sits *above* `SplitByInterval`.
   Parses the query, kicks off an async logline index lookup, and stores the result
   (hint time ranges + ingester cutoff) in context. Opt-in via `X-Logline-Index` header.

2. **Filter middleware** (`loglineFilterHandler`): Sits *below* the split middleware
   (`SplitByInterval`, or split-by-range for an instant metric query), the results cache,
   and sharding. For each split and shard sub-request, it consults the prefetched
   hints to either:
   - **Skip** the interval entirely (return empty response) if no hint ranges overlap.
     Quantile sketch shards (sharded `quantile_over_time`) and count-min shards
     (`approx_topk`) are the exception: each merge accepts only its sketch, so a
     miss passes the shard through instead of returning an empty matrix or vector.
   - **Forward** one request with the clipped raw hint ranges attached. Request bounds
     stay the sub-request's own (`TimeTs` for an instant request). Queriers use the ranges
     to skip storage work (see "Data objects" below for the data object reader).
   - **Pass through** if the interval is in the ingester window, is covered only by a
     pre-min-date sentinel, or on error/timeout. Ingester-window and pre-min-date
     intervals pass through before waiting for the lookup, so a limited query can
     return from them while the lookup is still running.

The filter reads the request's expression from `Plan.AST`, falling back to parsing
`Query`, because shard requests carry an internal operation in `Query` that is not LogQL.
A request it cannot read passes through. A metric split reads before its start, so
overlap and clipping use the window widened by the range interval and offset, with an
exclusive end of end minus offset plus 1ns (the querier's read window). Log splits use no
widening and no extra nanosecond.

An instant metric request uses its evaluation time as both start and end, so its window
is that time widened the same way. The filter keeps `TimeTs` and attaches the hint ranges
in the lookback. Split-by-range gives each instant sub-request its own offset or
evaluation time, so each gets its own window. A skipped instant request returns an empty
vector. A skipped `first_over_time` or `last_over_time` shard returns an empty matrix
instead: the querier returns a matrix for one, and its merge accepts only a matrix. The
prefetch middleware skips the lookup for a log selector on the instant endpoint, because
the querier rejects it.

## Key integration points

- **Wiring**: `WrapMiddleware` / `WrapMiddlewareWithStore` in `integration.go` create the
  store, hint provider, optional cache, and compose the middleware stack.
- **Per-tenant settings are limits.** The mode and the minimum query bytes are
  `limits_config` fields (`logline_query_mode`, `logline_query_min_query_bytes_for_index`),
  so a tenant overrides them in the runtime config like any other limit. A request
  with `X-Logline-Index: live` skips that byte threshold. Dry-run, and live mode from
  the tenant limit or the `logline.query` settings, still apply it.
- **Hint provider**: `pkg/logline/hintprovider` does the actual index lookups.
- **`max_conjunctions`** (default 1) bounds the needle sets a query is planned
  into. The frontend uses it for the eligibility check, the hint cache key and
  the plan, and sends the planned needles to the querier in
  `LoglineIndexRequest.conjunctions`. The querier does not plan, so it has no
  setting for this. Set it above 1 explicitly to enable multiple conjunctions
  on a cell.
- **Store**: `pkg/logline/store` manages the logline index data (object storage, polling).
- **Loki codec**: `mergeLokiResponse` in Loki's `pkg/querier/queryrange/codec.go` merges
  sub-interval responses. It inherits `Direction`, `Limit`, and `Version` from
  `responses[0]`, so any empty response returned by the filter middleware **must**
  faithfully copy these fields from the original `LokiRequest`.

## Common pitfalls

### Ingester window

The logline index only covers data in object storage. Recent data still in ingesters
is always passed through. The `ingesterCutoff` is computed from
`QueryIngestersWithin` (from Loki's querier config).

The prefetch middleware reads the clock once per query, before the byte threshold, and
the dry-run and live paths use that cutoff. When the lookup would only read the ingester
window, the lookup never starts, so the middleware skips the index-stats call too. A
live query skipped this way records `recent_data_only`, not `query_too_small` or
`size_estimate_failed`. Dry-run also skips the lookup and the call when the first step's
window ends after the cutoff, even if its lookback reaches past it: every later window
ends after the cutoff too, so the report would score no step.

`X-Logline-Index: live` skips the index-stats call that checks the byte threshold, so
the lookup runs even when that call would fail. Dry-run, and live mode from the tenant
limit or the `logline.query` settings, still make the call. A live-header query that
only reads the ingester window still skips the lookup and records `recent_data_only`,
because the check that starts the lookup doesn't depend on the byte threshold.

### Query groups

Grafana's Loki datasource splits a long query by time and sends the group's range
with every split (`X-Query-Group-Id`, `X-Loki-Query-Group-From` and `-To`). With the
`logline_query_group_planning` limit, live mode uses it:

- The first split gates on the whole group's index-stats bytes and returns them in
  `X-Loki-Query-Group-Estimated-Bytes`, which `Codec.EncodeResponse` copies to the
  HTTP response. It looks up the whole group, which fills the hint cache, except the
  day of the ingester cutoff at the group's end and later days. Only the splits that
  read those days look them up.
- `max_query_length` also limits index-stats requests, so the first split estimates
  a longer group in pieces no longer than the smallest limit of the query's tenants.
  It stops once the pieces reach the size threshold and prorates their bytes over
  the rest of the group by time.
- Later splits send the estimate back. They gate on it without an index-stats call
  and look up their own window, which the hint cache serves until its TTL ends. A
  split that runs after that looks its days up again.
- Instant requests only use the group once it has an estimate, so logs volume edge
  requests don't duplicate the first split's group estimate and lookup.
- A first split that only reads the ingester window still gates on and looks up the
  group. Without a size gate (a 0 threshold or the `live` header) no estimate goes
  back, so every split acts as the first, and the hint cache answers the days that
  earlier splits looked up.
- The filter still uses each split's own ingester cutoff.

### Pass-through intervals don't wait for the lookup

Ingester-window and pre-min-date intervals pass through whatever the lookup returns,
so the filter dispatches them without waiting. This changes what some signals count:

- `logline_query_frontend_passthrough_sub_requests_total` counts these intervals even
  when the lookup fails or times out. `logline_query_frontend_hint_passthrough_total`
  (`caller="filter"`) and `QueryStats.PrefetchCalls` only count sub-requests that
  waited for the lookup.
- A lookup still running when the query returns is canceled. It counts in
  `logline_query_frontend_hint_lookups_canceled_total` and not in
  `logline_query_frontend_hint_provider_duration_seconds`, which only observes
  lookups that finished. The lookup of a query group's first split keeps running,
  up to `hint_timeout`, so the group's later splits find its days in the hint cache.
- When no sub-request can use the lookup, the prefetch middleware doesn't start it.
  If the part of the query outside the ingester window predates the index, the
  middleware records the pre-min-date range the lookup would have returned, so the
  hint status, ranges and outcome match a query that ran the lookup.

### Document shards

v5 hint ranges belong to one document shard: the top bits of a stream's
fingerprint (`hintprovider` invariant 15). A shard sub-request reads only the
streams in its query shards' fingerprint bounds (`GetFromThrough`), so the
filter keeps the ranges whose document shard lies in those bounds, plus every
range without a shard. A request without shards keeps every range, and so
does a query shard starting at or below `logline.MaxMappedFingerprint`: the
ingester remaps colliding streams into that space, so they can belong to any
document shard. Prefetched
ranges are grouped by document shard, and ranges of different shards overlap
in time, so `overlappingSpans` searches each group on its own.

The hint range duration in the query stats and the dry-run report use the
time union (`hintprovider.TimeUnion`). Dry-run verifies entries by time
alone, and a per-shard sum would count the same time once per shard.

### Data objects

The chunk store skips chunks and blocks that overlap no range. The data object reader
(`pkg/querier/dataobjread`, `QueryTimeRange`) serves stream-first metric requests. It uses the
ranges at three levels (see `docs/internal/dataobj-logline-hints.md`):

1. It asks the metastore for the bounds of the ranges: from the start of the first range to the
   end of the last. It does not ask for each range or for the whole query window.
2. It prunes a logs section whose time range overlaps no range, before it opens the object.
3. It reads only the rows inside the time union of the ranges. One row predicate on the
   timestamp column does this (`logs.TimeRangesRowPredicate`). The row reader prunes the
   pages outside the ranges. It decodes the other columns only for the rows inside.

The reader ignores the document shard of a range. Reading the union of every shard's ranges
returns a superset of what the shards need. The querier still filters the samples to the
same union.

### Hint range cap

Every split and shard sub-request carries its own copy of the hint ranges in its
window. With v3 and v4 hints, every shard sub-request of a split carries the same
full list, so a lookup with many ranges is copied once per sub-request in the
frontend, the scheduler and the querier. `max_hint_ranges_per_request` (default
100,000, 0 disables it) caps the ranges the filter attaches to one sub-request. The
cap is fixed rather than scaled by query parallelism: it bounds one sub-request,
and the parallelism limit bounds how many are in flight.

Over the cap, `coarsenHintRanges` merges the smallest gaps between a document
shard's ranges. The wider ranges still cover every match, so a coarsened
sub-request reads more chunks but doesn't miss lines.

- Ranges of different document shards never merge, and every range keeps its
  shard. `iter.NewHintTimeRanges` copies a range without a shard into every
  shard's list, so dropping the shard would multiply the list on the querier.
- Each overlapping document shard keeps at least one range, so a sub-request that
  overlaps more document shards than the cap gets one range per shard.
- The gaps equal to the smallest kept gap are kept evenly spread in time. v5
  documents have a fixed width, so many gaps can be equal, and keeping the first
  ones would merge the rest of the window into one range.
- Memory is bounded by the cap, not by the lookup. `overlappingSpans` finds each
  group's overlapping ranges by index without copying them, and `selectGaps` keeps
  the largest gaps in a min-heap of at most cap entries. Picking the gaps takes two
  passes over the ranges, and emitting the result a third.

`logline_query_frontend_sub_request_hint_ranges` observes the ranges attached to
each narrowed sub-request, after coarsening, and
`logline_query_frontend_coarsened_sub_requests_total` counts the coarsened ones.

### Detected fields

The prefetch middleware also handles `DetectedFieldsRequest`, for both
`detected_fields` and `detected_field/{name}/values`. The detected fields handler turns
it into one `BACKWARD` `LokiRequest` limited to the line limit, and the filter treats
that request like any log query.

Detected fields only look up hints in live mode. Dry-run verifies hints against the log
lines or samples in the response, and a detected fields response has neither. Detected
fields only accept a log query and get the same hints that query gets, so dry-run on log
queries covers their correctness. The detected fields handler rejects a metric query, so
the prefetch middleware skips the lookup for one. No sub-request could use the hints.

### Hint timeout

If the async hint lookup doesn't complete within `HintTimeout` (default 15s), the
filter middleware falls back to passthrough — it does not block or fail the query.

The timeout applies to each sub-request, not to the lookup. A live lookup keeps
running, so sub-requests that reach the filter in a later wave wait up to
`HintTimeout` again.

### Query size limiter

Loki checks `max_query_bytes_read` above `SplitByInterval`, before the filter runs. When
the prefetch middleware starts a live lookup, it puts `splitHintResolver` in the context
(`queryrange.WithSplitHintResolver`). When the estimate of a log query is over the limit,
the limiter splits the query with the splitter `SplitByInterval` uses and asks
`splitHintResolver.Resolve` which hint ranges the filter will attach to each split.
`Resolve` runs the filter's planners, `planBeforeLookup` and `planWithLookup`, so the
limiter has no copy of the filter's rules. The limiter then makes one index-stats call
limited to the hint ranges, counting a split that passes through in full.

- `Resolve` waits up to `HintTimeout`, like a sub-request. A lookup that fails or times
  out, or one after which every split passes through, narrows nothing, so the
  unfiltered rejection stands. `Resolve` returns an error only when the query's
  context is done, because the query was canceled or timed out.
- The limiter asks only about a query over the limit, so a lookup that times out, does
  not support the query, or fails blocks it, and the filter never runs. `Resolve`
  counts that lookup in `logline_query_frontend_hint_passthrough_total` with
  `caller="limiter"`, and like the filter logs a warning on a timeout or a lookup error.
  A query the limiter lets through is counted by the filter, with `caller="filter"`. A
  canceled query counts nothing.
- The limit applies to the larger of the request's and the query limits context's
  estimates, so both have to be at or under it. A context can cover more than the
  request: Grafana sends a 7-day query as seven 1-day requests, and sends the 7-day
  context only with the first. When a wider context is over the limit, the limiter
  rechecks it first, with its own splits, and only when it has the request's query.
  `Resolve` narrows the splits inside the lookup's window (`lookupStart`, `lookupEnd`)
  and counts the others in full, because a missing hint outside it is not a miss. With
  query group planning, the first split looks up the group's indexed days, so it can
  narrow every split of the context. While the context stays over the limit, the
  limiter doesn't recheck the request.
- The limiter plans unsharded splits. A split keeps the ranges of every document shard,
  and coarsening shares the cap between them, so the estimate is an upper bound on what
  the shard sub-requests read.
- Metric queries don't recheck. Their limiters don't ask for `splitHintResolver`.

### Hint wait

The hint wait is the wall time during which at least one sub-request was held at the
filter for the lookup. It is the latency Logline adds by holding sub-requests, which
isn't all of the latency Logline adds: it leaves out the index-stats call that checks
the byte threshold. `X-Logline-Index: live` does not make that call. The filter runs
once per split and shard sub-request, and those wait in parallel and in waves, so
`waitTracker` records the union of their wait intervals rather than the sum. The query
size limiter's wait in `splitHintResolver.Resolve` counts too, because it also holds the
query for the lookup.

The prefetch middleware reports the wait once per live query that starts a hint
lookup: on the response as `Logline.HintWaitTime` (`logline_hint_wait_time` on the
`metrics.go` line) and in the `logline_query_frontend_hint_wait_seconds` histogram.
The histogram also counts failed queries, and records a zero when the hints were ready
before any sub-request needed them or when no sub-request could use them, so the
lookup didn't run. Dry-run queries and queries skipped before the lookup aren't
observed.

The histogram's `status` label is the hint status when the query returns, not whether
a sub-request timed out. `incomplete` includes queries that the results cache answered
before the lookup finished, with a zero wait. `ok` includes queries whose sub-requests
timed out, if the lookup finished before the query did. A timed-out wait shows up as a
wait of at least `HintTimeout`.

### Query stats

Logline stats travel on the response `Statistics.Logline`, not on counters on the
prefetch result. They reach the frontend `metrics.go` line as `logline_*` fields and the
HTTP response as `data.stats.logline`. `Statistics.Logline` is a pointer that is nil for
queries that didn't go through this middleware, so the JSON key is left out for them.
Use `Statistics.LoglineStats()` to set fields.

The filter adds the skipped and narrowed counts to the response it returns, so the split
and shard merges sum them and discarded responses (retries) drop them. The prefetch
middleware adds the rest to the final response: the lookup
status, time and ranges, the hint wait time, the lookup's object storage I/O, copies of
`Index.ShardPlannedChunks` and `Index.ShardPlannedChunksScanned`, the chunk filter ratio,
and the outcome. `Logline.Merge` sums the two counts and keeps the first value of every
other field.

The chunk filter ratio compares `Index.ShardPlannedChunks`, the chunks shard planning
estimated, with `Index.ShardPlannedChunksScanned`, the chunks scanned for the same
requests (`Store.TotalChunksScanned` plus ingester matches). The shard middleware records
both per split, so splits that bypass shard planning count toward neither.

`loglineOutcome` sets `Logline.Outcome`, which tells whether the index skipped data or
why it didn't:

1. The three early skips in the prefetch handler record `unsupported_query`,
   `size_estimate_failed` and `query_too_small`, in live mode only. A query that
   reads only the ingester window skips the size estimate, so it never records the
   last two. `X-Logline-Index: live` also skips the estimate, so only live mode from
   the tenant limit or the `logline.query` settings records `size_estimate_failed`
   and `query_too_small`. Metric queries that `SupportedMetricQuery` rejects return
   before these skips. They get no `Logline` stats, so outcome counts leave them out.
   `SupportedMetricQuery` rejects an `absent_over_time` wrapped in a vector
   aggregation, because a skipped sub-request would need the wrapper applied to its
   answer. A bare `absent_over_time` is hinted: a skipped sub-request answers 1 on
   every step, labeled by `logql.AbsentLabels`, so it merges with the narrowed
   sub-requests into one series.
2. A lookup that didn't end `ok` maps to `unsupported_query`, `lookup_failed`,
   `lookup_timeout`, `answered_before_lookup`, `canceled` or `recent_data_only`.
   A lookup still running when the query returns is `lookup_timeout` if a
   sub-request gave up waiting for it, and `answered_before_lookup` otherwise.
3. Without shard planning, the outcome is `skip_ratio_unavailable`.
4. If no sub-request was skipped or narrowed, it is `time_range_not_indexed`.
5. A ratio below `tinyDataSkippedRatio` (0.25) is `tiny_data_skipped`, and anything else
   is `data_skipped`.

## Files

| File | Purpose |
|------|---------|
| `middleware.go` | Prefetch + filter middleware handlers, `emptyLokiResponse`, `clipHintRangesForInterval` |
| `plan.go` | `planBeforeLookup`, `planWithLookup`: the filter's decision for a sub-request (pass through, skip, narrow), without side effects |
| `split_hint_resolver.go` | `splitHintResolver`: the hint ranges the filter will attach to each split, for the query size limiter (`queryrange.SplitHintResolver`) |
| `coarsen.go` | `overlappingSpans`, `hintRangesForSpans`: a sub-request's hint ranges, coarsened to `max_hint_ranges_per_request` |
| `integration.go` | `WrapMiddleware` / `WrapMiddlewareWithStore` — builds and composes the full stack |
| `config.go` | `Config`, the `logline.query` section: enable switch, parallelism, timeouts, cache settings, hint range cap |
| `limits/definitions.go` | The per-tenant `Limits` interface |
| `metrics.go` | Prometheus metrics for hint provider duration, canceled lookups, hint wait, ranges returned, ranges per sub-request, coarsened sub-requests, passthrough/skip/narrow counts |

## Running tests

```sh
cd pkg/logline/queryfrontend && go test -v ./...
```
