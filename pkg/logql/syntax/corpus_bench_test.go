package syntax

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/internal/corpus"
)

// BenchmarkParseExpr_Corpus measures ParseExpr on each query of the perf
// corpus file, the queries TestCorpus_PerfQueriesStayWithinAllocationBudget
// guards. GCs/1000op tracks the memory regression fixed in PR #27311.
func BenchmarkParseExpr_Corpus(b *testing.B) {
	for _, e := range corpusFile(b, "perf") {
		if !e.Valid {
			continue
		}
		query := e.Query
		b.Run(e.File[:len(e.File)-len(".logql")]+"/"+e.Name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(query)))
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for b.Loop() {
				if _, err := ParseExpr(query); err != nil {
					b.Fatal(err)
				}
			}
			runtime.ReadMemStats(&after)
			b.ReportMetric(float64(after.NumGC-before.NumGC)*1000/float64(b.N), "GCs/1000op")
		})
	}
}

// BenchmarkParseExpr_CorpusAll parses every valid corpus query once per
// operation, one sub-benchmark per theme file, so that a lexer or parser
// change shows its effect across the whole corpus. Invalid entries are left
// out because error paths allocate differently.
func BenchmarkParseExpr_CorpusAll(b *testing.B) {
	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(b, err)

	var files []string
	byFile := map[string][]string{}
	for _, e := range entries {
		if !e.Valid {
			continue
		}
		if _, ok := byFile[e.File]; !ok {
			files = append(files, e.File)
		}
		byFile[e.File] = append(byFile[e.File], e.Query)
	}

	for _, file := range files {
		queries := byFile[file]
		var size int64
		for _, q := range queries {
			size += int64(len(q))
		}
		b.Run(file[:len(file)-len(".logql")], func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(size)
			for b.Loop() {
				for _, q := range queries {
					if _, err := ParseExpr(q); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
