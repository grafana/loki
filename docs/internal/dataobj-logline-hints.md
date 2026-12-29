# Reading less of a data object with Logline hints

The Logline index knows which time ranges can hold lines that match a query.
The query-frontend sends these hint ranges with each sub-request.
The data object reader uses them to skip I/O and decoding.

The reader plans the reads of a query (the planner) and runs them with one row reader for each logs section.
For a stream-first metric request, the store hands the request to the reader.
This page explains what a hint range is, how the reader uses it, and what keeps the result correct.

## Hint ranges

A hint range is a half-open time range `[Start, End)`.
A log line outside every hint range cannot match the query.
A range can also carry a document shard, which limits it to the streams of that shard.
The reader ignores the document shard and uses the time union of all ranges.
A read of more than the shard needs is always safe.
The section "Why the result stays correct" explains why.

Where the ranges come from:

- The Logline index builder builds the index from the ingest stream.
- The query-frontend looks up the ranges for a request when Logline filtering is on. The mode is off, dry-run or live.
- In live mode, the query-frontend attaches the ranges to each sub-request that it narrows. In dry-run mode, it looks them up and verifies them, but it sends none to the queriers.
- The query-frontend and the querier discard the hint ranges that a client sends. Only the lookup sets them.

## What the reader does

The reader uses the ranges at three levels:

| Level | Input | Effect |
|---|---|---|
| 1. Metastore window | Bounds of all ranges | The metastore opens fewer index objects and returns fewer sections. |
| 2. Section pruning | Time union of all ranges | The planner prunes a section whose time range overlaps no range, before it opens the object. The planner keeps a section with an unknown time range. |
| 3. Row predicate | Time union of all ranges | The row reader keeps the rows inside the ranges. It prunes the pages outside the ranges. It decodes the other columns only for the rows inside. |

Levels 1 and 2 use metastore data only. They read no logs data object.
Level 1 narrows the window of the metastore request, so it applies before the metastore reads any index object.
The metastore returns the sections in batches.
Level 2 runs on each batch, before the planner opens the objects of that batch.
The metastore request has the same fields as without hints. Only its time window is narrower.

Two counters measure level 2:

- `loki_querier_dataobj_time_range_hint_sections_checked_total` counts the sections that the planner checks against the ranges.
- `loki_querier_dataobj_time_range_hint_sections_pruned_total` counts the sections that it prunes.

The query stats log of the query-frontend has the same two counts for each query: `dataobj_time_range_hint_checked_sections_count` and `dataobj_time_range_hint_pruned_sections_count`.

## How a query runs

```mermaid
flowchart TD
    frontend["Query-frontend: looks up the ranges in the Logline index"] --> querier["Querier: keeps the ranges on the request"]
    querier --> store["Store: clips the ranges to the query window and keeps their time union"]
    store --> planner["Planner: sets the metastore window and prunes sections"]
    planner --> reader["Row reader: one task for each section, with the time predicate of the query"]
```

A query without hints gets a plain time predicate on the query window.
All tasks of a query share one time predicate.

### Example

The window is `[0, 100)`. The hint ranges are `[10, 40)` and `[60, 70)`.

| Step | Result |
|---|---|
| Metastore window | Start 10, end 70 |
| Section pruning | A section with the time range `[45, 55]` overlaps no range, so the planner prunes it. A section with the time range `[5, 45]` overlaps `[10, 40)`, so the planner keeps it. |
| Row predicate | The row reader keeps the rows in `[10, 40)` and `[60, 70)`. |

## Why the result stays correct

- Every level reads a superset of what the ranges need.
- The store clips the ranges to the query window, so no range reaches outside it.
- The ranges are half-open and the time range of a section is closed. So the section check keeps a section that ends exactly at the start of a range.
- The metastore builds the time range of a section from the index entries that overlap its window. The range can be narrower than the section, but it covers every row inside the window. So the section check does not prune a section that the ranges need.
- A hint list with no range inside the window is not the same as no list. It keeps no row, so the planner returns before any request.
- For each listed stream, the reader returns every row inside the union. The querier then filters the final samples to the same union. The LogQL pipeline drops the lines that do not match.
- So a row that a document shard would exclude never changes the result.
- The reader trusts the ranges. A match that the index misses is a missing sample, as it is on the chunk store.
