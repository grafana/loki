# pkg/logline/correctness/

Continuously verifies that queryable terms in Loki are reflected by overlapping logline indexes.

## Invariants

1. **No pre-start / retention-edge querying**
   - Random test ranges must never start before `max(startedAt, now - max_lookback)`.
   - `started_at` is the farthest lookback; `max_lookback` (default 30d) clamps away from retention deletion races.
   - Combined with the ingester window, this avoids asserting correctness for data that predates this verifier process or sits at the retention boundary.

2. **Ingester window respected**
   - Test ranges must end at or before the pinned snapshot's `IngesterCutoff` (`now - query_ingesters_within` unless index progress is live).
   - `pickRandomRange` slides each range back so it ends on a minute, unless that would start it before `max(startedAt, now - max_lookback)`. The sample is fetched newest first, so its needle sits at the end of the range, and a metric request with `align_queries_with_step` drops the final partial minute. Sliding back keeps both bounds above.
   - Ingesters cover the data after the ingester cutoff, `query_ingesters_within` by default; correctness tests only verify object-storage-backed data.
   - Indexes whose `MinRecordTs` falls within the ingester window are filtered out — they contain data still covered by ingesters.
   - A cycle (and a debug request) takes one store snapshot at the start and pins it on the context. The range, the hint lookup and the overlapping-index lists all use that snapshot's cutoff and files.

3. **Cross-system verification**
   - For the selected needle, sampled Loki result entries are passed to `verifyHints` (defined in `verify.go`).
   - `verifyHints` calls `QueryHintProvider.ProvideHints` and performs coverage analysis locally.
   - A test is only `correct` when all sampled results are covered by hint ranges and at least one sampled result exists.
   - Coverage is per stream: a range covers a result only if `verification.RangeCoversEntry` matches its timestamp and its stream's document shard. The stream's fingerprint comes from its categorized stream labels via `logline.StreamFingerprint`.
   - False positives are hint ranges that cover no sampled result; they are tracked via metrics but do not affect correctness.
   - Coverage boundaries are inclusive on both start and end.
   - `verificationReport.Correct` requires zero false negatives and at least one result (`FalseNegatives == 0 && TotalResults > 0`).
   - Cycles pick among five hint-query shapes with equal weight: structured
     metadata label filter (`sm_label_filter`), stream label filter
     (`label_filter`), post-parser JSON (`json_label_filter`:
     `{sel} | json | field="value"` from a top-level JSON string on the
     sampled line), line filter (`|= "needle"`), and metric range
     (`metric_range`: `sum(count_over_time(<line filter> [5m0s]))` at a
     1-minute step). The chosen path is tried first; on failure the cycle
     falls back to a line-filter needle. The metric arm also falls back when
     the widened `ReadStart` is before `store.MinDate()` or
     `max(startedAt, now-maxLookback)`, when the sampled line is after
     `ReadEnd`, or when `ReadEnd` is after the snapshot's ingester cutoff.
     JSON fields must be LogQL identifiers, long enough for n-grams,
     `IsVerbatimLineLiteral`, and a substring of the raw line. Keys that
     already exist as stream or SM labels are skipped (`| json` extracts
     those as `name_extracted`, so `| name="..."` would filter the stream/SM
     label and can return zero hits).
     The JSON arm falls back to a line filter, and logs
     `msg="json hint query disabled; falling back to line filter"`, when any
     label name that `/labels` returns for the range ends in `_extracted`
     (`hasLabelNameWithExtractedSuffix`). `/labels` is called without a
     selector, so a label on any stream in the tenant counts.
     `| json` renames a key that clashes with a stream or SM label to
     `<key>_extracted` without checking whether it is taken, so it can
     overwrite an existing stream label. The categorized response then leaves
     the label out of the stream labels, so the fingerprint above hashes a
     different stream and can put the result in the wrong document shard.
     Loki query requests must send
     `X-Loki-Response-Encoding-Flags: categorize-labels` so SM appears on
     entries (otherwise Loki folds it into stream labels). Loki and ProvideHints
     must see the same query string: Logline looks up value n-grams for the
     log shapes, but Loki's result set differs.
   - A `metric_range` cycle does not call `ProvideHints`. It runs that query
     twice on one endpoint, `X-Logline-Index: live` with
     `X-Logline-Skip-Cache` and `X-Logline-Index: off`, both with
     `Cache-Control: no-cache`. `Correct` means the two matrices are equal and
     the live matrix has a sample greater than zero. Both empty, or a match of
     only zeros, is incorrect. Overlapping indexes use the widened read bounds.
     A live `stats.logline.hintStatus` of `error`, `incomplete` or `canceled`
     is a cycle error, like a failed `ProvideHints` on the log path. A live
     request the frontend passed through for another reason (size gate,
     unsupported query, logline off, nothing narrowed) is scored like any
     other. It runs the same plan as the off request, so it matches.

4. **Operator visibility**
   - Every non-skipped cycle emits a `msg="correctness cycle step"` log at each major step: `picked_range`, `picked_label_value`, `fetched_sample_logs`, `picked_needle`, `fetched_verification_results`.
   - Final outcome is logged as `msg="correctness cycle completed"` with the cycle report (selector, range, needle, candidate counts, true/false positives, correctness).
   - On incorrect cycles, `correctness failure detail` includes `excluded_covering_fn_count`, and each matching index is logged as `correctness failure FN covered by ingester-window index` — candidates for the Loki event-time vs logline `min_rec_ts` asymmetry (metadata only; no term probe). A `metric_range` failure emits `correctness failure detail` and `correctness failure overlapping index` only.
   - Aggregate counters are exported via Prometheus metrics.

5. **Queryable token requirement**
   - Needles must produce at least one n-gram using the same normalization path as indexing (`logline.ExtractFeatures`).

6. **Debug handler consistency**
   - The `/correctness/debug` handler must use the same core logic as `runVerificationCycle`: `buildLineFilterHintQuery` / `buildLabelFilterHintQuery` / `buildJSONLabelFilterHintQuery` + `newHintQuery` for query construction (via `query_type`), `hasLabelNameWithExtractedSuffix` to fall back from `json_label_filter` to a line filter (setting `fallback_reason`), `verification.RangeCoversEntry` for coverage checks, and `verifyHints` for coverage analysis.
   - Never duplicate or inline these primitives — drift between the debug endpoint and the cycle makes the debug endpoint unreliable for diagnosing correctness failures.
   - `metric_range` cycles are excluded for now: the handler rejects that `query_type`, so a metric failure cannot be replayed through it. Support is planned for a follow-up.
