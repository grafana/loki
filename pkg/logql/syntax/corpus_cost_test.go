package syntax

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/internal/corpus"
)

// corpusFile returns the entries of the corpus theme file NAME.logql.
func corpusFile(t testing.TB, name string) []corpus.Entry {
	t.Helper()
	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(t, err)
	var out []corpus.Entry
	for _, e := range entries {
		if e.File == name+".logql" {
			out = append(out, e)
		}
	}
	require.NotEmpty(t, out, "corpus file %s.logql has no entries", name)
	return out
}

// parseCost is the allocation cost of one ParseExpr call.
type parseCost struct {
	allocs float64 // heap allocations
	bytes  uint64  // heap bytes
}

// measureParseCost measures ParseExpr on query. It takes the minimum of
// several measurements, so that a stray GC or a goroutine from another test
// does not inflate the result.
func measureParseCost(t testing.TB, query string) parseCost {
	t.Helper()
	const (
		attempts = 3
		runs     = 100
	)
	parse := func() {
		_, err := ParseExpr(query)
		require.NoError(t, err)
	}
	parse() // fill the lexer pool

	var best parseCost
	for i := range attempts {
		allocs := testing.AllocsPerRun(runs, parse)

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range runs {
			parse()
		}
		runtime.ReadMemStats(&after)
		bytes := (after.TotalAlloc - before.TotalAlloc) / runs

		if i == 0 || allocs < best.allocs {
			best.allocs = allocs
		}
		if i == 0 || bytes < best.bytes {
			best.bytes = bytes
		}
	}
	return best
}

// perfBudgets holds the limits for the `perf` corpus entries: about 5x the
// values measured on the fixed lexer (PR #27311), rounded up. Before that fix,
// each token copied the 128KB Scanner, which cost about 700KB per parse of
// `rate`. Every bytes limit stays under 64KB, so a single Scanner copy per
// parse fails the test.
//
// Measured (allocs, bytes per parse):
//
//	rate                         35     2171
//	error_ratio                  50     2531
//	quantile                     45    20723
//	flag_bytes                   32      603
//	pipeline_heavy              139     6376
//	deeply_nested_binary        208    25286
//	labels_named_like_functions 107     3811
//
// The bytes limits for quantile and deeply_nested_binary are capped at 60000,
// about 3x and 2.4x the measured values, to stay below 64KB.
var perfBudgets = map[string]parseCost{
	"rate":                        {allocs: 200, bytes: 11000},
	"error_ratio":                 {allocs: 250, bytes: 13000},
	"quantile":                    {allocs: 250, bytes: 60000},
	"flag_bytes":                  {allocs: 200, bytes: 3000},
	"pipeline_heavy":              {allocs: 700, bytes: 32000},
	"deeply_nested_binary":        {allocs: 1100, bytes: 60000},
	"labels_named_like_functions": {allocs: 550, bytes: 20000},
}

func TestCorpus_PerfQueriesStayWithinAllocationBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector inflates allocations beyond the budgets")
	}
	entries := corpusFile(t, "perf")
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name] = true
	}
	for name := range perfBudgets {
		require.True(t, names[name], "perfBudgets has %q, which is not a perf entry", name)
	}
	for _, e := range entries {
		t.Run(e.Name, func(t *testing.T) {
			budget, ok := perfBudgets[e.Name]
			if !ok {
				t.Fatalf("no budget for perf entry %q; measured %+v", e.Name, measureParseCost(t, e.Query))
			}
			require.Less(t, budget.bytes, uint64(64<<10), "budget must stay below one Scanner copy")

			got := measureParseCost(t, e.Query)
			require.LessOrEqual(t, got.allocs, budget.allocs,
				"allocations per parse: measured %v, budget %v", got.allocs, budget.allocs)
			require.LessOrEqual(t, got.bytes, budget.bytes,
				"bytes per parse: measured %d, budget %d", got.bytes, budget.bytes)
		})
	}
}

// TestParseExpr_AllocationsGrowLinearlyWithFilterCount detects quadratic
// look-ahead growth only. The budget test covers the constant-factor Scanner copy.
func TestParseExpr_AllocationsGrowLinearlyWithFilterCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query func(n int) string
	}{
		{
			name: "line_filters",
			query: func(n int) string {
				return `{app="a"}` + strings.Repeat(` |= "x"`, n)
			},
		},
		{
			name: "labels_named_like_functions",
			query: func(n int) string {
				return labelsNamedLikeFunctionQuery("ip", n)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			small := measureParseCost(t, tc.query(50))
			large := measureParseCost(t, tc.query(200))
			t.Logf("N=50: %+v, N=200: %+v", small, large)

			require.Less(t, large.allocs, 5*small.allocs,
				fmt.Sprintf("allocations: N=200 measured %v, N=50 measured %v", large.allocs, small.allocs))
			require.Less(t, large.bytes, 5*small.bytes,
				fmt.Sprintf("bytes: N=200 measured %d, N=50 measured %d", large.bytes, small.bytes))
		})
	}
}
