package logqltest

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/internal/corpus"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

// corpusDiffersOnQueryFrontend names the valid corpus entries, as "<file>/<name>", that end
// differently on the query-frontend stack, with the reason. The query-frontend serialises a log
// selector into the query plan as its String() output, and the querier parses it back, so a query
// whose String() does not parse fails there, and one whose String() prints another value returns
// another result. A literal that JSON cannot hold fails to encode at all. The direct stack runs them
// as written.
var corpusDiffersOnQueryFrontend = map[string]string{
	"evaluation_bugs.logql/divide_scalars_by_zero":     "the parser reduces the query to a NaN literal, which the JSON query plan cannot hold, so the query-frontend fails to encode the request",
	"lexer.logql/app_a_logfmt_d_0kb":                   "String prints a zero byte size as 0B, which the lexer reads as a binary literal prefix and rejects",
	"lexer.logql/app_a_logfmt_d_18446744073709551615b": "String prints the size as 18EB, which the lexer reads as a float exponent with no digits",
	"lexer.logql/app_a_logfmt_d_1_5kib":                "String prints 1.5KiB as 1.5KB, which is 1500 bytes and not 1536",
	"lexer.logql/app_a_logfmt_d_1_5ki":                 "String prints 1.5Ki as 1.5KB, which is 1500 bytes and not 1536",
}

// corpusDiffersWhenSharded names the valid corpus entries, as "<file>/<name>", that return other
// values on the sharded stacks, with the reason.
var corpusDiffersWhenSharded = map[string]string{
	"evaluation_bugs.logql/quantile_unwrap_grouped": "a sharded quantile_over_time merges sketches, which approximate the quantile",
}

// transportErrorPrefix is the wrapper the query-frontend response codec puts around the error of a
// failed query. The direct stack returns the error unwrapped. The test strips the prefix, so it
// ignores the gRPC code number.
var transportErrorPrefix = regexp.MustCompile(`^rpc error: code = Code\(\d+\) desc = `)

// rangeBoundNanosecond is the nanosecond that a range query adds to the length of its range, as an
// error prints it. A sharded query names the length without it.
var rangeBoundNanosecond = regexp.MustCompile(`(\d+h\d+m\d+)\.000000001s`)

// maxCorpusFailures is the number of failing queries after which the corpus test stops running
// queries. A failing query-frontend query retries for about 44s, so a broad regression would
// otherwise run for hours.
const maxCorpusFailures = 3

// corpusStart is the start of the minute that holds the corpus streams, as an offset from epoch. The
// minute spans splitDataObjStart, so the stack that reads both stores needs both for one query.
const corpusStart = splitDataObjStart - 15*time.Second

// corpusStreams are the streams the corpus queries run over. They carry the labels, and the logfmt
// and JSON lines, that many corpus queries select and parse, so the stacks return results to compare.
// The json streams differ only in pod, and some of their entries have structured metadata. A
// badjson stream holds a line that the json parser fails on. The web lines are the ones that the
// regex filters of evaluation_bugs.logql must tell apart.
func corpusStreams() []logproto.Stream {
	line := func(sec int, msg string) push.Entry {
		return push.Entry{Timestamp: epoch.Add(corpusStart + time.Duration(sec)*time.Second), Line: msg}
	}
	withMetadata := func(e push.Entry, name, value string) push.Entry {
		e.StructuredMetadata = push.LabelsAdapter{{Name: name, Value: value}}
		return e
	}
	return []logproto.Stream{
		{Labels: `{app="a", level="info"}`, Entries: []push.Entry{line(10, `level=info msg="ok" d=5 foo=bar`), line(20, `level=info msg="done" d=1500 foo=baz`), line(30, `level=info msg="error" d=7`)}},
		{Labels: `{app="b", level="error"}`, Entries: []push.Entry{line(15, `level=error msg="failed" d=2`), line(40, `level=error msg="failed again" d=9`)}},
		{Labels: `{foo="bar", job="mysql", app="foo"}`, Entries: []push.Entry{line(5, `bar buzz 200 GET`), line(25, `bar buzz 500 POST`)}},
		{Labels: `{app="json", pod="api"}`, Entries: []push.Entry{
			withMetadata(line(12, `{"foo":"bar","foo-bar":"dashed","remote_user":"ann","addr":"10.1.2.3","method":"GET","d":"5","size":"5KiB","took":"1s","lvl":"error","x":"foobar"}`), "trace", "t1"),
			line(22, `{"foo":"baz","remote_user":"bob","addr":"192.168.1.1","method":"POST","d":"7","size":"2KB","took":"250ms","lvl":"xerr","x":"a foo"}`),
		}},
		{Labels: `{app="json", pod="api-gateway"}`, Entries: []push.Entry{
			withMetadata(line(14, `{"foo":"bar","remote_user":"ann","addr":"10.9.9.9","method":"GET","d":"11","size":"1MB","took":"2s","lvl":"err","x":"foo"}`), "trace", "t2"),
		}},
		{Labels: `{app="badjson", pod="api"}`, Entries: []push.Entry{line(13, `{"d":"5","foo":"bar","addr":"10.1.2.3","method":"GET"}`), line(23, `{"d":"7","foo":"broken`)}},
		{Labels: `{app="badjson", pod="api-gateway"}`, Entries: []push.Entry{line(16, `{"d":"11","foo":"baz","addr":"192.168.1.1","method":"POST"}`)}},
		{Labels: `{app="web"}`, Entries: []push.Entry{
			line(6, `info: all good`), line(7, `error: disk full`), line(8, `errno 5 from 10.0.0.1`), line(9, `GET /foo status=200`), line(11, `POST /bar status=302 special`),
			line(17, `fooab`), line(18, `fooabcd`), line(19, `level=warn foo bar baz`), line(21, `LEVEL=ERROR foo|bar`), line(26, "300\u212Aelvin"), line(27, `somefield=bar`), line(28, "foo\nbar"),
		}},
	}
}

// corpusComparison is how the corpus test compares the end of a query on one stack with its end on
// the reference stack.
type corpusComparison int

const (
	// corpusReference marks the stack the others are compared with. It runs every query.
	corpusReference corpusComparison = iota
	// corpusExact requires the same error text, or the same series (or log lines) and values. A sharded
	// sum adds its samples in another order, so values compare to six significant digits.
	corpusExact
	// corpusNotRun leaves the stack out of the test.
	corpusNotRun
)

// corpusStack says how the corpus test treats one stack of stackDefs. Reason explains a stack that
// does not run.
type corpusStack struct {
	comparison corpusComparison
	reason     string
}

// corpusStacks has an entry for every stack of stackDefs, by name. A new stack fails
// TestCorpusStacks_ShouldCoverEveryStack until it is listed here.
var corpusStacks = map[string]corpusStack{
	directTimestampFirstStackName:                      {comparison: corpusReference},
	directStreamFirstStackName:                         {comparison: corpusExact},
	directDataObjStackName:                             {comparison: corpusExact},
	queryFrontendNoShardTimestampFirstStackName:        {comparison: corpusExact},
	queryFrontendShardTimestampFirstStackName:          {comparison: corpusExact},
	queryFrontendShardStreamFirstStackName:             {comparison: corpusExact},
	queryFrontendShardDataObjStackName:                 {comparison: corpusExact},
	queryFrontendShardDataObjAndChunkStackName:         {comparison: corpusExact},
	queryFrontendShardDataObjMetastoreGatewayStackName: {comparison: corpusExact},
	queryFrontendShardLoglineTimestampFirstStackName:   {comparison: corpusExact},
	queryFrontendNoShardMaxQuerySeriesCutoffStackName:  {comparison: corpusNotRun, reason: "the stack only changes series limits, which the corpus streams never reach"},
}

// TestCorpus_ShouldEndTheSameWayOnEveryStack runs every valid corpus query over a few streams on
// the stacks of corpusStacks, and compares each with the direct timestamp-first stack. Metric
// queries run as an instant query and log queries as a selection.
//
// Every stack must end as the reference does: both fail with the same error, or both succeed with the
// same series (or log lines) and values. requireSameReads compares the query statistics.
//
// The test catches a rewrite that makes a query fail to serialise, re-parse, plan, enqueue or read,
// and one that changes the series or values of a result over these streams. It cannot catch a
// change that shows only on data the streams lack. Rewrites carried as AST in the plan, for example
// BinOpExpr, vector aggregations and range aggregations, are invisible to it: String() regressions
// only surface for log selectors and stages.
func TestCorpus_ShouldEndTheSameWayOnEveryStack(t *testing.T) {
	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(t, err)

	stores := newScriptStores(t)
	stores.setStreams(corpusStreams())

	type runningStack struct {
		def   stackDef
		stack executionStack
		corpusStack
	}
	var reference executionStack
	var others []runningStack
	for _, def := range stackDefs {
		policy := corpusStacks[def.name]
		if policy.comparison == corpusNotRun {
			continue
		}
		stack := def.build(t, def.name)
		stack.setStores(stores)
		if policy.comparison == corpusReference {
			reference = stack
			continue
		}
		others = append(others, runningStack{def: def, stack: stack, corpusStack: policy})
	}
	require.NotNil(t, reference, "corpusStacks names no reference stack")

	failures, ran := 0, 0
	total := 0
	for _, e := range entries {
		if e.Valid {
			total++
		}
	}

	// A stack runs one eval at a time, so the subtests run in sequence.
	for _, file := range corpusFiles(entries) {
		t.Run(file, func(t *testing.T) {
			for _, e := range entries {
				if e.File != file || !e.Valid {
					continue
				}
				t.Run(e.Name, func(t *testing.T) {
					if failures >= maxCorpusFailures {
						t.Skipf("stopped after %d failing queries; %d of %d queries did not run", maxCorpusFailures, total-ran, total)
					}
					ran++
					t.Cleanup(func() {
						if t.Failed() {
							failures++
						}
					})

					cmd := corpusEval(t, e.Query)
					refRes, refErr := reference.eval(cmd)

					// An allowlisted query ends differently on the unsharded query-frontend stack than on
					// the direct stacks, which run it as written. The other query-frontend stacks are not run.
					reason, allowlisted := corpusDiffersOnQueryFrontend[e.File+"/"+e.Name]
					if allowlisted {
						require.NoError(t, refErr, "the direct stack runs the query")
					}
					for _, other := range others {
						if allowlisted && other.def.sharded {
							continue
						}
						res, err := other.stack.eval(cmd)
						if allowlisted && !other.def.direct {
							differs := err != nil || !slices.Equal(resultSummary(refRes), resultSummary(res))
							require.True(t, differs, "the query-frontend stack now ends as the direct stack does (%s): remove the entry from the allowlist", reason)
							continue
						}
						require.Equal(t, errorText(refErr), errorText(err), "query %q on stack %q", e.Query, other.def.name)
						if refErr != nil {
							continue
						}
						if reason, ok := corpusDiffersWhenSharded[e.File+"/"+e.Name]; ok && other.def.sharded {
							require.NotEqual(t, resultSummary(refRes), resultSummary(res), "stack %q now returns what the direct stack does (%s): remove the entry from corpusDiffersWhenSharded", other.def.name, reason)
						} else {
							require.Equal(t, resultSummary(refRes), resultSummary(res), "query %q on stack %q", e.Query, other.def.name)
						}
						requireSameReads(t, e.Query, other.def, refRes.Statistics, res.Statistics)
					}
				})
			}
		})
	}
}

// TestCorpusStacks_ShouldCoverEveryStack checks that corpusStacks names every stack of stackDefs,
// names no other, has one reference stack, and gives a reason for every stack it does not run.
func TestCorpusStacks_ShouldCoverEveryStack(t *testing.T) {
	references := 0
	for _, def := range stackDefs {
		policy, ok := corpusStacks[def.name]
		require.Truef(t, ok, "stack %q is not in corpusStacks: add it, as run or as not run with a reason", def.name)
		if policy.comparison == corpusReference {
			references++
		}
		if policy.comparison == corpusNotRun {
			require.NotEmptyf(t, policy.reason, "stack %q does not run: say why", def.name)
		}
	}
	require.Equal(t, 1, references, "corpusStacks must name one reference stack")
	require.Len(t, corpusStacks, len(stackDefs), "corpusStacks names a stack that stackDefs does not define")
}

// TestCorpusStreams_ShouldReachTheReadPathOfEachStack checks, from the query statistics, that a corpus
// query over corpusStreams takes the read path that a stack exists for. A stack falls back to the
// timestamp-first read of chunks and still returns the right result, for example when a needle is too
// short for the logline index or when the data is older than the data objects.
func TestCorpusStreams_ShouldReachTheReadPathOfEachStack(t *testing.T) {
	const (
		metricQuery = `sum(count_over_time({app="json"} | json user="remote_user" | user="ann" [1m]))`
		needleQuery = `{app="a"} |= "msg=\"done\" d=1500 foo=baz"`
	)
	readsDataObjects := func(s stats.Result) bool { return s.Querier.Store.Dataobj.PrePredicateDecompressedRows > 0 }
	readsChunks := func(s stats.Result) bool { return s.Querier.Store.TotalChunksDownloaded > 0 }
	streamFirst := func(s stats.Result) bool { return s.Summary.StreamFirstQueries > 0 }
	dataObjectsOnly := func(s stats.Result) bool { return readsDataObjects(s) && !readsChunks(s) }

	tests := map[string]struct {
		query   string
		reached func(stats.Result) bool
	}{
		directStreamFirstStackName:                         {metricQuery, streamFirst},
		directDataObjStackName:                             {metricQuery, dataObjectsOnly},
		queryFrontendShardStreamFirstStackName:             {metricQuery, streamFirst},
		queryFrontendShardDataObjStackName:                 {metricQuery, dataObjectsOnly},
		queryFrontendShardDataObjMetastoreGatewayStackName: {metricQuery, dataObjectsOnly},
		queryFrontendShardDataObjAndChunkStackName:         {metricQuery, func(s stats.Result) bool { return readsDataObjects(s) && readsChunks(s) }},
		queryFrontendShardLoglineTimestampFirstStackName:   {needleQuery, func(s stats.Result) bool { return s.Logline != nil && s.Logline.NarrowedRequests > 0 }},
	}

	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(t, err)
	stores := newScriptStores(t)
	stores.setStreams(corpusStreams())

	for _, def := range stackDefs {
		tc, ok := tests[def.name]
		if !ok {
			continue
		}
		t.Run(def.name, func(t *testing.T) {
			require.True(t, slices.ContainsFunc(entries, func(e corpus.Entry) bool { return e.Query == tc.query }), "the corpus no longer holds %s", tc.query)

			stack := def.build(t, def.name)
			stack.setStores(stores)
			res, err := stack.eval(corpusEval(t, tc.query))
			require.NoError(t, err)
			require.NotEmpty(t, resultSummary(res))
			require.True(t, tc.reached(res.Statistics), "query %q did not take the read path of the stack: %+v", tc.query, res.Statistics)
		})
	}
}

// requireSameReads checks that a stack read as much data for query as the reference stack did.
//
// Every stack must process the same number of lines, with three exceptions:
//   - A sharded avg runs as a sum and a count, and each reads the lines.
//   - A query that reads both stores counts the lines of a chunk that spans splitDataObjStart twice.
//   - A query that the logline index narrows skips lines.
//
// The other figures must also match when the stack read no data objects. Data objects have no chunks,
// they count the bytes of the columns they decode, and their post-filter count is the rows of the
// second read phase, which is zero for a query that decodes no line.
//
// The other statistics differ by design. Times, rates, caches and queue figures depend on the run.
// Shards, StreamFirstQueries, IntermediateSeriesPeak, the logline figures and the data object figures
// describe how a stack plans a query. TotalEntriesReturned follows from the result, which the caller
// compares, and is 0 for a scalar that the query-frontend has not turned into a series.
func requireSameReads(t *testing.T, query string, def stackDef, ref, got stats.Result) {
	t.Helper()

	readsDataObjects := got.Querier.Store.Dataobj.PrePredicateDecompressedRows > 0
	readsChunks := got.Querier.Store.TotalChunksDownloaded > 0
	hinted := got.Logline != nil && got.Logline.NarrowedRequests+got.Logline.SkippedRequests > 0
	if (def.sharded && hasAverage(t, query)) || (readsDataObjects && readsChunks) || hinted {
		return
	}

	require.Equal(t, ref.Summary.TotalLinesProcessed, got.Summary.TotalLinesProcessed, "lines processed by query %q on stack %q", query, def.name)
	if readsDataObjects {
		return
	}
	reads := func(s stats.Result) map[string]int64 {
		return map[string]int64{
			"bytes processed":                     s.Summary.TotalBytesProcessed,
			"structured metadata bytes processed": s.Summary.TotalStructuredMetadataBytesProcessed,
			"post-filter lines":                   s.Summary.TotalPostFilterLines,
			"chunk refs":                          s.Querier.Store.TotalChunksRef,
			"chunks downloaded":                   s.Querier.Store.TotalChunksDownloaded,
		}
	}
	require.Equal(t, reads(ref), reads(got), "query %q on stack %q", query, def.name)
}

// hasAverage reports whether query holds an avg or an avg_over_time.
func hasAverage(t *testing.T, query string) bool {
	t.Helper()

	expr, err := syntax.ParseExpr(query)
	require.NoError(t, err)
	found := false
	expr.Walk(func(e syntax.Expr) bool {
		switch e := e.(type) {
		case *syntax.VectorAggregationExpr:
			found = found || e.Operation == syntax.OpTypeAvg
		case *syntax.RangeAggregationExpr:
			found = found || e.Operation == syntax.OpRangeTypeAvg
		}
		return true
	})
	return found
}

// resultSummary returns the series (or streams) of res with their values, sorted, and without
// timestamps. A scalar reads as a one-point series with no labels, the shape the query-frontend codec
// gives it.
func resultSummary(res logqlmodel.Result) []string {
	var out []string
	switch data := res.Data.(type) {
	case promql.Scalar:
		out = append(out, fmt.Sprintf("{} [%.6g]", data.V))
	case promql.Vector:
		for _, s := range data {
			out = append(out, fmt.Sprintf("%s %.6g", s.Metric, s.F))
		}
	case promql.Matrix:
		for _, series := range data {
			vals := make([]string, 0, len(series.Floats))
			for _, p := range series.Floats {
				vals = append(vals, fmt.Sprintf("%.6g", p.F))
			}
			out = append(out, fmt.Sprintf("%s %v", series.Metric, vals))
		}
	case logqlmodel.Streams:
		for _, st := range data {
			lines := make([]string, 0, len(st.Entries))
			for _, en := range st.Entries {
				lines = append(lines, en.Line)
			}
			out = append(out, fmt.Sprintf("%s %q", st.Labels, lines))
		}
	default:
		out = append(out, fmt.Sprintf("%T", data))
	}
	sort.Strings(out)
	return out
}

// TestCorpusDiffers_ShouldNameValidCorpusEntries checks that every entry of corpusDiffersOnQueryFrontend
// and corpusDiffersWhenSharded is still a valid entry of the corpus.
func TestCorpusDiffers_ShouldNameValidCorpusEntries(t *testing.T) {
	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(t, err)

	valid := map[string]bool{}
	for _, e := range entries {
		valid[e.File+"/"+e.Name] = e.Valid
	}
	for _, list := range []map[string]string{corpusDiffersOnQueryFrontend, corpusDiffersWhenSharded} {
		for name, reason := range list {
			require.Truef(t, valid[name], "%s is not a valid corpus entry (reason it was listed: %s)", name, reason)
		}
	}
}

// corpusFiles returns the files of entries, in order of first appearance.
func corpusFiles(entries []corpus.Entry) []string {
	var files []string
	seen := map[string]bool{}
	for _, e := range entries {
		if !seen[e.File] {
			seen[e.File] = true
			files = append(files, e.File)
		}
	}
	return files
}

// corpusEval returns the eval that runs query: an instant query for a metric query, and a forward
// selection for a log query.
func corpusEval(t *testing.T, query string) evalCmd {
	t.Helper()

	expr, err := syntax.ParseExpr(query)
	require.NoError(t, err)
	if _, ok := expr.(syntax.SampleExpr); ok {
		return evalCmd{mode: evalInstant, ts: corpusStart + time.Minute, query: query}
	}
	return evalCmd{mode: evalSelect, start: corpusStart, end: corpusStart + time.Minute, step: time.Minute, direction: logproto.FORWARD, query: query}
}

// errorText returns the message of err without the transport wrapper and rangeBoundNanosecond, or "" for a nil err. A
// pipeline error names the first series that failed, which varies between runs, so the text stops
// before that series.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	msg := transportErrorPrefix.ReplaceAllString(err.Error(), "")
	msg = rangeBoundNanosecond.ReplaceAllString(msg, "${1}s")
	if before, _, found := strings.Cut(msg, " for resulting series"); found {
		return before
	}
	return msg
}
