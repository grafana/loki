package logline

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"
)

// TestExtractorForVersion_V4NumericRule verifies that the v4 extractor is wired
// and differs from v3 in the intended way: an all-digit 6-gram is not indexed, a
// 9-digit run yields a numeric term, and ordinary text is untouched.
func TestExtractorForVersion_V4NumericRule(t *testing.T) {
	v3fn, err := ExtractorForVersion("v3")
	require.NoError(t, err)
	v4fn, err := ExtractorForVersion("v4")
	require.NoError(t, err)

	// A short numeric needle is indexed by v3 and produces nothing under v4,
	// which is what makes the query fall through to Loki instead of narrowing on
	// a saturated term.
	require.NotEmpty(t, v3fn(6, "471853", nil, nil, nil))
	require.Empty(t, v4fn(6, "471853", nil, nil, nil))

	// A 9-digit needle is served by v4.
	require.NotEmpty(t, v4fn(6, "385634291", nil, nil, nil))

	// Ordinary text is identical.
	require.Equal(t, v3fn(6, "abcdefgh", nil, nil, nil), v4fn(6, "abcdefgh", nil, nil, nil))
}

// TestExtractorForVersion_AllVersions verifies that the shim returns a
// working extractor for every supported version.
func TestExtractorForVersion_AllVersions(t *testing.T) {
	for _, v := range AllVersions() {
		t.Run(v, func(t *testing.T) {
			fn, err := ExtractorForVersion(v)
			require.NoError(t, err)
			require.NotNil(t, fn)

			out := fn(6, "abcdefg", nil, nil, nil)
			require.NotEmpty(t, out, "extractor must produce ngrams for non-empty input")
		})
	}
}

func TestExtractorForVersion_UnknownVersionReturnsError(t *testing.T) {
	fn, err := ExtractorForVersion("v99")
	require.Error(t, err)
	require.Nil(t, fn)
	require.Contains(t, err.Error(), "v99")
}

// TestFormatterForVersion_AllVersions verifies that every version an extractor
// is registered for also has a formatter. They are two halves of one contract:
// a key emitted by one version's extractor is only meaningful when rendered by
// the same version's formatter.
func TestFormatterForVersion_AllVersions(t *testing.T) {
	for _, v := range AllVersions() {
		t.Run(v, func(t *testing.T) {
			extract, err := ExtractorForVersion(v)
			require.NoError(t, err)
			format, err := FormatterForVersion(v)
			require.NoError(t, err)
			require.NotNil(t, format)

			// A text gram is the ngram-length prefix of the key under every version.
			keys := extract(6, "abcdefg", nil, nil, nil)
			require.NotEmpty(t, keys)
			require.Equal(t, "ABCDEF", format(keys[0], 6))
		})
	}
}

// TestFormatterForVersion_V4PacksNumericWhole verifies that a v4 numeric key is
// rendered whole rather than sliced to the ngram length, which would cut off
// the low bytes of the packed value.
func TestFormatterForVersion_V4PacksNumericWhole(t *testing.T) {
	extract, err := ExtractorForVersion("v4")
	require.NoError(t, err)
	format, err := FormatterForVersion("v4")
	require.NoError(t, err)

	keys := extract(6, "385634291", nil, nil, nil)
	require.Len(t, keys, 1)

	term := format(keys[0], 6)
	require.Len(t, term, 8)
	require.Equal(t, string(keys[0][:]), term)

	// The term is the same at any ngram length, so a numeric lookup does not
	// depend on how the deployment configured -logline-index.ngram-length.
	require.Equal(t, term, format(keys[0], 8))
}

func TestFormatterForVersion_UnknownVersionReturnsError(t *testing.T) {
	format, err := FormatterForVersion("v99")
	require.Error(t, err)
	require.Nil(t, format)
	require.Contains(t, err.Error(), "v99")
}

func TestExtractorForVersion_V5CaseFolding(t *testing.T) {
	v3fn, err := ExtractorForVersion("v3")
	require.NoError(t, err)
	v4fn, err := ExtractorForVersion("v4")
	require.NoError(t, err)
	v5fn, err := ExtractorForVersion("v5")
	require.NoError(t, err)

	for _, pair := range []struct {
		folded string
		ascii  string
	}{
		{"x\u0130stan", "xIstan"},
		{"x\u0131stan", "xIstan"},
		{"\u017Ftreet", "Street"},
		{"\u212Aelvin", "Kelvin"},
	} {
		require.Empty(t, v3fn(6, pair.folded, nil, nil, nil), pair.folded)
		require.Empty(t, v4fn(6, pair.folded, nil, nil, nil), pair.folded)
		require.Equal(t, v5fn(6, pair.ascii, nil, nil, nil), v5fn(6, pair.folded, nil, nil, nil), pair.folded)
	}
}

var benchSink int

func BenchmarkExtractFeatures(b *testing.B) {
	cases := []struct {
		name   string
		line   string
		sm     push.LabelsAdapter
		labels []string
	}{
		{
			name: "ascii_logfmt",
			line: `level=info ts=2026-08-12T12:39:34.933471853Z caller=engine.go:214 tenant=836243 traceID=7f03adbc91acfb6810973856c4072fc4 msg="request completed successfully" status=200 duration=14.823ms`,
		},
		{
			name: "ascii_json",
			line: `{"level":"info","ts":"2026-08-12T12:39:34.933471853Z","caller":"http.go:88","method":"GET","path":"/api/v1/query_range","status":200,"bytes":184920193,"msg":"handled query request"}`,
		},
		{
			name: "with_sm_and_labels",
			line: `level=warn caller=querier.go:92 msg="slow chunk fetch" org_id=29481 duration=812.4ms`,
			sm: push.LabelsAdapter{
				{Name: "trace_id", Value: "7f03adbc91acfb6810973856c4072fc4"},
				{Name: "span_id", Value: "27085f823edc762c"},
			},
			labels: []string{"loki-prod-001", "querier", "us-central1"},
		},
		{
			name: "utf8_non_folding",
			line: `level=info user=café region=Ābc-žxy quote=“price=€100” msg="リクエスト完了" id=1779629282473030489`,
		},
		{
			name: "utf8_fold_runes",
			line: `level=info user=xİstanbul_xıstanbul msg="databaſe timeout at 300Kelvin" id=1779629282473030489`,
		},
	}

	for _, tc := range cases {
		totalBytes := int64(len(tc.line))
		for _, lbl := range tc.sm {
			totalBytes += int64(len(lbl.Value))
		}
		for _, v := range tc.labels {
			totalBytes += int64(len(v))
		}

		for _, version := range []string{"v4", "v5"} {
			extract, err := ExtractorForVersion(version)
			require.NoError(b, err)

			b.Run(tc.name+"/"+version, func(b *testing.B) {
				ngrams := make([][8]byte, 0, 256)
				ngrams = extract(6, tc.line, tc.sm, tc.labels, ngrams[:0])
				b.ReportAllocs()
				b.SetBytes(totalBytes)
				b.ResetTimer()
				for range b.N {
					ngrams = extract(6, tc.line, tc.sm, tc.labels, ngrams[:0])
				}
				benchSink = len(ngrams)
			})
		}
	}
}
