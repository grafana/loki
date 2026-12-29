package corpus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParse_ReadsNameKindAndMultilineBody(t *testing.T) {
	src := "# comment\n\n" +
		"-- first valid --\n" +
		"{app=\"a\"}\n" +
		"-- second.v-2 invalid --\n" +
		"{app=\"a\"}\n" +
		" |= \"x\"\n" +
		"| json\n"

	got, err := Parse("f.logql", []byte(src))
	require.NoError(t, err)
	require.Equal(t, []Entry{
		{File: "f.logql", Name: "first", Query: `{app="a"}`, Valid: true},
		{File: "f.logql", Name: "second.v-2", Query: "{app=\"a\"}\n |= \"x\"\n| json", Valid: false},
	}, got)
}

func TestParse_QuotedBodyKeepsUnprintableBytes(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "control and high bytes",
			src:  "-- q valid quoted --\n\"a\\x00b\\r\\n\\xff\\t\"\n",
			want: "a\x00b\r\n\xff\t",
		},
		{
			name: "header-looking text inside the literal",
			src:  "-- q valid quoted --\n\"a\\n-- x valid --\\nb\"\n",
			want: "a\n-- x valid --\nb",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse("f.logql", []byte(tc.src))
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Equal(t, tc.want, got[0].Query)
		})
	}
}

func TestParse_SkipFlagCarriesReason(t *testing.T) {
	src := "-- a valid skip:string_roundtrip=\"KiB is lossy\" skip:clone_equal=\"has \\\"quotes\\\" --\" --\n{a=\"b\"}\n"
	got, err := Parse("f.logql", []byte(src))
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, map[string]string{
		PropStringRoundTrip: "KiB is lossy",
		PropCloneEqual:      `has "quotes" --`,
	}, got[0].Skips)
}

func TestParse_EmptyBodyIsAnInvalidQuery(t *testing.T) {
	got, err := Parse("f.logql", []byte("-- e invalid --\n-- f invalid --\n\n-- g invalid --"))
	require.NoError(t, err)
	require.Len(t, got, 3)
	for _, e := range got {
		require.Empty(t, e.Query)
		require.False(t, e.Valid)
	}
}

func TestParse_RejectsBadHeaders(t *testing.T) {
	tests := map[string]string{
		"unknown kind":         "-- a maybe --\nq\n",
		"missing name":         "-- valid --\nq\n",
		"unknown flag":         "-- a valid bogus --\nq\n",
		"unknown property":     "-- a valid skip:nope=\"r\" --\nq\n",
		"skip without reason":  "-- a valid skip:clone_equal --\nq\n",
		"skip with empty text": "-- a valid skip:clone_equal= --\nq\n",
		"bad name characters":  "-- a/b valid --\nq\n",
		"text before header":   "{a=\"b\"}\n-- a valid --\nq\n",
		"duplicate name":       "-- a valid --\nq\n-- a invalid --\nr\n",
		"bad quoted body":      "-- a valid quoted --\nnot quoted\n",
		"CRLF header":          "-- a valid --\r\nq\n",
		"CRLF body":            "-- a valid --\nq\r\n",
	}
	for name, src := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Parse("f.logql", []byte(src))
			require.Error(t, err)
		})
	}
}

func TestLoadDir_RejectsDuplicatesAndEmptyFiles(t *testing.T) {
	write := func(dir, name, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	t.Run("sorted by file name", func(t *testing.T) {
		dir := t.TempDir()
		write(dir, "b.logql", "-- b1 valid --\nq2\n")
		write(dir, "a.logql", "-- a1 valid --\nq1\n-- a2 valid --\nq3\n")
		write(dir, "ignored.txt", "nope")

		got, err := LoadDir(dir)
		require.NoError(t, err)
		var names []string
		for _, e := range got {
			names = append(names, e.File+":"+e.Name)
		}
		require.Equal(t, []string{"a.logql:a1", "a.logql:a2", "b.logql:b1"}, names)
	})

	tests := map[string]map[string]string{
		"duplicate name in file": {"a.logql": "-- x valid --\nq1\n-- x valid --\nq2\n"},
		"duplicate query across files": {
			"a.logql": "-- x valid --\nq\n",
			"b.logql": "-- y invalid --\nq\n",
		},
		"file without entries": {"a.logql": "# only a comment\n"},
	}
	for name, files := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for f, c := range files {
				write(dir, f, c)
			}
			_, err := LoadDir(dir)
			require.Error(t, err)
		})
	}
}

func TestLoadDir_NamesTheDirectoryWhenThereAreNoFiles(t *testing.T) {
	dir := t.TempDir()
	_, err := LoadDir(dir)
	require.ErrorContains(t, err, dir)
}

func TestParse_AcceptsNarrowPropertySkips(t *testing.T) {
	src := "-- a valid skip:pretty_roundtrip_narrow=\"r1\" skip:pretty_idempotent_narrow=\"r2\" --\n{a=\"b\"}\n"
	got, err := Parse("f.logql", []byte(src))
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		PropPrettyRoundTripNarrow:  "r1",
		PropPrettyIdempotentNarrow: "r2",
	}, got[0].Skips)
}

func TestDefaultDir_PointsAtSyntaxTestdata(t *testing.T) {
	dir := DefaultDir()
	require.True(t, filepath.IsAbs(dir))
	require.True(t, strings.HasSuffix(filepath.ToSlash(dir), "pkg/logql/syntax/testdata/corpus"), dir)
}
