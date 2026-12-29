package syntax

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/internal/corpus"
)

func loadCorpus(t *testing.T) []corpus.Entry {
	t.Helper()
	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	return entries
}

func TestCorpus_ValidityMatchesDeclaration(t *testing.T) {
	for _, e := range loadCorpus(t) {
		t.Run(e.File+"/"+e.Name, func(t *testing.T) {
			_, err := ParseExpr(e.Query)
			if e.Valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// corpusSections builds the golden sections for each corpus file, keyed by file
// name, in the order LoadDir returns them.
func corpusSections(t *testing.T, entries []corpus.Entry) (files []string, sections map[string][]corpus.Section) {
	t.Helper()
	sections = map[string][]corpus.Section{}
	for _, e := range entries {
		if _, ok := sections[e.File]; !ok {
			files = append(files, e.File)
		}
		body := "tokens:\n"
		if toks := dumpTokens(e.Query); toks != "" {
			body += toks + "\n"
		}
		body += "result:\n" + dumpResult(e.Query)
		if e.Valid {
			expr, err := ParseExpr(e.Query)
			require.NoError(t, err)
			body += "\npretty:\n" + dumpPretty(expr)
		}
		sections[e.File] = append(sections[e.File], corpus.Section{Name: e.Name, Body: body})
	}
	return files, sections
}

func TestCorpus_Golden(t *testing.T) {
	files, sections := corpusSections(t, loadCorpus(t))
	for _, file := range files {
		golden := filepath.Join(corpus.DefaultDir(), strings.TrimSuffix(file, ".logql")+".golden")
		corpus.CheckGolden(t, golden, sections[file])
	}
}

func TestCorpus_GoldenIsDeterministic(t *testing.T) {
	entries := loadCorpus(t)
	files1, sections1 := corpusSections(t, entries)
	files2, sections2 := corpusSections(t, entries)
	require.Equal(t, files1, files2)
	require.Equal(t, sections1, sections2)
}
