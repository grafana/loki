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
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

// corpusDiffersOnQueryFrontend names the valid corpus entries, as "<file>/<name>", that end
// differently on the query-frontend stack, with the reason. The query-frontend serialises a log
// selector into the query plan as its String() output, and the querier parses it back, so a query
// whose String() does not parse fails there, and one whose String() prints another value returns
// another result. The direct stack runs them as written.
var corpusDiffersOnQueryFrontend = map[string]string{
	"lexer.logql/app_a_logfmt_d_0kb":                   "String prints a zero byte size as 0B, which the lexer reads as a binary literal prefix and rejects",
	"lexer.logql/app_a_logfmt_d_18446744073709551615b": "String prints the size as 18EB, which the lexer reads as a float exponent with no digits",
	"lexer.logql/app_a_logfmt_d_1_5kib":                "String prints 1.5KiB as 1.5KB, which is 1500 bytes and not 1536",
	"lexer.logql/app_a_logfmt_d_1_5ki":                 "String prints 1.5Ki as 1.5KB, which is 1500 bytes and not 1536",
}

// transportErrorPrefix is the wrapper the query-frontend response codec puts around the error of a
// failed query. The direct stack returns the error unwrapped. The test strips the prefix, so it
// ignores the gRPC code number.
var transportErrorPrefix = regexp.MustCompile(`^rpc error: code = Code\(\d+\) desc = `)

// maxCorpusFailures is the number of failing queries after which the corpus test stops running
// queries. A failing query-frontend query retries for about 44s, so a broad regression would
// otherwise run for hours.
const maxCorpusFailures = 3

// corpusStreams are the streams the corpus queries run over. They carry the labels, and logfmt
// lines, that many corpus queries select and parse, so the stacks return results to compare.
func corpusStreams() []logproto.Stream {
	line := func(sec int, msg string) push.Entry {
		return push.Entry{Timestamp: epoch.Add(time.Duration(sec) * time.Second), Line: msg}
	}
	return []logproto.Stream{
		{Labels: `{app="a", level="info"}`, Entries: []push.Entry{line(10, `level=info msg="ok" d=5 foo=bar`), line(20, `level=info msg="done" d=1500 foo=baz`), line(30, `level=info msg="error" d=7`)}},
		{Labels: `{app="b", level="error"}`, Entries: []push.Entry{line(15, `level=error msg="failed" d=2`), line(40, `level=error msg="failed again" d=9`)}},
		{Labels: `{foo="bar", job="mysql", app="foo"}`, Entries: []push.Entry{line(5, `bar buzz 200 GET`), line(25, `bar buzz 500 POST`)}},
	}
}

// TestCorpus_ShouldEndTheSameWayOnDirectAndQueryFrontendStacks runs every valid corpus query over a few streams, on
// the direct stack and on the query-frontend stack with and without sharding, all timestamp-first.
// The stream-first and dataobj stacks of stackDefs are not run. Metric queries run as an instant
// query and log queries as a selection.
//
// The query-frontend stack without sharding must end exactly as the direct stack does: both fail
// with the same error, or both succeed with the same series (or log lines) and values. The one with
// sharding must only succeed or fail as the direct stack does, because the shard mapper rounds a
// time range that an error then names, and a sharded sum may differ in the last digits.
//
// The test catches a query-frontend rewrite that makes a query fail to serialise, re-parse, plan or
// enqueue, and one that changes the series or values of a result over these streams. It cannot
// catch a change that shows only on data the streams lack. Rewrites carried as AST in the plan, for
// example BinOpExpr, vector aggregations and range aggregations, are invisible to this test: String()
// regressions only surface for log selectors and stages.
func TestCorpus_ShouldEndTheSameWayOnDirectAndQueryFrontendStacks(t *testing.T) {
	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(t, err)

	stores := newScriptStores(t)
	stores.setStreams(corpusStreams())

	direct := newDirectTimestampFirstStack(t, "direct")
	direct.setStores(stores)
	queryFrontend, err := newQueryFrontendTimestampFirstStack(t, "query-frontend")
	require.NoError(t, err)
	queryFrontend.setStores(stores)
	sharded, err := newQueryFrontendTimestampFirstStack(t, "query-frontend with sharding", withQuerySharding())
	require.NoError(t, err)
	sharded.setStores(stores)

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
					directRes, directErr := direct.eval(cmd)
					frontendRes, frontendErr := queryFrontend.eval(cmd)

					// An allowlisted query must still end differently on the query-frontend than on the
					// direct stack, which runs it.
					if reason, ok := corpusDiffersOnQueryFrontend[e.File+"/"+e.Name]; ok {
						require.NoError(t, directErr, "the direct stack runs the query")
						differs := frontendErr != nil || !slices.Equal(resultSummary(directRes), resultSummary(frontendRes))
						require.True(t, differs, "the query-frontend stack now ends as the direct stack does (%s): remove the entry from the allowlist", reason)
						return
					}

					_, shardedErr := sharded.eval(cmd)
					require.Equal(t, errorText(directErr), errorText(frontendErr), "query %q", e.Query)
					require.Equal(t, directErr == nil, shardedErr == nil, "query %q on the sharded stack: direct error %v, sharded error %v", e.Query, directErr, shardedErr)
					if directErr == nil {
						require.Equal(t, resultSummary(directRes), resultSummary(frontendRes), "query %q", e.Query)
					}
				})
			}
		})
	}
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

// TestCorpusDiffersOnQueryFrontend_ShouldNameValidCorpusEntries checks that every entry of the
// list is still a valid entry of the corpus.
func TestCorpusDiffersOnQueryFrontend_ShouldNameValidCorpusEntries(t *testing.T) {
	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(t, err)

	valid := map[string]bool{}
	for _, e := range entries {
		valid[e.File+"/"+e.Name] = e.Valid
	}
	for name, reason := range corpusDiffersOnQueryFrontend {
		require.Truef(t, valid[name], "%s is not a valid corpus entry (reason it was listed: %s)", name, reason)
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
		return evalCmd{mode: evalInstant, ts: time.Minute, query: query}
	}
	return evalCmd{mode: evalSelect, start: 0, end: time.Minute, step: time.Minute, direction: logproto.FORWARD, query: query}
}

// errorText returns the message of err without the transport wrapper, or "" for a nil err. A
// pipeline error names the first series that failed, which varies between runs, so the text stops
// before that series.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	msg := transportErrorPrefix.ReplaceAllString(err.Error(), "")
	if before, _, found := strings.Cut(msg, " for resulting series"); found {
		return before
	}
	return msg
}
