package queryfrontend

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/tenant"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/zeebo/xxh3"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/loghttp"
	"github.com/grafana/loki/v3/pkg/logline/querybounds"
	logline_query_limits "github.com/grafana/loki/v3/pkg/logline/queryfrontend/limits"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	logqlstats "github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/querier/queryrange"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/validation"

	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	"github.com/grafana/loki/v3/pkg/logline/verification"
)

// Two-layer logline index middleware:
//
// 1. Prefetch MW (above SplitByInterval): parses query, kicks off async
//    logline index lookup, stores results + ingester cutoff in context.
//
// 2. Filter MW (below the split, cache, and shard middlewares): for each
//    split and shard sub-request, range or instant, skips it when no hint
//    overlaps its read window or attaches the clipped hint ranges to one
//    downstream request. Queriers consume those ranges.
//
// SplitByInterval handles direction ordering, LIMIT early-exit, and
// interval-level caching. Filter does not change request bounds.
//
//	Prefetch MW → [Loki: limits → query size limiter → SplitByInterval → cache → shard → ...] → Filter MW → queriers
//
// For a log query, the query size limiter reads this lookup when the unfiltered
// byte estimate exceeds max_query_bytes_read. It counts chunks the hints overlap,
// and the whole read window of a sub-request the filter scans without hints.

// LoglineIndexHeader enables logline index narrowing for a query.
// Accepted values:
//   - "dry_run" — opt in to logline dry-run verification
//   - "live" — override dry-run config and perform live query acceleration.
//     This value also skips the min-query-bytes size gate. Live mode from
//     the tenant limit or the logline.query settings does not.
//   - "off" — force-disable logline handling for this request
const LoglineIndexHeader = "X-Logline-Index"

// LoglineIndexHeaderValue is the string enum for X-Logline-Index values.
type LoglineIndexHeaderValue string

const (
	// LoglineIndexDryRun enables dry-run verification for a single request.
	LoglineIndexDryRun LoglineIndexHeaderValue = "dry_run"
	// LoglineIndexLive enables live query acceleration for a single request
	// and skips the min-query-bytes size gate.
	LoglineIndexLive LoglineIndexHeaderValue = "live"
	// LoglineIndexOff force-disables logline handling for a single request,
	// overriding all other config and tenant settings.
	LoglineIndexOff LoglineIndexHeaderValue = "off"
)

const LoglineSkipCacheHeader = "X-Logline-Skip-Cache"

// Grafana's Loki datasource sends the query group headers with every split of
// a query it splits by time. QueryGroupIDHeader is Grafana's id for the group.
// The from and to headers are the group's range in Unix milliseconds.
const (
	QueryGroupIDHeader   = "X-Query-Group-Id"
	QueryGroupFromHeader = "X-Loki-Query-Group-From"
	QueryGroupToHeader   = "X-Loki-Query-Group-To"
)

type hintPrefetchKeyType struct{}

// hintPrefetchResult holds pre-computed logline index lookup results, shared
// between the prefetch and filter middleware layers via context.
type hintPrefetchResult struct {
	ranges         []hintprovider.HintTimeRange // normalized: grouped by document shard, sorted by start
	err            error
	stats          *hintprovider.QueryStats
	queryBytes     uint64
	queryStart     time.Time     // read window start
	queryEnd       time.Time     // read window end
	ingesterCutoff time.Time     // data after this is in ingester window only
	minDate        time.Time     // data before this has no index coverage; zero if unknown
	lookupDuration time.Duration // wall time of the lookup, set before done is closed
	done           chan struct{} // closed when lookup completes
	wait           waitTracker   // time sub-requests spent waiting for done
	// maxRangesPerRequest is the most ranges attached to one sub-request
	// (Config.MaxHintRangesPerRequest). 0 is no cap.
	maxRangesPerRequest int
}

// waitForLookup blocks until the lookup is done, ctx ends or timeout passes,
// and reports whether the timeout passed.
func (r *hintPrefetchResult) waitForLookup(ctx context.Context, timeout time.Duration) (timedOut bool, err error) {
	select {
	case <-r.done:
		return false, nil
	default:
	}

	r.wait.begin(time.Now())
	defer func() { r.wait.end(time.Now()) }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-r.done:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		return true, nil
	}
}

// waitTracker measures the wall time during which at least one sub-request
// waits for the hint lookup. Sub-requests wait in parallel and in waves, so
// this is the union of their wait intervals, not the sum.
type waitTracker struct {
	mu      sync.Mutex
	waiters int
	start   time.Time
	total   time.Duration
}

func (w *waitTracker) begin(now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.waiters == 0 {
		w.start = now
	}
	w.waiters++
}

func (w *waitTracker) end(now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.waiters--
	if w.waiters == 0 {
		w.total += now.Sub(w.start)
	}
}

// duration returns the wait time so far, including a wait still in progress.
func (w *waitTracker) duration(now time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.waiters > 0 {
		return w.total + now.Sub(w.start)
	}
	return w.total
}

type dryRunLookupResult struct {
	ranges   []hintprovider.HintTimeRange
	err      error
	stats    *hintprovider.QueryStats
	duration time.Duration
	done     chan struct{}
}

// Values of the logline hintStatus statistic.
const (
	hintStatusOK             = "ok"
	hintStatusUnsupported    = "unsupported"
	hintStatusError          = "error"
	hintStatusCanceled       = "canceled"
	hintStatusIncomplete     = "incomplete"
	hintStatusIngesterWindow = "ingester_window"
)

// status reports how the lookup ended. It must be called after the query
// pipeline returns, so a lookup still running is reported as incomplete.
func (r *hintPrefetchResult) status() string {
	select {
	case <-r.done:
	default:
		return hintStatusIncomplete
	}
	switch {
	case r.err == nil && !r.ingesterCutoff.After(r.queryStart):
		return hintStatusIngesterWindow
	case r.err == nil:
		return hintStatusOK
	case errors.Is(r.err, hintprovider.ErrUnsupported):
		return hintStatusUnsupported
	case isCancel(r.err):
		return hintStatusCanceled
	default:
		return hintStatusError
	}
}

// Values of the logline outcome statistic, which tells whether the index
// skipped data or why it didn't.
const (
	outcomeDataSkipped          = "data_skipped"
	outcomeTinyDataSkipped      = "tiny_data_skipped"
	outcomeSkipRatioUnavailable = "skip_ratio_unavailable"
	outcomeTimeRangeNotIndexed  = "time_range_not_indexed"
	outcomeRecentDataOnly       = "recent_data_only"
	outcomeUnsupportedQuery     = "unsupported_query"
	outcomeQueryTooSmall        = "query_too_small"
	outcomeSizeEstimateFailed   = "size_estimate_failed"
	outcomeLookupFailed         = "lookup_failed"
	outcomeLookupTimeout        = "lookup_timeout"
	outcomeAnsweredBeforeLookup = "answered_before_lookup"
	outcomeCanceled             = "canceled"
)

// tinyDataSkippedRatio is the chunk filter ratio below which the index is
// reported as having skipped too little data to help.
const tinyDataSkippedRatio = 0.25

// loglineOutcome derives the outcome of a query that went through the hint
// lookup from its final logline statistics. lookupTimedOut reports whether a
// sub-request stopped waiting for the lookup.
func loglineOutcome(l *logqlstats.Logline, lookupTimedOut bool) string {
	switch l.HintStatus {
	case hintStatusUnsupported:
		return outcomeUnsupportedQuery
	case hintStatusError:
		return outcomeLookupFailed
	case hintStatusIncomplete:
		if !lookupTimedOut {
			return outcomeAnsweredBeforeLookup
		}
		return outcomeLookupTimeout
	case hintStatusCanceled:
		return outcomeCanceled
	case hintStatusIngesterWindow:
		return outcomeRecentDataOnly
	}
	switch {
	case l.PlannedChunks <= 0:
		return outcomeSkipRatioUnavailable
	case l.SkippedRequests+l.NarrowedRequests == 0:
		return outcomeTimeRangeNotIndexed
	case l.ChunkFilterRatio < tinyDataSkippedRatio:
		return outcomeTinyDataSkipped
	default:
		return outcomeDataSkipped
	}
}

// attachLoglineStats sets the lookup-level logline statistics and the outcome
// on the final log or metric response. The stats collector aliases the response's
// statistics, so these values reach the frontend metrics.go line.
func attachLoglineStats(resp queryrangebase.Response, result *hintPrefetchResult) {
	stats := lokiResponseStats(resp)
	if stats == nil || result == nil {
		return
	}
	l := stats.LoglineStats()
	l.HintStatus = result.status()
	l.HintWaitTime = result.wait.duration(time.Now()).Nanoseconds()
	if l.HintStatus != hintStatusIncomplete {
		l.HintLookupTime = result.lookupDuration.Nanoseconds()
		l.HintRanges = int64(len(result.ranges))
		l.HintRangesDuration = indexedHintDuration(result.ranges, result.queryStart, result.queryEnd).Nanoseconds()
		if result.stats != nil {
			snap := result.stats.Snapshot()
			l.ObjectRequests = snap.ObjectStorageRequests
			l.IOBytes = snap.TotalIOBytes
			l.IOWait = snap.TotalIOWait.Nanoseconds()
		}
	}
	setLoglineChunkStats(stats)
	l.Outcome = loglineOutcome(l, result.stats.Snapshot().PrefetchTimeouts > 0)
}

// lokiResponseStats returns the statistics of a log, metric, quantile sketch,
// or count-min sketch response.
func lokiResponseStats(resp queryrangebase.Response) *logqlstats.Result {
	switch r := resp.(type) {
	case *queryrange.LokiResponse:
		return &r.Statistics
	case *queryrange.LokiPromResponse:
		return &r.Statistics
	case *queryrange.QuantileSketchResponse:
		return &r.Statistics
	case *queryrange.CountMinSketchResponse:
		return &r.Statistics
	default:
		return nil
	}
}

// setLoglineChunkStats copies the shard planning chunk counts and their ratio
// into the logline statistics.
func setLoglineChunkStats(s *logqlstats.Result) {
	l := s.LoglineStats()
	l.PlannedChunks = s.Index.ShardPlannedChunks
	l.ScannedChunks = s.Index.ShardPlannedChunksScanned
	l.ChunkFilterRatio, _ = s.Index.ChunkFilterRatio()
}

// indexedHintDuration sums the hint ranges clipped to [start, end], leaving out
// the pre-min-date passthrough range, which has no index coverage.
func indexedHintDuration(ranges []hintprovider.HintTimeRange, start, end time.Time) time.Duration {
	indexed := make([]hintprovider.HintTimeRange, 0, len(ranges))
	for _, r := range ranges {
		if !r.IsPassthrough() {
			indexed = append(indexed, r)
		}
	}
	return hintCoverageDuration(indexed, start, end)
}

func appendHintStats(logValues []any, stats *hintprovider.QueryStats) []any {
	if stats == nil {
		return logValues
	}
	snap := stats.Snapshot()
	return append(logValues,
		"object_requests", snap.ObjectStorageRequests,
		"header_reads", snap.HeaderReads,
		"metadata_reads", snap.MetadataReads,
		"term_dict_reads", snap.TermDictReads,
		"bitmap_reads", snap.BitmapReads,
		"header_cache_misses", snap.HeaderCacheMisses,
		"metadata_cache_misses", snap.MetadataCacheMisses,
		"io_wait", snap.TotalIOWait,
		"io_bytes", snap.TotalIOBytes,
		"peak_concurrency", snap.PeakConcurrency,
		"effective_concurrency", snap.EffectiveConcurrency,
		"index_queries_total", snap.IndexQueriesTotal,
		"index_queries_term_miss", snap.IndexQueriesTermMiss,
		"index_queries_empty_and", snap.IndexQueriesEmptyAnd,
		"index_queries_positive", snap.IndexQueriesPositive,
		"term_batches_processed_total", snap.TotalTermBatchesProcessed,
		"hint_cache_result", snap.HintCacheResult,
		"hint_cache_days_fetched", snap.HintCacheDaysFetched,
		"hint_cache_days_hit", snap.HintCacheDaysHit,
	)
}

func withHintPrefetch(ctx context.Context, r *hintPrefetchResult) context.Context {
	return context.WithValue(ctx, hintPrefetchKeyType{}, r)
}

func hintPrefetchFromContext(ctx context.Context) *hintPrefetchResult {
	v, _ := ctx.Value(hintPrefetchKeyType{}).(*hintPrefetchResult)
	return v
}

func intervalDuration(start, end time.Time) time.Duration {
	if !end.After(start) {
		return 0
	}
	return end.Sub(start)
}

// NewLoglinePrefetchMiddleware starts an async logline index lookup before
// SplitByInterval generates intervals.
func NewLoglinePrefetchMiddleware(
	inner *hintprovider.LoglineHintProvider,
	hintCache cache.Cache,
	cfg Config,
	limits logline_query_limits.Limits,
	metrics *Metrics,
	logger log.Logger,
	reg prometheus.Registerer,
) queryrangebase.Middleware {
	return queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
		hp := hintprovider.QueryHintProvider(&frontendHintAdapter{inner: inner, next: next})
		hp = hintprovider.NewCachingHintProvider(hp, hintCache, reg)
		return newLoglinePrefetchHandler(next, hp, cfg, limits, metrics, logger)
	})
}

func newLoglinePrefetchHandler(
	next queryrangebase.Handler,
	hp hintprovider.QueryHintProvider,
	cfg Config,
	limits logline_query_limits.Limits,
	metrics *Metrics,
	logger log.Logger,
) queryrangebase.Handler {
	if logger == nil {
		logger = log.NewNopLogger()
	}
	return &loglinePrefetchHandler{
		next:                    next,
		hintProvider:            hp,
		defaultMode:             modeFromDryRun(cfg.DryRun),
		requireOptInHeader:      cfg.RequireOptInHeader,
		ngramLength:             cfg.NgramLength,
		maxConjunctions:         cfg.MaxConjunctions,
		hintTimeout:             cfg.HintTimeout,
		queryIngestersWithin:    cfg.QueryIngestersWithin,
		limits:                  limits,
		metrics:                 metrics,
		logger:                  logger,
		alignQueriesWithStep:    cfg.AlignQueriesWithStep,
		maxHintRangesPerRequest: cfg.MaxHintRangesPerRequest,
	}
}

type loglinePrefetchHandler struct {
	next                    queryrangebase.Handler
	hintProvider            hintprovider.QueryHintProvider
	defaultMode             Mode
	requireOptInHeader      bool
	ngramLength             int
	maxConjunctions         int
	hintTimeout             time.Duration
	dryRunInflight          atomic.Int32
	queryIngestersWithin    time.Duration
	limits                  logline_query_limits.Limits
	metrics                 *Metrics
	logger                  log.Logger
	alignQueriesWithStep    bool
	maxHintRangesPerRequest int
}

// Mode controls how logline filtering behaves for a tenant.
type Mode int

const (
	ModeUnset Mode = iota
	ModeOff
	ModeDryRun
	ModeLive
)

// modeFromLimit maps the limits_config value to a Mode. Loki validates the
// value when it loads the limits, so anything else is treated as unset.
func modeFromLimit(s string) Mode {
	switch s {
	case "off":
		return ModeOff
	case "dry_run":
		return ModeDryRun
	case "live":
		return ModeLive
	default:
		return ModeUnset
	}
}

func modeFromDryRun(dryRun bool) Mode {
	if dryRun {
		return ModeDryRun
	}
	return ModeLive
}

func resolveMode(header string, tenantMode, defaultMode Mode, requireOptInHeader bool) (Mode, bool) {
	switch LoglineIndexHeaderValue(header) {
	case LoglineIndexOff:
		return ModeOff, true
	case LoglineIndexLive:
		return ModeLive, false
	case LoglineIndexDryRun:
		return ModeDryRun, false
	}

	mode := defaultMode
	if tenantMode != ModeUnset {
		mode = tenantMode
	}

	if mode == ModeOff {
		return ModeOff, true
	}

	if tenantMode == ModeUnset && requireOptInHeader {
		return mode, true
	}

	return mode, false
}

func (h *loglinePrefetchHandler) getQueryBytes(ctx context.Context, expr syntax.Expr, readStart, readEnd time.Time) (uint64, error) {
	matcherGroups, err := syntax.MatcherGroups(expr)
	if err != nil {
		return 0, err
	}
	// If there are zero matcher groups, query index stats for everything.
	if len(matcherGroups) == 0 {
		matcherGroups = append(matcherGroups, syntax.MatcherRange{})
	}

	ctx = queryrange.WithInternalRequest(ctx)

	var totalBytes uint64
	for _, group := range matcherGroups {
		resp, err := h.next.Do(ctx, &logproto.IndexStatsRequest{
			From:     model.Time(readStart.UnixMilli()),
			Through:  model.Time(readEnd.UnixMilli()),
			Matchers: syntax.MatchersString(group.Matchers),
		})
		if err != nil {
			return 0, err
		}

		casted, ok := resp.(*queryrange.IndexStatsResponse)
		if !ok {
			return 0, fmt.Errorf("expected *queryrange.IndexStatsResponse while querying index, got %T", resp)
		}

		if casted.Response != nil {
			totalBytes += casted.Response.Bytes
		}
	}

	return totalBytes, nil
}

// firstStepWindowEnd returns the end of the oldest step's lookback, given the
// start of the read window.
// A supported metric query has one log selector, so it has one matcher group.
// A log selector has a zero interval, so its first window ends at readStart.
func firstStepWindowEnd(expr syntax.Expr, readStart time.Time) time.Time {
	if groups, err := syntax.MatcherGroups(expr); err == nil && len(groups) == 1 {
		return readStart.Add(groups[0].Interval)
	}
	return readStart
}

// dryRunScoresNoStep reports whether the first step's window ends after the
// ingester cutoff. Every later window does too, so the dry-run report would
// skip them all.
func dryRunScoresNoStep(cutoff, firstWindowEnd time.Time) bool {
	return !cutoff.IsZero() && cutoff.Before(firstWindowEnd)
}

// ingesterWindowStart returns the oldest time queriers read from ingesters, or
// the zero time when QueryIngestersWithin is unset.
func (h *loglinePrefetchHandler) ingesterWindowStart(now time.Time) time.Time {
	if h.queryIngestersWithin <= 0 {
		return time.Time{}
	}
	return now.Add(-h.queryIngestersWithin).UTC()
}

// dryRunMetricReport treats a positive sample as covered when any hint overlaps its lookback.
// The hint may not be the line that produced the sample. TotalEntries counts the positive
// steps whose lookback ended at or before the ingester cutoff. A miss records that whole lookback.
func dryRunMetricReport(expr syntax.Expr, promResp *queryrange.LokiPromResponse, hints []hintprovider.HintTimeRange, eligibleEnd time.Time) verification.Report {
	report := verification.Report{HintRanges: len(hints)}
	// For now, we don't check absent_over_time for correctness
	if isAbsentOverTimeAgg(expr) || promResp == nil || promResp.Response == nil {
		return report
	}
	group := metricMatcherGroup(expr)
	for _, stream := range promResp.Response.Data.Result {
		for _, sample := range stream.Samples {
			if sample.Value <= 0 {
				continue
			}
			step := time.UnixMilli(sample.TimestampMs)
			winStart, winEnd := group.Widen(step, step)
			if !eligibleEnd.IsZero() && winEnd.After(eligibleEnd) {
				continue
			}
			report.TotalEntries++
			if !rangesOverlap(hints, winStart, winEnd) {
				report.FalseNegativeRanges = append(report.FalseNegativeRanges, hintprovider.HintTimeRange{
					Start: winStart,
					End:   winEnd,
				})
				continue
			}
			report.CoveredEntries++
		}
	}
	report.FalseNegatives = report.TotalEntries - report.CoveredEntries
	return report
}

// metricMatcherGroup returns the single matcher group for a supported metric query.
func metricMatcherGroup(expr syntax.Expr) syntax.MatcherRange {
	groups, err := syntax.MatcherGroups(expr)
	if err != nil || len(groups) != 1 {
		return syntax.MatcherRange{}
	}
	return groups[0]
}

func isAbsentOverTimeAgg(expr syntax.Expr) bool {
	switch e := expr.(type) {
	case *syntax.VectorAggregationExpr:
		return isAbsentOverTimeAgg(e.Left)
	case *syntax.RangeAggregationExpr:
		return e.Operation == syntax.OpRangeTypeAbsent
	default:
		return false
	}
}

func verifyDryRunHints(hintRanges []hintprovider.HintTimeRange, resp *queryrange.LokiResponse, eligibleEnd time.Time) verification.Report {
	if resp == nil {
		return verification.Report{HintRanges: len(hintRanges)}
	}
	var timestamps []time.Time
	for _, stream := range resp.Data.Result {
		for _, entry := range stream.Entries {
			if !eligibleEnd.IsZero() && entry.Timestamp.After(eligibleEnd) {
				continue
			}
			timestamps = append(timestamps, entry.Timestamp)
		}
	}
	return verification.VerifyEntries(hintRanges, timestamps)
}

type dryRunHintSummary struct {
	hintTotalSeconds   string
	earliestHintTime   string
	latestHintTime     string
	initialSkipSeconds string
	rangesChecksum     string
}

func summarizeDryRunHints(
	hintRanges []hintprovider.HintTimeRange,
	queryStart, queryEnd, eligibleEnd time.Time,
	direction logproto.Direction,
) dryRunHintSummary {
	start := queryStart.UTC()
	end := queryEnd.UTC()
	if end.Before(start) {
		end = start
	}

	if eligibleEnd.IsZero() {
		eligibleEnd = end
	}
	verifyEnd := eligibleEnd.UTC()
	if verifyEnd.Before(start) {
		verifyEnd = start
	}

	hasPassthrough := false
	for _, r := range hintRanges {
		if r.IsPassthrough() {
			hasPassthrough = true
			break
		}
	}
	if hasPassthrough {
		total := roundTo1Decimal(intervalDuration(start, end).Seconds())
		return dryRunHintSummary{
			hintTotalSeconds:   fmt.Sprintf("%.1f", total),
			earliestHintTime:   start.Format(time.RFC3339Nano),
			latestHintTime:     end.Format(time.RFC3339Nano),
			initialSkipSeconds: "0.0",
			rangesChecksum:     "0",
		}
	}

	hasher := xxh3.New()
	var (
		earliest   time.Time
		latest     time.Time
		total      float64
		hasClipped bool
	)
	for _, r := range hintRanges {
		rangeStart := r.Start.UTC()
		rangeEnd := r.End.UTC()
		if rangeEnd.Before(rangeStart) {
			rangeEnd = rangeStart
		}
		fmt.Fprintf(hasher, "%d,%d;", rangeStart.UnixNano(), rangeEnd.UnixNano())

		clippedStart := maxTime(rangeStart, start)
		clippedEnd := minTime(rangeEnd, verifyEnd)
		if clippedEnd.Before(clippedStart) {
			continue
		}
		total += clippedEnd.Sub(clippedStart).Seconds()
		if !hasClipped || clippedStart.Before(earliest) {
			earliest = clippedStart
		}
		if !hasClipped || clippedEnd.After(latest) {
			latest = clippedEnd
		}
		hasClipped = true
	}

	totalRounded := roundTo1Decimal(total)
	initialSkip := 0.0
	earliestStr := ""
	latestStr := ""
	if hasClipped {
		earliestStr = earliest.Format(time.RFC3339Nano)
		latestStr = latest.Format(time.RFC3339Nano)
		switch direction {
		case logproto.BACKWARD:
			initialSkip = intervalDuration(latest, end).Seconds()
		default:
			initialSkip = intervalDuration(start, earliest).Seconds()
		}
		initialSkip = roundTo1Decimal(initialSkip)
	}

	return dryRunHintSummary{
		hintTotalSeconds:   fmt.Sprintf("%.1f", totalRounded),
		earliestHintTime:   earliestStr,
		latestHintTime:     latestStr,
		initialSkipSeconds: fmt.Sprintf("%.1f", initialSkip),
		rangesChecksum:     fmt.Sprintf("%016x", hasher.Sum64()),
	}
}

func roundTo1Decimal(v float64) float64 {
	return math.Round(v*10) / 10
}

func (h *loglinePrefetchHandler) doDryRun(
	ctx context.Context,
	req queryrangebase.Request,
	direction logproto.Direction,
	expr syntax.Expr,
	qb querybounds.QueryBounds,
	firstWindowEnd, cutoff time.Time,
	queryBytes uint64,
) (queryrangebase.Response, error) {
	logger := util_log.WithContext(ctx, h.logger)
	if dryRunScoresNoStep(cutoff, firstWindowEnd) {
		return h.next.Do(ctx, req)
	}
	readStart, readEnd := qb.ReadStart, qb.ReadEnd
	eligibleEnd := readEnd
	if !cutoff.IsZero() && cutoff.Before(readEnd) {
		eligibleEnd = cutoff
	}

	if !h.dryRunInflight.CompareAndSwap(0, 1) {
		if h.metrics != nil && h.metrics.dryRunSkippedInflight != nil {
			h.metrics.dryRunSkippedInflight.Inc()
		}
		level.Warn(logger).Log(
			"msg", "logline dry-run hint lookup skipped due to inflight limit",
			"query_hash", util.HashedQuery(req.GetQuery()),
			"limit", 1,
		)
		return h.next.Do(ctx, req)
	}
	defer h.dryRunInflight.Store(0)

	if h.metrics != nil && h.metrics.dryRunTotal != nil {
		h.metrics.dryRunTotal.Inc()
	}

	prefetchCtx, cancelPrefetch := context.WithTimeout(ctx, h.hintTimeout)
	defer cancelPrefetch()
	tenant, _ := user.ExtractOrgID(ctx)

	lookup := &dryRunLookupResult{
		stats: hintprovider.NewQueryStats(),
		done:  make(chan struct{}),
	}

	go func() {
		defer close(lookup.done)
		start := time.Now()
		hints, stats, hintErr := h.hintProvider.ProvideHints(
			prefetchCtx,
			tenant,
			expr,
			model.TimeFromUnixNano(readStart.UnixNano()),
			model.TimeFromUnixNano(eligibleEnd.UnixNano()),
		)
		lookup.duration = time.Since(start)
		if h.metrics != nil && h.metrics.hintProviderDuration != nil {
			h.metrics.hintProviderDuration.Observe(lookup.duration.Seconds())
		}
		if lookup.stats != nil {
			lookup.stats.SetWallTime(lookup.duration)
		}
		if stats != nil {
			if lookup.stats == nil {
				lookup.stats = hintprovider.NewQueryStats()
			}
			lookup.stats.Merge(stats)
		}
		if hintErr != nil {
			lookup.err = hintErr
			return
		}
		if hints != nil {
			// Dry-run verifies and summarizes hints by time alone.
			lookup.ranges = hintprovider.TimeUnion(hints.TimeRanges)
			if h.metrics != nil && h.metrics.hintRangesReturned != nil {
				h.metrics.hintRangesReturned.Observe(float64(len(lookup.ranges)))
			}
		}
	}()

	queryStart := time.Now()
	resp, queryErr := h.next.Do(ctx, req)
	queryDuration := time.Since(queryStart)
	queryTimeout := ctx.Err() != nil

	// Bind common fields once so every branch inherits them.
	logger = log.With(logger,
		"query_hash", util.HashedQuery(req.GetQuery()),
		"query_timeout", queryTimeout,
		"query_start", qb.RequestedStart.Format(time.RFC3339Nano),
		"query_end", qb.RequestedEnd.Format(time.RFC3339Nano),
		"query_duration", queryDuration,
		"query_bytes", queryBytes,
	)

	hintsDone := false
	select {
	case <-lookup.done:
		hintsDone = true
	default:
		cancelPrefetch()
	}

	if !hintsDone {
		if h.metrics != nil && h.metrics.dryRunIncomplete != nil {
			h.metrics.dryRunIncomplete.Inc()
		}
		level.Error(logger).Log("msg", "logline dry-run hint lookup incomplete")
		return resp, queryErr
	}

	// Hint lookup goroutine finished — but it may have been cancelled by
	// the parent context (client timeout). Treat context errors on the hint
	// lookup as incomplete when the query itself timed out.
	if lookup.err != nil {
		if queryTimeout && isCancel(lookup.err) {
			if h.metrics != nil && h.metrics.dryRunIncomplete != nil {
				h.metrics.dryRunIncomplete.Inc()
			}
			level.Info(logger).Log("msg", "logline dry-run hint lookup incomplete")
			return resp, queryErr
		}
		level.Error(logger).Log("msg", "logline dry-run hint lookup failed", "err", lookup.err)
		return resp, queryErr
	}

	hintSummary := summarizeDryRunHints(lookup.ranges, readStart, readEnd, eligibleEnd, direction)
	queryType, _ := logql.QueryType(expr)

	// Hint lookup succeeded. If the query timed out we can still report
	// the hint data — mark correct=true since the hints themselves were
	// valid but we had no (complete) result set to verify against.
	if queryTimeout {
		if h.metrics != nil && h.metrics.dryRunVerified != nil {
			h.metrics.dryRunVerified.WithLabelValues("correct").Inc()
		}
		logValues := []any{
			"msg", "logline dry-run verification",
			"query_type", queryType,
			"eligible_end", eligibleEnd.Format(time.RFC3339Nano),
			"hint_duration", lookup.duration,
			"hint_ranges", len(lookup.ranges),
			"hint_ranges_detail", hintprovider.FormatHintRanges(lookup.ranges),
			"hint_total_seconds", hintSummary.hintTotalSeconds,
			"earliest_hint_time", hintSummary.earliestHintTime,
			"latest_hint_time", hintSummary.latestHintTime,
			"initial_skip_seconds", hintSummary.initialSkipSeconds,
			"hint_ranges_checksum", hintSummary.rangesChecksum,
			"correct", true,
		}
		logValues = appendHintStats(logValues, lookup.stats)
		level.Info(logger).Log(logValues...)
		return resp, queryErr
	}

	if queryErr != nil {
		level.Warn(logger).Log("msg", "logline dry-run verification skipped due query error", "err", queryErr)
		return resp, queryErr
	}

	var vr verification.Report
	switch r := resp.(type) {
	case *queryrange.LokiPromResponse:
		vr = dryRunMetricReport(expr, r, lookup.ranges, eligibleEnd)
	case *queryrange.LokiResponse:
		vr = verifyDryRunHints(lookup.ranges, r, eligibleEnd)
	default:
		level.Warn(logger).Log(
			"msg", "logline dry-run verification skipped due non-Loki response",
			"response_type", fmt.Sprintf("%T", resp),
		)
		return resp, queryErr
	}
	correct := vr.Correct()
	label := "correct"
	if !correct {
		label = "false_negative"
	}
	if h.metrics != nil && h.metrics.dryRunVerified != nil {
		h.metrics.dryRunVerified.WithLabelValues(label).Inc()
	}

	logValues := []any{
		"msg", "logline dry-run verification",
		"query_type", queryType,
		"eligible_end", eligibleEnd.Format(time.RFC3339Nano),
		"hint_duration", lookup.duration,
		"hint_ranges", len(lookup.ranges),
		"hint_ranges_detail", hintprovider.FormatHintRanges(lookup.ranges),
		"hint_total_seconds", hintSummary.hintTotalSeconds,
		"earliest_hint_time", hintSummary.earliestHintTime,
		"latest_hint_time", hintSummary.latestHintTime,
		"initial_skip_seconds", hintSummary.initialSkipSeconds,
		"hint_ranges_checksum", hintSummary.rangesChecksum,
		"total_entries", vr.TotalEntries,
		"covered_entries", vr.CoveredEntries,
		"false_negatives", vr.FalseNegatives,
		"correct", correct,
	}
	if len(vr.FalseNegativeRanges) > 0 {
		logValues = append(logValues,
			"false_negative_ranges", hintprovider.FormatHintRanges(vr.FalseNegativeRanges),
		)
	}
	logValues = appendHintStats(logValues, lookup.stats)
	level.Info(logger).Log(logValues...)

	return resp, queryErr
}

// queryGroup is the read window of a query that Grafana splits by time.
type queryGroup struct {
	readStart, readEnd time.Time
	// indexedEnd is where the first split's lookup of the group ends. The day
	// of the group's ingester cutoff is still being indexed, so only the split
	// that reads it looks it up. The cutoff is taken at the group's end, or at
	// now when that is earlier.
	indexedEnd time.Time
	// estimated is set on the splits after the first, which carry the
	// estimate that the first split returned.
	estimated      bool
	estimatedBytes uint64
}

// queryGroup returns the query group of a live request from a tenant with
// group planning on, or nil when the request has no valid group headers.
func (h *loglinePrefetchHandler) queryGroup(ctx context.Context, logger log.Logger, tenant string, mode Mode, req queryrangebase.Request, expr syntax.Expr, qt querybounds.QueryType) *queryGroup {
	if mode != ModeLive || !h.limits.LoglineQueryGroupPlanning(tenant) || httpreq.ExtractHeader(ctx, QueryGroupIDHeader) == "" {
		return nil
	}
	fromHeader, toHeader := httpreq.ExtractHeader(ctx, QueryGroupFromHeader), httpreq.ExtractHeader(ctx, QueryGroupToHeader)
	if fromHeader == "" && toHeader == "" {
		// Datasource versions without query groups send only the group ID.
		return nil
	}
	from, fromErr := strconv.ParseInt(fromHeader, 10, 64)
	to, toErr := strconv.ParseInt(toHeader, 10, 64)
	if fromErr != nil || toErr != nil || from >= to || req.GetStart().Before(time.UnixMilli(from)) || req.GetEnd().After(time.UnixMilli(to)) {
		level.Warn(logger).Log("msg", "ignoring invalid query group headers", "from", fromHeader, "to", toHeader)
		return nil
	}
	qb := querybounds.GetQueryBounds(time.UnixMilli(from), time.UnixMilli(to), req.GetStep(), expr, qt, h.alignQueriesWithStep)
	group := &queryGroup{
		readStart:  qb.ReadStart,
		readEnd:    qb.ReadEnd,
		indexedEnd: minTime(qb.ReadEnd, time.Now()).Add(-h.queryIngestersWithin).Truncate(24 * time.Hour).Add(-time.Millisecond),
	}
	if v := httpreq.ExtractHeader(ctx, httpreq.LokiQueryGroupEstimatedBytesHeader); v != "" {
		bytes, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			level.Warn(logger).Log("msg", "ignoring invalid query group headers", "estimated_bytes", v)
			return nil
		}
		group.estimated, group.estimatedBytes = true, bytes
	}
	return group
}

// gateBytes returns the index-stats bytes that the size gate compares. The
// splits of a query group gate on the whole group: the first split estimates
// it, and the later ones reuse the estimate that it returned.
func (h *loglinePrefetchHandler) gateBytes(ctx context.Context, expr syntax.Expr, group *queryGroup, readStart, readEnd time.Time, threshold uint64) (uint64, error) {
	switch {
	case group == nil:
		return h.getQueryBytes(ctx, expr, readStart, readEnd)
	case group.estimated:
		// The estimate stands in for the group's index-stats call, so the
		// query's stats report it the way they report that call.
		recordEstimatedBytes(ctx, expr, group.readStart, group.readEnd, group.estimatedBytes)
		return group.estimatedBytes, nil
	default:
		// The index-stats path rejects ranges longer than the smallest
		// max_query_length of the query's tenants, which a group of shorter
		// splits can exceed, so the group is estimated in pieces. They stop at
		// the threshold, since more bytes can't change the gate's decision,
		// and the estimate prorates their bytes over the rest of the group.
		tenantIDs, err := tenant.TenantIDs(ctx)
		if err != nil {
			return 0, err
		}
		pieceLen := validation.SmallestPositiveNonZeroDurationPerTenant(tenantIDs, func(id string) time.Duration {
			return h.limits.MaxQueryLength(ctx, id)
		})
		if pieceLen <= 0 {
			pieceLen = group.readEnd.Sub(group.readStart)
		}
		var total uint64
		from := group.readStart
		for ; from.Before(group.readEnd) && total < threshold; from = from.Add(pieceLen) {
			bytes, err := h.getQueryBytes(ctx, expr, from, minTime(from.Add(pieceLen), group.readEnd))
			if err != nil {
				return 0, err
			}
			total += bytes
		}
		if from.Before(group.readEnd) {
			rest := uint64(float64(total) * float64(group.readEnd.Sub(from)) / float64(from.Sub(group.readStart)))
			recordEstimatedBytes(ctx, expr, from, group.readEnd, rest)
			total += rest
		}
		return total, nil
	}
}

// recordEstimatedBytes reports bytes estimated without an index-stats call the
// way the query's stats report that call. They can't be split between the
// matcher groups of a query that has several, so those go unreported.
func recordEstimatedBytes(ctx context.Context, expr syntax.Expr, from, through time.Time, bytes uint64) {
	if groups, err := syntax.MatcherGroups(expr); err == nil && len(groups) == 1 {
		queryrange.RecordEstimatedQueryBytes(ctx, &logproto.IndexStatsRequest{
			From:     model.Time(from.UnixMilli()),
			Through:  model.Time(through.UnixMilli()),
			Matchers: syntax.MatchersString(groups[0].Matchers),
		}, bytes)
	}
}

func (h *loglinePrefetchHandler) Do(ctx context.Context, req queryrangebase.Request) (resp queryrangebase.Response, err error) {
	switch req.(type) {
	case *queryrange.LokiRequest, *queryrange.LokiInstantRequest, *queryrange.DetectedFieldsRequest:
	default:
		return h.next.Do(ctx, req)
	}
	logger := util_log.WithContext(ctx, h.logger)
	if httpreq.ExtractHeader(ctx, LoglineSkipCacheHeader) != "" {
		ctx = hintprovider.WithSkipCache(ctx)
		level.Debug(logger).Log("msg", "hint cache skipped by request header", "header", LoglineSkipCacheHeader)
	}

	header := httpreq.ExtractHeader(ctx, LoglineIndexHeader)
	tenant, _ := user.ExtractOrgID(ctx)
	// A multi-tenant request (a|b) has no entry of its own in the runtime
	// overrides, so it gets the limits_config defaults.
	tenantMode := modeFromLimit(h.limits.LoglineQueryMode(tenant))
	minQueryBytes := h.limits.LoglineQueryMinQueryBytesForIndex(tenant)
	mode, passthrough := resolveMode(header, tenantMode, h.defaultMode, h.requireOptInHeader)
	if passthrough {
		return h.next.Do(ctx, req)
	}
	// Dry-run verifies hints against the log lines or samples in the response.
	// A detected fields response has neither, so the lookup would be wasted.
	if _, ok := req.(*queryrange.DetectedFieldsRequest); ok && mode != ModeLive {
		return h.next.Do(ctx, req)
	}

	expr, err := syntax.ParseExpr(req.GetQuery())
	if err != nil {
		return h.next.Do(ctx, req)
	}

	if _, isMetric := expr.(syntax.SampleExpr); isMetric {
		if len(hintprovider.SupportedMetricQuery(expr, h.ngramLength, h.maxConjunctions)) == 0 {
			return h.next.Do(ctx, req)
		}
		if mode == ModeLive {
			// The detected fields handler rejects a metric query, so no
			// sub-request can use the hints. A lookup would only add an
			// index-stats call and a canceled lookup to a failed request.
			if _, isDetectedFields := req.(*queryrange.DetectedFieldsRequest); isDetectedFields {
				return h.next.Do(ctx, req)
			}
		}
	} else if _, isInstant := req.(*queryrange.LokiInstantRequest); isInstant {
		// A log selector on the instant endpoint is rejected by the querier.
		// Return it here so this path does not look up hints for that request.
		return h.next.Do(ctx, req)
	}

	// Shared eligibility: supported query shape.
	// When ngramLength is not configured (<=0), skip the early check and let
	// ProvideHints handle support detection internally.
	if h.ngramLength > 0 && len(hintprovider.SupportedQuery(expr, h.ngramLength, h.maxConjunctions)) == 0 {
		return h.nextWithOutcome(ctx, req, mode, outcomeUnsupportedQuery)
	}

	qt := querybounds.GetQueryType(req, expr)
	qb := querybounds.GetQueryBounds(req.GetStart(), req.GetEnd(), req.GetStep(), expr, qt, h.alignQueriesWithStep)

	// Shared eligibility: stats-based byte threshold.
	readStart := qb.ReadStart
	readEnd := qb.ReadEnd
	firstWindowEnd := firstStepWindowEnd(expr, readStart)
	cutoff := h.ingesterWindowStart(time.Now())
	group := h.queryGroup(ctx, logger, tenant, mode, req, expr, qt)
	// The first split of a query group looks up the whole group, even when it
	// only reads the ingester window itself.
	firstSplit := group != nil && !group.estimated
	// A lookup that would read only the ingester window never runs, so the
	// size estimate would be an index-stats call for nothing. Neither does a
	// dry-run lookup whose report would score no step.
	recentOnly := !firstSplit && !cutoff.IsZero() && !cutoff.After(readStart)
	if mode == ModeDryRun {
		recentOnly = dryRunScoresNoStep(cutoff, firstWindowEnd)
	}
	queryBytes := uint64(0)
	// The live header is an explicit per-request opt-in. It skips the size
	// gate so correctness tests can look up hints for small queries. Live
	// mode from the tenant limit or the logline.query settings still applies it.
	if minQueryBytes > 0 && !recentOnly && LoglineIndexHeaderValue(header) != LoglineIndexLive {
		queryBytes, err = h.gateBytes(ctx, expr, group, readStart, readEnd, uint64(minQueryBytes))
		if err != nil {
			level.Warn(logger).Log(
				"msg", "failed to get query stats for logline gating; skipping hint lookup",
				"err", err,
				"threshold_bytes", minQueryBytes,
			)
			return h.nextWithOutcome(ctx, req, mode, outcomeSizeEstimateFailed)
		}
		// The group's later splits gate on this estimate, so Grafana sends it
		// back on them.
		if firstSplit {
			defer func() {
				if resp != nil {
					resp.SetHeader(httpreq.LokiQueryGroupEstimatedBytesHeader, strconv.FormatUint(queryBytes, 10))
				}
			}()
		}
		if queryBytes < uint64(minQueryBytes) {
			if h.metrics != nil && h.metrics.hintSkippedSmallQuery != nil {
				h.metrics.hintSkippedSmallQuery.Inc()
			}
			level.Debug(logger).Log(
				"msg", "query below logline index threshold; skipping hint lookup",
				"query_bytes", queryBytes,
				"threshold_bytes", minQueryBytes,
			)
			return h.nextWithOutcome(ctx, req, mode, outcomeQueryTooSmall)
		}
	}

	var direction logproto.Direction
	switch r := req.(type) {
	case *queryrange.LokiRequest:
		direction = r.GetDirection()
	case *queryrange.LokiInstantRequest:
		direction = r.GetDirection()
	}

	if mode == ModeDryRun {
		return h.doDryRun(ctx, req, direction, expr, qb, firstWindowEnd, cutoff, queryBytes)
	}

	ingesterCutoff := readEnd
	if !cutoff.IsZero() {
		if cutoff.After(readStart) && cutoff.Before(readEnd) {
			ingesterCutoff = cutoff
		} else if !cutoff.After(readStart) {
			// Entire query is in the ingester window. Store this so filter middleware
			// can pass through without waiting for object storage hints.
			ingesterCutoff = readStart
		}
	}

	result := &hintPrefetchResult{
		queryStart:          readStart,
		queryEnd:            readEnd,
		queryBytes:          queryBytes,
		ingesterCutoff:      ingesterCutoff,
		minDate:             h.minDate(),
		stats:               hintprovider.NewQueryStats(),
		done:                make(chan struct{}),
		maxRangesPerRequest: h.maxHintRangesPerRequest,
	}

	// Pass-through sub-requests don't wait for the lookup, so the query can
	// return before it finishes.
	lookupStart, lookupEnd := readStart, ingesterCutoff
	if firstSplit {
		// Look up the whole group once, so its later splits find their days in
		// the hint cache.
		lookupStart, lookupEnd = minTime(readStart, group.readStart), maxTime(ingesterCutoff, group.indexedEnd)
		if !ingesterCutoff.After(readStart) {
			// The split reads none of its own days from the index, so the
			// cutoff's day stays with the split that reads it.
			lookupEnd = group.indexedEnd
		}
	}
	prefetchCtx, cancelPrefetch := context.WithCancel(ctx)
	defer cancelPrefetch()
	if firstSplit {
		// The group's later splits read this lookup from the hint cache, so it
		// keeps running after this split returns, up to the hint timeout.
		groupCtx, cancelGroup := context.WithTimeout(context.WithoutCancel(ctx), h.hintTimeout)
		go func() {
			<-result.done
			cancelGroup()
		}()
		prefetchCtx = groupCtx
	}
	if lookupEnd.After(maxTime(lookupStart, result.minDate)) {
		go h.lookupHints(prefetchCtx, logger, tenant, expr, lookupStart, lookupEnd, result)
		// For a log query, the query size limiter waits for the same lookup when
		// the unfiltered estimate exceeds max_query_bytes_read. A query it allows
		// is one the filter will narrow. The first split of a group can look up
		// days it does not read, so only a split with its own indexed days waits.
		if ingesterCutoff.After(maxTime(readStart, result.minDate)) {
			ctx = queryrange.WithLoglineHintLookup(ctx, h.hintLookup(result))
		}
	} else {
		// Every sub-request passes through, so nothing reads the lookup. When
		// the stored part of the query predates the index, report the range the
		// lookup would have returned so stats treat the query as not indexed.
		if ingesterCutoff.After(readStart) {
			result.ranges = []hintprovider.HintTimeRange{{
				End:    result.minDate,
				Source: hintprovider.HintSourcePreMinDate,
			}}
		}
		close(result.done)
	}
	ctx = withHintPrefetch(ctx, result)
	defer h.observeHintWait(result)
	resp, err = h.next.Do(ctx, req)
	if err != nil {
		return resp, err
	}
	attachLoglineStats(resp, result)
	return resp, nil
}

// observeHintWait records the hint wait of a live query. Call it once per
// query, including queries that fail, so the histogram counts every lookup.
func (h *loglinePrefetchHandler) observeHintWait(result *hintPrefetchResult) {
	wait := result.wait.duration(time.Now())
	h.metrics.hintWaitDuration.WithLabelValues(result.status()).Observe(wait.Seconds())
}

// hintLookup waits for the prefetch and returns the ranges the query size limiter
// attaches to its index stats, plus the boundaries the filter uses to scan a
// sub-request in full. A timeout or a failed lookup returns no ranges: the
// filter would scan the query unfiltered, so the limiter keeps that estimate.
func (h *loglinePrefetchHandler) hintLookup(result *hintPrefetchResult) queryrange.LoglineHintLookup {
	return func(ctx context.Context) (queryrange.LoglineHintResult, error) {
		timedOut, err := result.waitForLookup(ctx, h.hintTimeout)
		if err != nil || timedOut {
			return queryrange.LoglineHintResult{}, err
		}
		if result.err != nil {
			return queryrange.LoglineHintResult{}, result.err
		}
		return queryrange.LoglineHintResult{
			Ranges:         &logproto.HintTimeRanges{Ranges: hintprovider.ToProtoRanges(result.ranges)},
			IngesterCutoff: result.ingesterCutoff,
			MinDate:        result.minDate,
			MaxRanges:      result.maxRangesPerRequest,
		}, nil
	}
}

// lookupHints looks up hint ranges for [from, through] and closes result.done
// when it finishes.
func (h *loglinePrefetchHandler) lookupHints(
	ctx context.Context,
	logger log.Logger,
	tenant string,
	expr syntax.Expr,
	from, through time.Time,
	result *hintPrefetchResult,
) {
	defer close(result.done)

	start := time.Now()
	defer func() {
		dur := time.Since(start)
		result.lookupDuration = dur
		if isCancel(result.err) {
			h.metrics.hintLookupsCanceled.Inc()
			level.Info(logger).Log("msg", "hint prefetch canceled", "duration", dur)
			return
		}
		h.metrics.hintProviderDuration.Observe(dur.Seconds())
		// The metrics.go line carries the status, lookup time and range
		// count and duration. This line keeps the remaining detail.
		logValues := []any{
			"msg", "hint prefetch completed",
			"query_bytes", result.queryBytes,
			"hint_ranges_detail", hintprovider.FormatHintRanges(result.ranges),
			"err", result.err,
		}
		if result.stats != nil {
			result.stats.SetWallTime(dur)
			snap := result.stats.Snapshot()
			logValues = append(logValues,
				"prefetch_calls", snap.PrefetchCalls,
				"prefetch_timeouts", snap.PrefetchTimeouts,
			)
		}
		level.Debug(logger).Log(appendHintStats(logValues, result.stats)...)
	}()

	eligibleFrom := model.TimeFromUnixNano(from.UnixNano())
	eligibleThrough := model.TimeFromUnixNano(through.UnixNano())

	hints, stats, err := h.hintProvider.ProvideHints(ctx, tenant, expr, eligibleFrom, eligibleThrough)
	if stats != nil {
		result.stats.Merge(stats)
	}
	if err != nil {
		result.err = err
		return
	}
	if hints != nil {
		result.ranges = hints.TimeRanges // already normalized+sorted
		h.metrics.hintRangesReturned.Observe(float64(len(result.ranges)))
	}
}

// minDate returns the first date the index covers, or zero when the hint
// provider doesn't report one.
func (h *loglinePrefetchHandler) minDate() time.Time {
	if p, ok := h.hintProvider.(interface{ MinDate() time.Time }); ok {
		return p.MinDate().UTC()
	}
	return time.Time{}
}

// nextWithOutcome runs the query without a hint lookup. In live mode it records
// why the lookup was skipped.
func (h *loglinePrefetchHandler) nextWithOutcome(ctx context.Context, req queryrangebase.Request, mode Mode, outcome string) (queryrangebase.Response, error) {
	resp, err := h.next.Do(ctx, req)
	if mode != ModeLive || err != nil {
		return resp, err
	}
	if stats := lokiResponseStats(resp); stats != nil {
		setLoglineChunkStats(stats)
		stats.LoglineStats().Outcome = outcome
	}
	return resp, nil
}

// NewLoglineFilterMiddleware intercepts each split and shard sub-request, range
// or instant, and either skips it or attaches clipped hint ranges.
func NewLoglineFilterMiddleware(
	hintTimeout time.Duration,
	metrics *Metrics,
	logger log.Logger,
) queryrangebase.Middleware {
	if logger == nil {
		logger = log.NewNopLogger()
	}
	return queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
		return &loglineFilterHandler{
			next:        next,
			hintTimeout: hintTimeout,
			metrics:     metrics,
			logger:      logger,
		}
	})
}

type loglineFilterHandler struct {
	next        queryrangebase.Handler
	hintTimeout time.Duration
	metrics     *Metrics
	logger      log.Logger
}

func (h *loglineFilterHandler) Do(ctx context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
	switch req.(type) {
	case *queryrange.LokiRequest, *queryrange.LokiInstantRequest:
	default:
		return h.next.Do(ctx, req)
	}
	logger := util_log.WithContext(ctx, h.logger)

	result := hintPrefetchFromContext(ctx)
	if result == nil {
		return h.next.Do(ctx, req)
	}

	intervalStart := req.GetStart().UTC()
	intervalEnd := req.GetEnd().UTC()

	// A metric sub-request reads before its start. Overlap and clipping use that window
	// so a lookback match is not treated as a miss. Log queries widen by zero.
	// Shard requests store internal operations in Query. Those strings do not
	// parse, so the plan is read first. A request that cannot be read at all
	// passes through, because a nil expression would be treated as a log query.
	expr, err := requestExpr(req)
	if err != nil {
		h.metrics.passthroughSubRequests.WithLabelValues("unparseable_query").Inc()
		level.Warn(logger).Log("msg", "cannot read the request expression, passing through", "err", err, "query", req.GetQuery())
		return h.passthrough(ctx, req)
	}
	readStart, readEnd := intervalStart, intervalEnd
	if groups, err := syntax.MatcherGroups(expr); err == nil && len(groups) == 1 {
		readStart, readEnd = groups[0].Widen(intervalStart, intervalEnd)
	}

	// These intervals pass through whatever the lookup returns, so they run
	// without waiting for it.
	if readEnd.After(result.ingesterCutoff) {
		h.metrics.passthroughSubRequests.WithLabelValues("ingester_window").Inc()
		return h.passthrough(ctx, req)
	}
	if !readEnd.After(result.minDate) {
		h.metrics.passthroughSubRequests.WithLabelValues("pre_min_date").Inc()
		return h.passthrough(ctx, req)
	}

	// Metric overlap uses the exclusive end of rangeVectorReadWindow and
	// selectSampleParamsFor. Log splits and the cutoff checks above stay on readEnd.
	overlapEnd := readEnd
	if _, isMetric := expr.(syntax.SampleExpr); isMetric {
		overlapEnd = readEnd.Add(time.Nanosecond)
	}

	timedOut, err := result.waitForLookup(ctx, h.hintTimeout)
	if err != nil {
		return nil, err
	}
	result.stats.ObservePrefetchCall(timedOut)
	if timedOut {
		h.metrics.hintPassthrough.WithLabelValues("timeout").Inc()
		level.Warn(logger).Log("msg", "hint prefetch timeout, falling back to passthrough", "timeout", h.hintTimeout)
		return h.passthrough(ctx, req)
	}

	if result.err != nil {
		if errors.Is(result.err, hintprovider.ErrUnsupported) {
			h.metrics.hintPassthrough.WithLabelValues("unsupported").Inc()
		} else {
			h.metrics.hintPassthrough.WithLabelValues("error").Inc()
			level.Warn(logger).Log("msg", "hint provider error, passing through", "err", result.err)
		}
		return h.passthrough(ctx, req)
	}

	queryShards, _, err := logql.ParseShards(requestQueryShards(req))
	if err != nil {
		h.metrics.passthroughSubRequests.WithLabelValues("unparseable_query").Inc()
		level.Warn(logger).Log("msg", "cannot read the request's query shards, passing through", "err", err, "query_shards", requestQueryShards(req))
		return h.passthrough(ctx, req)
	}

	spans := overlappingSpans(result.ranges, queryShards, readStart, overlapEnd)
	if len(spans) == 0 {
		return h.skip(ctx, req, expr)
	}

	hints, coarsened := hintRangesForSpans(result.ranges, spans, readStart, overlapEnd, result.maxRangesPerRequest)
	if len(hints) == 0 {
		return h.skip(ctx, req, expr)
	}

	// A pre-min-date-only interval has no indexed coverage. Leave hints off so
	// the querier scans the interval normally.
	if passthroughCoversInterval(result.ranges, spans, hints, readStart, overlapEnd) {
		h.metrics.passthroughSubRequests.WithLabelValues("pre_min_date").Inc()
		return h.passthrough(ctx, req)
	}

	if coarsened {
		h.metrics.coarsenedSubRequests.Inc()
	}
	h.metrics.subRequestHintRanges.Observe(float64(len(hints)))
	h.metrics.hintSubRequests.WithLabelValues("narrowed").Inc()
	resp, err := h.next.Do(ctx, withHintRanges(req, hints))
	// The count travels on the sub-request's response, so the split and shard
	// merges add it up and discarded responses (retries) drop it.
	if err == nil {
		if st := lokiResponseStats(resp); st != nil {
			st.LoglineStats().NarrowedRequests++
		}
	}
	return resp, err
}

// passthrough sends the sub-request on without hint ranges and counts it when
// the downstream call succeeds. The count covers the ingester window, time
// before the index min date, and lookup fallbacks. It travels on the response
// so split and shard merges add it up and discarded responses drop it.
func (h *loglineFilterHandler) passthrough(ctx context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
	resp, err := h.next.Do(ctx, req)
	if err != nil {
		return resp, err
	}
	if st := lokiResponseStats(resp); st != nil {
		st.LoglineStats().PassthroughRequests++
	}
	return resp, nil
}

// skip answers a sub-request with an empty response. Quantile sketch shards and
// count-min sketch shards cannot take that response: each merger accepts only
// its sketch. Those shards run unchanged.
func (h *loglineFilterHandler) skip(ctx context.Context, req queryrangebase.Request, expr syntax.Expr) (queryrangebase.Response, error) {
	if isQuantileSketch(expr) || isCountMinSketch(expr) {
		h.metrics.passthroughSubRequests.WithLabelValues("sketch_shard").Inc()
		return h.passthrough(ctx, req)
	}
	resp := skippedResponse(req, expr)
	if isAbsentOverTimeAgg(expr) {
		if err := setAbsentSeries(resp.(*queryrange.LokiPromResponse), req, expr); err != nil {
			return nil, err
		}
	}
	h.metrics.hintSubRequests.WithLabelValues("skipped").Inc()
	return resp, nil
}

// requestExpr returns the planned expression. A shard request puts an internal
// operation in Query, and that string is not LogQL, so the plan comes first.
func requestExpr(req queryrangebase.Request) (syntax.Expr, error) {
	var queryPlan *plan.QueryPlan
	switch r := req.(type) {
	case *queryrange.LokiRequest:
		queryPlan = r.Plan
	case *queryrange.LokiInstantRequest:
		queryPlan = r.Plan
	}
	if queryPlan != nil && queryPlan.AST != nil {
		return queryPlan.AST, nil
	}
	return syntax.ParseExpr(req.GetQuery())
}

// requestQueryShards returns the query shards of a sub-request. The shard
// middleware gives each sub-request it shards one query shard. A sub-request
// it does not shard has none and reads every stream. A request can also
// arrive with several, because the shards form value repeats.
func requestQueryShards(req queryrangebase.Request) []string {
	switch r := req.(type) {
	case *queryrange.LokiRequest:
		return r.Shards
	case *queryrange.LokiInstantRequest:
		return r.Shards
	default:
		return nil
	}
}

// isQuantileSketch reports whether expr is a shard of a sharded
// quantile_over_time. Its merge accepts only sketch responses, so an empty
// matrix or vector cannot stand in for it.
func isQuantileSketch(expr syntax.Expr) bool {
	switch e := expr.(type) {
	case *syntax.VectorAggregationExpr:
		return isQuantileSketch(e.Left)
	case *syntax.RangeAggregationExpr:
		return e.Operation == syntax.OpRangeTypeQuantileSketch
	default:
		return false
	}
}

// isCountMinSketch reports whether expr is a shard of approx_topk. Those
// shards are instant requests, and their merge accepts only a count-min
// sketch, so an empty vector cannot stand in for one.
func isCountMinSketch(expr syntax.Expr) bool {
	switch e := expr.(type) {
	case *syntax.VectorAggregationExpr:
		return e.Operation == syntax.OpTypeCountMinSketch || isCountMinSketch(e.Left)
	default:
		return false
	}
}

// isTimestampShard reports whether expr is a shard of a sharded
// first_over_time or last_over_time. The querier returns a matrix for one even
// on an instant request, and the merge accepts only a matrix. evalSample in
// pkg/logql/engine.go picks that result type with the same check.
func isTimestampShard(expr syntax.Expr) bool {
	e, ok := expr.(*syntax.RangeAggregationExpr)
	return ok && (e.Operation == syntax.OpRangeTypeFirstWithTimestamp || e.Operation == syntax.OpRangeTypeLastWithTimestamp)
}

func skippedResponse(req queryrangebase.Request, expr syntax.Expr) queryrangebase.Response {
	switch r := req.(type) {
	case *queryrange.LokiInstantRequest:
		if isTimestampShard(expr) {
			return skippedMetricResponse()
		}
		return skippedInstantResponse()
	case *queryrange.LokiRequest:
		if _, ok := expr.(syntax.SampleExpr); ok {
			return skippedMetricResponse()
		}
		return skippedLokiResponse(r)
	default:
		return nil
	}
}

// setAbsentSeries sets the result to what the querier would return for an empty
// window: one series with a 1 on every step. It uses AbsentLabels, like the
// querier, so skipped and evaluated splits merge into one series.
func setAbsentSeries(resp *queryrange.LokiPromResponse, req queryrangebase.Request, expr syntax.Expr) error {
	lbs, err := logql.AbsentLabels(expr.(syntax.SampleExpr))
	if err != nil {
		return err
	}
	resp.Response.Data.Result = []queryrangebase.SampleStream{{
		Labels:  logproto.FromLabelsToLabelAdapters(lbs),
		Samples: absentSamples(req),
	}}
	return nil
}

// absentSamples returns a 1 for each step the engine evaluates, from the start
// of req up to and including its end. It steps in nanoseconds, like the engine,
// so a start or end with sub-millisecond precision gets the same steps.
func absentSamples(req queryrangebase.Request) []logproto.LegacySample {
	ms := int64(time.Millisecond)
	// An instant request has a step of 0, so force at least 1 to advance the loop.
	step := max(req.GetStep()*ms, 1)
	start, end := req.GetStart().UnixNano(), req.GetEnd().UnixNano()

	var samples []logproto.LegacySample
	for ts := start; ts <= end; ts += step {
		samples = append(samples, logproto.LegacySample{Value: 1, TimestampMs: ts / ms})
	}
	return samples
}

func skippedInstantResponse() *queryrange.LokiPromResponse {
	resp := skippedMetricResponse()
	resp.Response.Data.ResultType = loghttp.ResultTypeVector
	return resp
}

func skippedLokiResponse(req *queryrange.LokiRequest) *queryrange.LokiResponse {
	resp := emptyLokiResponse(req)
	resp.Statistics.LoglineStats().SkippedRequests = 1
	return resp
}

func skippedMetricResponse() *queryrange.LokiPromResponse {
	resp := emptyMetricResponse()
	resp.Statistics.LoglineStats().SkippedRequests = 1
	return resp
}

// withHintRanges clones the request and sets hint ranges. The caller's
// request, including its bounds, is left unchanged. An instant request keeps
// TimeTs as the evaluation time.
func withHintRanges(req queryrangebase.Request, hints []logproto.HintTimeRange) queryrangebase.Request {
	switch r := req.(type) {
	case *queryrange.LokiInstantRequest:
		clone := *r
		clone.HintRanges = hints
		return &clone
	case *queryrange.LokiRequest:
		clone := *r
		clone.HintRanges = hints
		return &clone
	default:
		return req
	}
}

// clipHintRangesForInterval clips ranges to the half-open interval, converts a
// pre-min-date sentinel into that overlap, then sorts and merges each document
// shard's ranges. Touching ranges merge, matching querier hint consumption.
func clipHintRangesForInterval(ranges []hintprovider.HintTimeRange, start, end time.Time) []logproto.HintTimeRange {
	clipped := make([]logproto.HintTimeRange, 0, len(ranges))
	for _, r := range ranges {
		if c, ok := clipHintRange(r, start, end); ok {
			clipped = append(clipped, c)
		}
	}
	sort.Slice(clipped, func(i, j int) bool {
		if ki, kj := documentShardKey(clipped[i]), documentShardKey(clipped[j]); ki != kj {
			return ki < kj
		}
		if clipped[i].Start.Equal(clipped[j].Start) {
			return clipped[i].End.Before(clipped[j].End)
		}
		return clipped[i].Start.Before(clipped[j].Start)
	})

	merged := clipped[:0]
	for _, current := range clipped {
		if len(merged) == 0 || documentShardKey(current) != documentShardKey(merged[len(merged)-1]) || current.Start.After(merged[len(merged)-1].End) {
			merged = append(merged, current)
			continue
		}
		if current.End.After(merged[len(merged)-1].End) {
			merged[len(merged)-1].End = current.End
		}
	}
	return merged
}

// clipHintRange clips r to the half-open interval [start, end). A pre-min-date
// sentinel becomes the part of the interval before its end. ok is false when
// nothing is left.
func clipHintRange(r hintprovider.HintTimeRange, start, end time.Time) (logproto.HintTimeRange, bool) {
	rangeStart := r.Start
	if r.IsPassthrough() || rangeStart.Before(start) {
		rangeStart = start
	}
	rangeEnd := r.End
	if rangeEnd.After(end) {
		rangeEnd = end
	}
	if !rangeStart.Before(rangeEnd) {
		return logproto.HintTimeRange{}, false
	}
	return logproto.HintTimeRange{Start: rangeStart, End: rangeEnd, DocumentShard: r.DocumentShard, DocumentShardBits: uint32(r.DocumentShardBits)}, true
}

// documentShardKey orders and groups ranges by document shard like
// hintprovider.NormalizeRanges.
func documentShardKey(r logproto.HintTimeRange) uint64 {
	return uint64(r.DocumentShardBits)<<32 | uint64(r.DocumentShard)
}

// passthroughCoversInterval reports that every hint in spans is a pre-min-date
// sentinel and together they cover the whole interval.
func passthroughCoversInterval(ranges []hintprovider.HintTimeRange, spans []hintSpan, hints []logproto.HintTimeRange, start, end time.Time) bool {
	if len(hints) != 1 || !end.After(start) {
		return false
	}
	for _, s := range spans {
		for _, r := range ranges[s.lo:s.hi] {
			if !r.IsPassthrough() {
				return false
			}
		}
	}
	return !hints[0].Start.After(start) && !hints[0].End.Before(end)
}

func hintRangesDuration(hints []logproto.HintTimeRange) time.Duration {
	var queried time.Duration
	for _, hint := range hints {
		queried += intervalDuration(hint.Start, hint.End)
	}
	return queried
}

func hintCoverageDuration(ranges []hintprovider.HintTimeRange, start, end time.Time) time.Duration {
	return hintRangesDuration(clipHintRangesForInterval(hintprovider.TimeUnion(ranges), start, end))
}

func isCancel(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// rangesOverlap reports whether any half-open hint [Start, End) overlaps (start, end].
// A hint that only ends at start shares no time with the window.
// Assumes ranges are sorted by Start. It does not allocate.
func rangesOverlap(ranges []hintprovider.HintTimeRange, start, end time.Time) bool {
	if len(ranges) == 0 {
		return false
	}
	idx := sort.Search(len(ranges), func(i int) bool {
		return ranges[i].End.After(start)
	})
	return idx < len(ranges) && !ranges[idx].Start.After(end)
}

// nextDocumentShardGroup splits off the leading ranges in ranges[0]'s document
// shard. ranges must be grouped by document shard.
func nextDocumentShardGroup(ranges []hintprovider.HintTimeRange) (group, rest []hintprovider.HintTimeRange) {
	n := sort.Search(len(ranges), func(i int) bool {
		return ranges[i].DocumentShard != ranges[0].DocumentShard || ranges[i].DocumentShardBits != ranges[0].DocumentShardBits
	})
	return ranges[:n], ranges[n:]
}

// overlapsQueryShards reports whether r's document shard can hold a stream in
// one of queryShards, or any stream when queryShards is empty.
func overlapsQueryShards(r hintprovider.HintTimeRange, queryShards logql.Shards) bool {
	return len(queryShards) == 0 || slices.ContainsFunc(queryShards, func(s logql.Shard) bool {
		from, through := s.GetFromThrough()
		return r.MatchesFingerprintRange(uint64(from), uint64(through))
	})
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func emptyLokiResponse(req *queryrange.LokiRequest) *queryrange.LokiResponse {
	return &queryrange.LokiResponse{
		Status:    "success",
		Direction: req.Direction,
		Limit:     req.Limit,
		Version:   uint32(loghttp.GetVersion(req.Path)),
		Data: queryrange.LokiData{
			ResultType: loghttp.ResultTypeStream,
			Result:     []logproto.Stream{},
		},
	}
}

func emptyMetricResponse() *queryrange.LokiPromResponse {
	return &queryrange.LokiPromResponse{
		Response: &queryrangebase.PrometheusResponse{
			Status: loghttp.QueryStatusSuccess,
			Data: queryrangebase.PrometheusData{
				ResultType: loghttp.ResultTypeMatrix,
				Result:     []queryrangebase.SampleStream{},
			},
		},
	}
}
