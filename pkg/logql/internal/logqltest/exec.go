package logqltest

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/logql"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	"github.com/grafana/loki/v3/pkg/util/validation"
)

const (
	directTimestampFirstStackName                      = "direct (timestamp-first)"
	directStreamFirstStackName                         = "direct (stream-first)"
	queryFrontendNoShardTimestampFirstStackName        = "query-frontend + query-scheduler (no sharding, timestamp-first)"
	queryFrontendShardTimestampFirstStackName          = "query-frontend + query-scheduler (sharding, timestamp-first)"
	queryFrontendShardLoglineTimestampFirstStackName   = "query-frontend + query-scheduler (sharding, timestamp-first, logline)"
	queryFrontendShardStreamFirstStackName             = "query-frontend + query-scheduler (sharding, stream-first)"
	directDataObjStackName                             = "direct (dataobj)"
	queryFrontendShardDataObjStackName                 = "query-frontend + query-scheduler (sharding, dataobj)"
	queryFrontendShardDataObjAndChunkStackName         = "query-frontend + query-scheduler (sharding, dataobj and chunk)"
	queryFrontendShardDataObjMetastoreGatewayStackName = "query-frontend + query-scheduler (sharding, dataobj, metastore gateway)"
	queryFrontendNoShardMaxQuerySeriesCutoffStackName  = "query-frontend + query-scheduler (no sharding, timestamp-first, max query series cutoff)"
)

// stackDef defines one execution stack.
type stackDef struct {
	name    string
	direct  bool // no query-frontend
	sharded bool // query sharding is on
	build   func(t *testing.T, name string) executionStack
}

// stackDefs defines every execution stack a script runs on, in subtest order.
var stackDefs = []stackDef{
	// The engine runs straight over the querier.
	{name: directTimestampFirstStackName, direct: true, build: buildDirect(newDirectTimestampFirstStack)},
	{name: directStreamFirstStackName, direct: true, build: buildDirect(newDirectStreamFirstStack)},
	{name: directDataObjStackName, direct: true, build: buildDirect(newDirectDataObjStack)},

	// The engine runs behind a query-frontend and a query-scheduler.
	{name: queryFrontendNoShardTimestampFirstStackName, build: buildQueryFrontend(newQueryFrontendTimestampFirstStack)},
	{name: queryFrontendShardTimestampFirstStackName, sharded: true, build: buildQueryFrontend(newQueryFrontendTimestampFirstStack, withQuerySharding())},
	{name: queryFrontendShardLoglineTimestampFirstStackName, sharded: true, build: buildQueryFrontend(newQueryFrontendTimestampFirstStack, withQuerySharding(), withLogline())},
	{name: queryFrontendShardStreamFirstStackName, sharded: true, build: buildQueryFrontend(newQueryFrontendStreamFirstStack)},
	{name: queryFrontendShardDataObjStackName, sharded: true, build: buildQueryFrontend(newQueryFrontendDataObjStack)},
	{name: queryFrontendShardDataObjAndChunkStackName, sharded: true, build: buildQueryFrontend(newQueryFrontendDataObjAndChunkStack)},
	{name: queryFrontendShardDataObjMetastoreGatewayStackName, sharded: true, build: buildQueryFrontend(newQueryFrontendDataObjMetastoreGatewayStack)},

	// Every engine runs with max query series cutoff on.
	{name: queryFrontendNoShardMaxQuerySeriesCutoffStackName, build: buildQueryFrontend(newQueryFrontendTimestampFirstStack, withMaxQuerySeriesCutoff())},
}

// buildDirect returns the stackDef build function that calls newStack with opts.
func buildDirect(newStack func(*testing.T, string, ...stackOption) *directExecutionStack, opts ...stackOption) func(*testing.T, string) executionStack {
	return func(t *testing.T, name string) executionStack {
		t.Helper()
		return newStack(t, name, opts...)
	}
}

// buildQueryFrontend returns the stackDef build function that calls newStack with opts, and fails
// the test on an error.
func buildQueryFrontend(newStack func(*testing.T, string, ...stackOption) (*queryFrontendExecutionStack, error), opts ...stackOption) func(*testing.T, string) executionStack {
	return func(t *testing.T, name string) executionStack {
		t.Helper()
		stack, err := newStack(t, name, opts...)
		require.NoErrorf(t, err, "build stack %q", name)
		return stack
	}
}

// stackGroup is a name a script can use for several stacks at once.
type stackGroup struct {
	name     string
	contains func(stackDef) bool
}

// stackGroups defines every stack group. The unsharded group includes the direct stacks, which never
// shard.
var stackGroups = []stackGroup{
	{"direct", func(d stackDef) bool { return d.direct }},
	{"query-frontend", func(d stackDef) bool { return !d.direct }},
	{"sharded", func(d stackDef) bool { return d.sharded }},
	{"unsharded", func(d stackDef) bool { return !d.sharded }},
}

var (
	stackNames      = namesOfStacks(func(stackDef) bool { return true })
	stackGroupNames = namesOfGroups()
)

// namesOfStacks returns the names of the stacks that match, in stackDefs order.
func namesOfStacks(match func(stackDef) bool) []string {
	var names []string
	for _, d := range stackDefs {
		if match(d) {
			names = append(names, d.name)
		}
	}
	return names
}

// namesOfGroups returns the names of every stack group, in stackGroups order.
func namesOfGroups() []string {
	names := make([]string, 0, len(stackGroups))
	for _, g := range stackGroups {
		names = append(names, g.name)
	}
	return names
}

// stacksInGroup returns the names of the stacks in group, in stackNames order. It returns nil for
// an unknown group.
func stacksInGroup(group string) []string {
	for _, g := range stackGroups {
		if g.name == group {
			return namesOfStacks(g.contains)
		}
	}
	return nil
}

// splitDataObjStart is the data-object start time of the stack that reads both data objects and
// chunks, as an offset from epoch. The stack reads the samples before it from chunks and the rest
// from data objects.
const splitDataObjStart = 90 * time.Second

func isKnownStackName(name string) bool {
	for _, n := range stackNames {
		if n == name {
			return true
		}
	}
	return false
}

// executionStack runs eval commands through one query path and reports how its results must be
// asserted.
type executionStack interface {
	// name identifies the stack in subtest output.
	name() string
	// setStores rebuilds the stack's querier over stores.
	setStores(stores *scriptStores)
	// eval runs cmd and returns the query result.
	eval(cmd evalCmd) (logqlmodel.Result, error)
	// isQueryShardingSupported reports whether this stack runs queries with sharding enabled.
	isQueryShardingSupported() bool
	// isStreamFirstEnabled reports whether this stack runs eligible queries in stream-first order.
	isStreamFirstEnabled() bool
	// isEvalSupported reports whether this stack can run the given cmd and exp.
	isEvalSupported(cmd evalCmd, exp expectations) bool
}

// isQueryShardingSupported reports whether the shard mapper fans a query out into >= 2 shards.
func isQueryShardingSupported(query string) bool {
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		return false
	}
	if !expr.Shardable(true) {
		return false
	}

	// Shardable() reads the operations alone. The shard mapper also declines an avg_over_time()
	// whose unwrap post filter reads an error label, because it decomposes the average into a sum
	// and a count, and the count leg cannot reproduce that filter.
	//
	// This restates that rule by hand, so a new rule in the mapper needs the same line here.
	shardable := true
	expr.Walk(func(e syntax.Expr) bool {
		r, ok := e.(*syntax.RangeAggregationExpr)
		if ok && r.Operation == syntax.OpRangeTypeAvg && r.Left.HasUnwrapPostFilterOnErrorLabel() {
			shardable = false
		}
		return shardable
	})
	return shardable
}

// stackOptions change an execution stack from its defaults. The zero value changes nothing.
type stackOptions struct {
	// maxQuerySeries, when positive, is the series limit of every query the stack runs, in the
	// querier and in the query-frontend.
	maxQuerySeries int

	// maxQuerySeriesCutoff turns on MaxQuerySeriesCutoff in every engine the stack
	// runs, in the querier and in the query-frontend.
	maxQuerySeriesCutoff bool

	// queryShardingEnabled turns query sharding on in the query-frontend. The direct stacks ignore it.
	queryShardingEnabled bool

	// loglineEnabled turns on frontend hint lookups over the script's Logline index.
	loglineEnabled bool
}

// stackOption changes one aspect of an execution stack from its default.
type stackOption func(*stackOptions)

// withMaxQuerySeries returns the stackOption that sets the series limit of the stack.
func withMaxQuerySeries(maxQuerySeries int) stackOption {
	return func(o *stackOptions) { o.maxQuerySeries = maxQuerySeries }
}

// withMaxQuerySeriesCutoff returns the stackOption that turns on MaxQuerySeriesCutoff in every
// engine of the stack.
func withMaxQuerySeriesCutoff() stackOption {
	return func(o *stackOptions) { o.maxQuerySeriesCutoff = true }
}

// withQuerySharding returns the stackOption that turns query sharding on in the query-frontend.
func withQuerySharding() stackOption {
	return func(o *stackOptions) { o.queryShardingEnabled = true }
}

// withLogline returns the stackOption that turns Logline filtering on in the query-frontend.
func withLogline() stackOption {
	return func(o *stackOptions) { o.loglineEnabled = true }
}

// newEngineOpts returns the default engine options, changed by o.
func newEngineOpts(o stackOptions) logql.EngineOpts {
	var engineOpts logql.EngineOpts
	flagext.DefaultValues(&engineOpts)
	engineOpts.MaxQuerySeriesCutoff = o.maxQuerySeriesCutoff
	return engineOpts
}

// newStackOptions returns the stackOptions that opts build on top of the defaults.
func newStackOptions(opts ...stackOption) stackOptions {
	var o stackOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// newScriptQuerierFunc builds the querier of an execution stack over stores.
type newScriptQuerierFunc func(t *testing.T, stores *scriptStores) logql.Querier

// newChunkQuerier returns a querier that reads the streams from the chunk store.
func newChunkQuerier(t *testing.T, stores *scriptStores) logql.Querier {
	return newScriptQuerier(t, stores, time.Time{})
}

// newDataObjQuerierFunc returns a newScriptQuerierFunc whose querier reads the streams of
// stream-first requests from data objects, from dataObjQueryStart on. It does so only for requests
// that the caller marked eligible. opts change the querier.
func newDataObjQuerierFunc(dataObjQueryStart time.Time, opts ...scriptQuerierOption) newScriptQuerierFunc {
	return func(t *testing.T, stores *scriptStores) logql.Querier {
		return newScriptQuerier(t, stores, dataObjQueryStart, opts...)
	}
}

// runningEvalLimits holds the limits of the eval that is running. It is safe for concurrent use.
type runningEvalLimits struct {
	limits atomic.Pointer[evalLimits]
}

// newRunningEvalLimits returns a runningEvalLimits with no eval running.
func newRunningEvalLimits() *runningEvalLimits {
	return &runningEvalLimits{}
}

// set replaces the current limits and returns a function that clears them unconditionally.
func (r *runningEvalLimits) set(limits evalLimits) (reset func()) {
	r.limits.Store(&limits)
	return func() { r.limits.Store(nil) }
}

// get returns the limits of the running eval, or the zero evalLimits when no eval is running or r
// is nil.
func (r *runningEvalLimits) get() evalLimits {
	if r == nil {
		return evalLimits{}
	}
	if l := r.limits.Load(); l != nil {
		return *l
	}
	return evalLimits{}
}

// evalTagKey identifies the originating eval in request query tags.
const evalTagKey = "logqltest_eval"

// evalRegistry holds the limits of the evals a query-frontend stack is running, by eval.
type evalRegistry struct {
	mu     sync.Mutex
	next   int
	limits map[string]evalLimits
}

// newEvalRegistry returns an evalRegistry with no eval.
func newEvalRegistry() *evalRegistry {
	return &evalRegistry{limits: map[string]evalLimits{}}
}

// register stores limits under a new eval ID. It returns the identifying query tag and a function
// that removes that registration.
func (r *evalRegistry) register(limits evalLimits) (tag string, release func()) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.next++
	id := strconv.Itoa(r.next)
	r.limits[id] = limits
	return evalTagKey + "=" + id, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.limits, id)
	}
}

// lookup returns the limits of the eval that tags name. It returns an error when tags name no eval,
// or an eval that has ended.
func (r *evalRegistry) lookup(tags string) (evalLimits, error) {
	kvs := httpreq.TagsToKeyValues(tags)
	for i := 0; i+1 < len(kvs); i += 2 {
		if key, _ := kvs[i].(string); key != evalTagKey {
			continue
		}
		id, _ := kvs[i+1].(string)

		r.mu.Lock()
		limits, ok := r.limits[id]
		r.mu.Unlock()
		if !ok {
			return evalLimits{}, fmt.Errorf("the request names eval %q, which is not running", id)
		}
		return limits, nil
	}
	return evalLimits{}, fmt.Errorf("the request has no %q query tag (tags: %q)", evalTagKey, tags)
}

// execLimits are the limits an execution stack runs queries with. They apply to every tenant. The
// query timeout is high enough that no script reaches it. MaxQuerySeries uses the selected eval's
// positive override, then the positive stack limit, then the tenant default. A pinned eval replaces
// the running eval.
type execLimits struct {
	streamFirstExecutionEnabled bool
	maxQuerySeries              int
	runningEval                 *runningEvalLimits
	pinnedEval                  *evalLimits
}

// newExecLimits returns the limits of a stack built with o. They take the limits of the running
// eval from runningEval.
func newExecLimits(o stackOptions, streamFirstExecutionEnabled bool, runningEval *runningEvalLimits) execLimits {
	return execLimits{streamFirstExecutionEnabled: streamFirstExecutionEnabled, maxQuerySeries: o.maxQuerySeries, runningEval: runningEval}
}

// withEval returns a copy of the limits that uses eval in place of the running eval's limits.
func (l execLimits) withEval(eval evalLimits) execLimits {
	l.pinnedEval = &eval
	return l
}

// currentEval returns the limits of the eval: the pinned ones, else those of the running eval.
func (l execLimits) currentEval() evalLimits {
	if l.pinnedEval != nil {
		return *l.pinnedEval
	}
	return l.runningEval.get()
}

func (l execLimits) MaxQuerySeries(string) int {
	if v := l.currentEval().maxQuerySeries; v > 0 {
		return v
	}
	if l.maxQuerySeries > 0 {
		return l.maxQuerySeries
	}
	return defaultMaxQuerySeries()
}

func (l execLimits) MaxQueryIntermediateSeries(string) int {
	return l.currentEval().maxQueryIntermediateSeries
}

func (execLimits) MaxQueryRange(context.Context, string) time.Duration { return 0 }

func (execLimits) QueryTimeout(context.Context, string) time.Duration { return time.Hour }

func (execLimits) BlockedQueries(context.Context, string) []*validation.BlockedQuery { return nil }

func (l execLimits) StreamFirstExecutionEnabled(string) bool {
	return l.streamFirstExecutionEnabled
}

// checkDataObjReads returns an error when res holds a sample that only data objects can provide,
// but the query read no data-object row. It catches a routing bug that reads every sample from
// chunks, which the results alone cannot show, because chunks hold every stream too.
//
// Only the stream-first parts of a query read data objects. A sample comes only from data objects
// when every such part has its whole range window at or after dataObjQueryStart.
//
// The check skips a query in two cases. The first is a zero dataObjQueryStart. The second is another
// source of samples: a vector() expression, or a range aggregation that does not run in stream-first
// order. The row count is one total for the query, so it cannot tell which part read data objects.
func checkDataObjReads(query string, res logqlmodel.Result, dataObjQueryStart time.Time) error {
	if dataObjQueryStart.IsZero() {
		return nil
	}
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		return fmt.Errorf("parsing query %q: %w", query, err)
	}
	rangeAggs := logql.StreamFirstRangeAggregations(expr)
	if len(rangeAggs) == 0 || hasOtherSampleSource(expr) {
		return nil
	}

	// The window of the sample at t is (t - offset - interval, t - offset]. The part with the
	// largest offset plus interval has the earliest window start. Its window decides the check.
	var reach time.Duration
	for _, rangeAgg := range rangeAggs {
		reach = max(reach, rangeAgg.Left.Offset+rangeAgg.Left.Interval)
	}
	windowStart := func(t int64) time.Time {
		return time.UnixMilli(t).Add(-reach)
	}
	needsDataObj := false
	switch data := res.Data.(type) {
	case promql.Vector:
		for _, s := range data {
			needsDataObj = needsDataObj || !windowStart(s.T).Before(dataObjQueryStart)
		}
	case promql.Matrix:
		for _, series := range data {
			for _, p := range series.Floats {
				needsDataObj = needsDataObj || !windowStart(p.T).Before(dataObjQueryStart)
			}
		}
	}

	if needsDataObj && res.Statistics.Querier.Store.Dataobj.PrePredicateDecompressedRows == 0 {
		return fmt.Errorf("query %q returned samples after the data-object start time, but read no data-object rows", query)
	}
	return nil
}

// hasOtherSampleSource reports whether expr can yield a sample from something other than its
// stream-first parts: a vector() expression, or a log range that no stream-first part holds.
func hasOtherSampleSource(expr syntax.Expr) bool {
	var (
		hasVector bool
		logRanges int
	)
	expr.Walk(func(e syntax.Expr) bool {
		switch e.(type) {
		case *syntax.VectorExpr:
			hasVector = true
		case *syntax.LogRangeExpr:
			logRanges++
		}
		return true
	})
	return hasVector || logRanges > len(logql.StreamFirstRangeAggregations(expr))
}
