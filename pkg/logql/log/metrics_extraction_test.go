package log

import (
	"math"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
)

func Test_labelSampleExtractor_Extract(t *testing.T) {
	tests := []struct {
		name               string
		ex                 SampleExtractor
		in                 labels.Labels
		structuredMetadata labels.Labels
		want               float64
		wantLbs            labels.Labels
		wantOk             bool
		line               string
	}{
		{
			name: "convert float",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, nil, false, false, nil, NoopStage,
			)),
			in:      labels.FromStrings("foo", "15.0"),
			want:    15,
			wantLbs: labels.EmptyLabels(),
			wantOk:  true,
		},
		{
			name: "convert float as vector with no grouping",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, nil, false, true, nil, NoopStage,
			)),
			in:      labels.FromStrings("foo", "15.0", "bar", "buzz"),
			want:    15,
			wantLbs: labels.EmptyLabels(),
			wantOk:  true,
		},
		{
			name: "convert float without",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, []string{"bar", "buzz"}, true, false, nil, NoopStage,
			)),
			in: labels.FromStrings("foo", "10",
				"bar", "foo",
				"buzz", "blip",
				"namespace", "dev",
			),
			want:    10,
			wantLbs: labels.FromStrings("namespace", "dev"),
			wantOk:  true,
		},
		{
			name: "convert float with",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in: labels.FromStrings("foo", "0.6",
				"bar", "foo",
				"buzz", "blip",
				"namespace", "dev",
			),
			want: 0.6,
			wantLbs: labels.FromStrings("bar", "foo",
				"buzz", "blip",
			),
			wantOk: true,
		},
		{
			name: "convert float with structured metadata",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, nil, false, false, nil, NoopStage,
			)),
			in:                 labels.EmptyLabels(),
			structuredMetadata: labels.FromStrings("foo", "15.0"),
			want:               15,
			wantLbs:            labels.EmptyLabels(),
			wantOk:             true,
		},
		{
			name: "convert float as vector with structured metadata with no grouping",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, nil, false, true, nil, NoopStage,
			)),
			in:                 labels.FromStrings("bar", "buzz"),
			structuredMetadata: labels.FromStrings("foo", "15.0", "buzz", "blip"),
			want:               15,
			wantLbs:            labels.EmptyLabels(),
			wantOk:             true,
		},
		{
			name: "convert float with structured metadata and grouping",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in:                 labels.FromStrings("bar", "buzz", "namespace", "dev"),
			structuredMetadata: labels.FromStrings("foo", "15.0", "buzz", "blip"),
			want:               15,
			wantLbs:            labels.FromStrings("bar", "buzz", "buzz", "blip"),
			wantOk:             true,
		},
		{
			name: "convert float with structured metadata and grouping without",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, []string{"bar", "buzz"}, true, false, nil, NoopStage,
			)),
			in:                 labels.FromStrings("bar", "buzz", "namespace", "dev"),
			structuredMetadata: labels.FromStrings("foo", "15.0", "buzz", "blip"),
			want:               15,
			wantLbs:            labels.FromStrings("namespace", "dev"),
			wantOk:             true,
		},
		{
			name: "convert duration with",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertDuration, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in: labels.FromStrings("foo", "500ms",
				"bar", "foo",
				"buzz", "blip",
				"namespace", "dev",
			),
			want: 0.5,
			wantLbs: labels.FromStrings("bar", "foo",
				"buzz", "blip",
			),
			wantOk: true,
		},
		{
			name: "convert duration with structured metadata",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertDuration, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in: labels.FromStrings(
				"bar", "foo",
				"namespace", "dev",
			),
			structuredMetadata: labels.FromStrings("foo", "500ms", "buzz", "blip"),
			want:               0.5,
			wantLbs: labels.FromStrings("bar", "foo",
				"buzz", "blip",
			),
			wantOk: true,
		},
		{
			name: "convert bytes",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertBytes, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in: labels.FromStrings("foo", "13 MiB",
				"bar", "foo",
				"buzz", "blip",
				"namespace", "dev",
			),
			want: 13 * 1024 * 1024,
			wantLbs: labels.FromStrings("bar", "foo",
				"buzz", "blip",
			),
			wantOk: true,
		},
		{
			name: "convert bytes without spaces",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertBytes, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in: labels.FromStrings("foo", "13MiB",
				"bar", "foo",
				"buzz", "blip",
				"namespace", "dev",
			),
			want: 13 * 1024 * 1024,
			wantLbs: labels.FromStrings("bar", "foo",
				"buzz", "blip",
			),
			wantOk: true,
		},
		{
			name: "convert bytes with structured metadata",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertBytes, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in: labels.FromStrings(
				"bar", "foo",
				"namespace", "dev",
			),
			structuredMetadata: labels.FromStrings("foo", "13 MiB", "buzz", "blip"),
			want:               13 * 1024 * 1024,
			wantLbs: labels.FromStrings("bar", "foo",
				"buzz", "blip",
			),
			wantOk: true,
		},
		{
			name: "not convertable",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in: labels.FromStrings("foo", "not_a_number",
				"bar", "foo",
			),
			wantLbs: labels.FromStrings("__error__", "SampleExtractionErr",
				"__error_details__", "strconv.ParseFloat: parsing \"not_a_number\": invalid syntax",
				"bar", "foo",
			),
			wantOk: true,
		},
		{
			name: "not convertable with structured metadata",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertFloat, []string{"bar", "buzz"}, false, false, nil, NoopStage,
			)),
			in:                 labels.FromStrings("bar", "foo"),
			structuredMetadata: labels.FromStrings("foo", "not_a_number"),
			wantLbs: labels.FromStrings("__error__", "SampleExtractionErr",
				"__error_details__", "strconv.ParseFloat: parsing \"not_a_number\": invalid syntax",
				"bar", "foo",
			),
			wantOk: true,
		},
		{
			name: "dynamic label, convert duration",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertDuration, []string{"bar", "buzz"}, false, false, []Stage{NewLogfmtParser(false, false)}, NoopStage,
			)),
			in:      labels.FromStrings("bar", "foo"),
			want:    0.1234,
			wantLbs: labels.FromStrings("bar", "foo"),
			wantOk:  true,
			line:    "foo=123.4ms",
		},
		{
			name: "dynamic label, not convertable",
			ex: mustSampleExtractor(LabelExtractorWithStages(
				"foo", ConvertDuration, []string{"bar", "buzz"}, false, false, []Stage{NewLogfmtParser(false, false)}, NoopStage,
			)),
			in: labels.FromStrings("bar", "foo"),
			wantLbs: labels.FromStrings("__error__", "SampleExtractionErr",
				"__error_details__", "time: invalid duration \"not_a_number\"",
				"bar", "foo",
			),
			wantOk: true,
			line:   "foo=not_a_number",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sample, ok := tt.ex.ForStream(tt.in).Process(0, UnsafeBytes{UnsafeData: []byte(tt.line)}, UnsafeLabels{UnsafeData: tt.structuredMetadata})
			require.Equal(t, tt.wantOk, ok)
			if ok {
				require.Equal(t, tt.want, sample.Value)
				require.Equal(t, tt.wantLbs, sample.Labels.Labels())
			}

			sample, ok = tt.ex.ForStream(tt.in).ProcessString(0, tt.line, UnsafeLabels{UnsafeData: tt.structuredMetadata})
			require.Equal(t, tt.wantOk, ok)
			if ok {
				require.Equal(t, tt.want, sample.Value)
				require.Equal(t, tt.wantLbs, sample.Labels.Labels())
			}
		})
	}
}

func Test_Extract_ExpectedLabels(t *testing.T) {
	ex := mustSampleExtractor(LabelExtractorWithStages("duration", ConvertDuration, []string{"foo"}, false, false, []Stage{NewJSONParser(false)}, NoopStage))

	sample, ok := ex.ForStream(labels.FromStrings("bar", "foo")).ProcessString(0, `{"duration":"20ms","foo":"json"}`, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
	require.True(t, ok)
	require.Equal(t, (20 * time.Millisecond).Seconds(), sample.Value)
	require.Equal(t, labels.FromStrings("foo", "json"), sample.Labels.Labels())

}

func TestLabelExtractorWithStages(t *testing.T) {
	// A helper type to check if particular logline should be skipped
	// during `ProcessLine` or got correct sample value extracted.
	type checkLine struct {
		logLine string
		skip    bool
		sample  float64
	}

	tests := []struct {
		name       string
		extractor  SampleExtractor
		checkLines []checkLine
		shouldFail bool
	}{
		{
			name: "with just logfmt and stringlabelfilter",
			// {foo="bar"} | logfmt | subqueries != "0" (note: "0", a stringlabelfilter)
			extractor: mustSampleExtractor(
				LabelExtractorWithStages("subqueries", ConvertFloat, []string{"foo"}, false, false, []Stage{NewLogfmtParser(false, false), NewStringLabelFilter(labels.MustNewMatcher(labels.MatchNotEqual, "subqueries", "0"))}, NoopStage),
			),
			checkLines: []checkLine{
				{logLine: "msg=hello subqueries=5", skip: false, sample: 5},
				{logLine: "msg=hello subqueries=0", skip: true},
				{logLine: "msg=hello ", skip: true}, // log lines doesn't contain the `subqueries` label
			},
		},
		{
			name: "with just logfmt and numeric labelfilter",
			// {foo="bar"} | logfmt | subqueries != 0 (note: "0", a numericLabelFilter)
			extractor: mustSampleExtractor(
				LabelExtractorWithStages("subqueries", ConvertFloat, []string{"foo"}, false, false, []Stage{NewLogfmtParser(false, false), NewNumericLabelFilter(LabelFilterNotEqual, "subqueries", 0)}, NoopStage),
			),
			checkLines: []checkLine{
				{logLine: "msg=hello subqueries=5", skip: false, sample: 5},
				{logLine: "msg=hello subqueries=0", skip: true},
				{logLine: "msg=hello ", skip: true}, // log lines doesn't contain the `subqueries` label
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, line := range tc.checkLines {
				sample, ok := tc.extractor.ForStream(labels.FromStrings("bar", "foo")).ProcessString(0, line.logLine, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
				skipped := !ok
				assert.Equal(t, line.skip, skipped, "line", line.logLine)
				if !skipped {
					assert.Equal(t, line.sample, sample.Value)

					// lbs shouldn't have __error__ = SampleExtractionError
					assert.Empty(t, sample.Labels.Labels())
					continue
				}

				assert.Equal(t, ExtractedSample{}, sample, "line", line.logLine)
			}
		})
	}

	t.Run("a label filter before the parser does not make the parser read past the unwrapped label", func(t *testing.T) {
		pre := Stages{
			NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "detected_level", "error")),
			NewJSONParser(false),
		}
		ex := mustSampleExtractor(LabelExtractorWithStages("x", ConvertFloat, nil, false, true, pre, NoopStage))

		sample, ok := ex.ForStream(labels.FromStrings("bar", "foo")).
			Process(0, UnsafeBytes{UnsafeData: []byte(`{"x":"1.5","y":{"z":`)}, UnsafeLabels{UnsafeData: labels.FromStrings("detected_level", "error")})
		require.True(t, ok)
		require.Equal(t, 1.5, sample.Value)
		require.Empty(t, sample.Labels.Labels())
	})

	t.Run("a post filter makes the parser extract the label it reads", func(t *testing.T) {
		pre := Stages{
			NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "detected_level", "error")),
			NewJSONParser(false),
		}
		postFilter := NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "level", "error"))
		sse := mustSampleExtractor(LabelExtractorWithStages("x", ConvertFloat, nil, false, true, pre, postFilter)).
			ForStream(labels.FromStrings("bar", "foo"))
		metadata := UnsafeLabels{UnsafeData: labels.FromStrings("detected_level", "error")}

		_, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte(`{"x":"1.5","level":"error"}`)}, metadata)
		require.True(t, ok)
		_, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte(`{"x":"1.5","level":"info"}`)}, metadata)
		require.False(t, ok)
	})
}

func TestDistinctValueSampleExtractor(t *testing.T) {
	ex, err := NewDistinctValueSampleExtractor("mac", nil, []string{"version"}, false, false)
	require.NoError(t, err)

	t.Run("hashes distinct values and groups labels", func(t *testing.T) {
		sample, ok := ex.ForStream(labels.FromStrings("mac", "aa:bb", "version", "1", "extra", "x")).
			Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, labels.FromStrings("version", "1"), sample.Labels.Labels())
		require.Equal(t, xxhash.Sum64String("aa:bb"), math.Float64bits(sample.Value))
	})

	t.Run("skips missing values", func(t *testing.T) {
		_, ok := ex.ForStream(labels.FromStrings("version", "1")).
			Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.False(t, ok)
	})

	t.Run("reads structured metadata", func(t *testing.T) {
		sample, ok := ex.ForStream(labels.FromStrings("version", "2")).
			Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.FromStrings("mac", "cc:dd")})
		require.True(t, ok)
		require.Equal(t, xxhash.Sum64String("cc:dd"), math.Float64bits(sample.Value))
	})

	t.Run("a label filter before the parser does not make the parser report its error", func(t *testing.T) {
		stages := []Stage{
			NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "detected_level", "error")),
			NewJSONParser(false),
		}
		ex, err := NewDistinctValueSampleExtractor("x", stages, nil, false, true)
		require.NoError(t, err)

		sample, ok := ex.ForStream(labels.FromStrings("version", "1")).
			Process(0, UnsafeBytes{UnsafeData: []byte(`{"x":"v","y":{"z":`)}, UnsafeLabels{UnsafeData: labels.FromStrings("detected_level", "error")})
		require.True(t, ok)
		require.Equal(t, xxhash.Sum64String("v"), math.Float64bits(sample.Value))
		require.Empty(t, sample.Labels.Labels())
	})
}

func TestNewDistinctValueSampleExtractorDoesNotMutateGroups(t *testing.T) {
	groups := []string{"version", "region"}
	_, err := NewDistinctValueSampleExtractor("mac", nil, groups, false, false)
	require.NoError(t, err)
	require.Equal(t, []string{"version", "region"}, groups)
}

func TestNewDistinctValueSampleExtractorAllowsEmptyGroups(t *testing.T) {
	t.Run("keeps stream labels minus the counted field when grouping is omitted", func(t *testing.T) {
		ex, err := NewDistinctValueSampleExtractor("mac", nil, []string{"mac"}, true, false)
		require.NoError(t, err)

		sample, ok := ex.ForStream(labels.FromStrings("mac", "aa:bb", "job", "devices", "version", "1")).
			Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, xxhash.Sum64String("aa:bb"), math.Float64bits(sample.Value))
		require.Equal(t, labels.FromStrings("job", "devices", "version", "1"), sample.Labels.Labels())
	})

	t.Run("strips labels for by ()", func(t *testing.T) {
		ex, err := NewDistinctValueSampleExtractor("mac", nil, nil, false, true)
		require.NoError(t, err)

		sample, ok := ex.ForStream(labels.FromStrings("mac", "aa:bb", "version", "1")).
			Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, xxhash.Sum64String("aa:bb"), math.Float64bits(sample.Value))
		require.Equal(t, labels.EmptyLabels(), sample.Labels.Labels())
	})
}

func mustSampleExtractor(ex SampleExtractor, err error) SampleExtractor {
	if err != nil {
		panic(err)
	}
	return ex
}

func TestNewLineSampleExtractor(t *testing.T) {
	se, err := NewLineSampleExtractor(CountExtractor, nil, nil, false, false)
	require.NoError(t, err)

	lbs := labels.FromStrings("namespace", "dev",
		"cluster", "us-central1",
	)

	sse := se.ForStream(lbs)
	sample, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte(`foo`)}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
	require.True(t, ok)
	require.Equal(t, 1., sample.Value)
	assertLabelResult(t, lbs, sample.Labels)

	sample, ok = sse.ProcessString(0, `foo`, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
	require.True(t, ok)
	require.Equal(t, 1., sample.Value)
	assertLabelResult(t, lbs, sample.Labels)

	stage := mustFilter(NewFilter("foo", LineMatchEqual)).ToStage()
	se, err = NewLineSampleExtractor(BytesExtractor, []Stage{stage}, []string{"namespace"}, false, false)
	require.NoError(t, err)

	sse = se.ForStream(lbs)
	sample, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte(`foo`)}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
	require.True(t, ok)
	require.Equal(t, 3., sample.Value)
	assertLabelResult(t, labels.FromStrings("namespace", "dev"), sample.Labels)

	sse = se.ForStream(lbs)
	_, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte(`nope`)}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
	require.False(t, ok)

	t.Run("a filter on __error__ before the parser keeps the parser reporting its error", func(t *testing.T) {
		stages := Stages{
			NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, logqlerr.ErrorLabel, "")),
			NewJSONParser(false),
		}
		se, err := NewLineSampleExtractor(CountExtractor, stages, nil, false, true)
		require.NoError(t, err)

		sample, ok := se.ForStream(lbs).Process(0, UnsafeBytes{UnsafeData: []byte(`not json`)}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, "JSONParserErr", sample.Labels.Labels().Get(logqlerr.ErrorLabel))
	})

	t.Run("a label filter before the parser does not make the parser report its error when no label is kept", func(t *testing.T) {
		stages := Stages{
			NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "detected_level", "error")),
			NewJSONParser(false),
		}
		se, err := NewLineSampleExtractor(CountExtractor, stages, nil, false, true)
		require.NoError(t, err)

		sample, ok := se.ForStream(lbs).Process(0, UnsafeBytes{UnsafeData: []byte(`not json`)}, UnsafeLabels{UnsafeData: labels.FromStrings("detected_level", "error")})
		require.True(t, ok)
		assertLabelResult(t, labels.EmptyLabels(), sample.Labels)
	})

	t.Run("a label filter after the parser still makes the parser extract", func(t *testing.T) {
		stages := Stages{
			NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "detected_level", "error")),
			NewLogfmtParser(false, false),
			NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "level", "error")),
		}
		se, err := NewLineSampleExtractor(CountExtractor, stages, nil, false, true)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		metadata := UnsafeLabels{UnsafeData: labels.FromStrings("detected_level", "error")}

		_, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte(`level=error`)}, metadata)
		require.True(t, ok)
		_, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte(`level=info`)}, metadata)
		require.False(t, ok)
	})
}

func TestNewLineSampleExtractorWithStructuredMetadata(t *testing.T) {
	lbs := labels.FromStrings("foo", "bar")
	structuredMetadata := labels.FromStrings("user", "bob")
	expectedLabelsResults := appendLabels(lbs, structuredMetadata)
	se, err := NewLineSampleExtractor(CountExtractor, []Stage{
		NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "foo", "bar")),
		NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "user", "bob")),
	}, nil, false, false)
	require.NoError(t, err)

	sse := se.ForStream(lbs)
	sample, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte(`foo`)}, UnsafeLabels{UnsafeData: structuredMetadata})
	require.True(t, ok)
	require.Equal(t, 1., sample.Value)
	assertLabelResult(t, expectedLabelsResults, sample.Labels)

	sample, ok = sse.ProcessString(0, `foo`, UnsafeLabels{UnsafeData: structuredMetadata})
	require.True(t, ok)
	require.Equal(t, 1., sample.Value)
	assertLabelResult(t, expectedLabelsResults, sample.Labels)

	// test duplicated structured metadata with stream labels
	expectedLabelsResults = appendLabel(lbs, "foo_extracted", "baz")
	expectedLabelsResults = appendLabels(expectedLabelsResults, structuredMetadata)
	sample, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte(`foo`)}, UnsafeLabels{UnsafeData: appendLabel(structuredMetadata, "foo", "baz")})
	require.True(t, ok)
	require.Equal(t, 1., sample.Value)
	assertLabelResult(t, expectedLabelsResults, sample.Labels)

	sample, ok = sse.ProcessString(0, `foo`, UnsafeLabels{UnsafeData: appendLabel(structuredMetadata, "foo", "baz")})
	require.True(t, ok)
	require.Equal(t, 1., sample.Value)
	assertLabelResult(t, expectedLabelsResults, sample.Labels)

	se, err = NewLineSampleExtractor(BytesExtractor, []Stage{
		NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "foo", "bar")),
		NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "user", "bob")),
		mustFilter(NewFilter("foo", LineMatchEqual)).ToStage(),
	}, []string{"foo"}, false, false)
	require.NoError(t, err)

	sse = se.ForStream(lbs)
	sample, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte(`foo`)}, UnsafeLabels{UnsafeData: structuredMetadata})
	require.True(t, ok)
	require.Equal(t, 3., sample.Value)
	assertLabelResult(t, labels.FromStrings("foo", "bar"), sample.Labels)

	sse = se.ForStream(lbs)
	_, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte(`nope`)}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
	require.False(t, ok)
}

func appendLabel(l labels.Labels, name, value string) labels.Labels {
	b := labels.NewBuilder(l)
	b.Set(name, value)
	return b.Labels()
}

func TestFilteringSampleExtractor(t *testing.T) {
	se := NewFilteringSampleExtractor([]PipelineFilter{
		newPipelineFilter(2, 4, labels.FromStrings("foo", "bar", "bar", "baz"), labels.EmptyLabels(), "e"),
		newPipelineFilter(3, 5, labels.FromStrings("baz", "foo"), labels.EmptyLabels(), "e"),
		newPipelineFilter(3, 5, labels.FromStrings("foo", "baz"), labels.FromStrings("user", "bob"), "e"),
	}, newStubExtractor())

	tt := []struct {
		name               string
		ts                 int64
		line               string
		labels             labels.Labels
		structuredMetadata labels.Labels
		ok                 bool
	}{
		{"it is after the timerange", 6, "line", labels.FromStrings("baz", "foo"), labels.EmptyLabels(), true},
		{"it is before the timerange", 1, "line", labels.FromStrings("baz", "foo"), labels.EmptyLabels(), true},
		{"it doesn't match the filter", 3, "all good", labels.FromStrings("baz", "foo"), labels.EmptyLabels(), true},
		{"it doesn't match all the selectors", 3, "line", labels.FromStrings("foo", "bar"), labels.EmptyLabels(), true},
		{"it doesn't match any selectors", 3, "line", labels.FromStrings("beep", "boop"), labels.EmptyLabels(), true},
		{"it matches all selectors", 3, "line", labels.FromStrings("foo", "bar", "bar", "baz"), labels.EmptyLabels(), false},
		{"it doesn't match all structured metadata", 3, "line", labels.FromStrings("foo", "baz"), labels.FromStrings("user", "alice"), true},
		{"it matches all structured metadata", 3, "line", labels.FromStrings("foo", "baz"), labels.FromStrings("user", "bob"), false},
		{"it tries all the filters", 5, "line", labels.FromStrings("baz", "foo"), labels.EmptyLabels(), false},
	}

	for _, test := range tt {
		t.Run(test.name, func(t *testing.T) {
			_, ok := se.ForStream(test.labels).Process(test.ts, UnsafeBytes{UnsafeData: []byte(test.line)}, UnsafeLabels{UnsafeData: test.structuredMetadata})
			require.Equal(t, test.ok, ok)

			_, ok = se.ForStream(test.labels).ProcessString(test.ts, test.line, UnsafeLabels{UnsafeData: test.structuredMetadata})
			require.Equal(t, test.ok, ok)
		})
	}
}

func newStubExtractor() *stubExtractor {
	return &stubExtractor{
		sp: &stubStreamExtractor{},
	}
}

// A stub always returns the same data
type stubExtractor struct {
	sp *stubStreamExtractor
}

func (p *stubExtractor) ForStream(_ labels.Labels) StreamSampleExtractor {
	return p.sp
}

// A stub always returns the same data
type stubStreamExtractor struct{}

func (p *stubStreamExtractor) BaseLabels() LabelsResult {
	builder := NewBaseLabelsBuilder().ForLabels(labels.FromStrings("foo", "bar"), 0)
	return builder.LabelsResult()
}

func (p *stubStreamExtractor) Process(
	_ int64,
	_ UnsafeBytes,
	structuredMetadata UnsafeLabels,
) (ExtractedSample, bool) {
	builder := NewBaseLabelsBuilder().ForLabels(labels.FromStrings("foo", "bar"), 0)
	builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)
	return ExtractedSample{Value: 1.0, Labels: builder.LabelsResult()}, true
}

func (p *stubStreamExtractor) ProcessString(
	_ int64,
	_ string,
	structuredMetadata UnsafeLabels,
) (ExtractedSample, bool) {
	builder := NewBaseLabelsBuilder().ForLabels(labels.FromStrings("foo", "bar"), 0)
	builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)
	return ExtractedSample{Value: 1.0, Labels: builder.LabelsResult()}, true
}

func (p *stubStreamExtractor) ReferencedStructuredMetadata() bool {
	return false
}

func TestLineSampleExtractor_ForStream_ShouldReturnOptimizedExtractorWhenOutputHasConstantLabels(t *testing.T) {
	lbs := labels.FromStrings("namespace", "dev", "cluster", "us-central1")

	// builderExtractor returns the non-specialized, per-line builder path for a grouping, to compare the
	// constant fast path against. (ForStream auto-selects the constant path, so there is no other way to
	// get the builder path for the same grouping.)
	builderExtractor := func(groups []string, streamLabels labels.Labels) StreamSampleExtractor {
		base := NewBaseLabelsBuilderWithGrouping(groups, NewParserHint(nil, groups, false, false, ""), false, false)
		return &streamLineSampleExtractor{Stage: NoopStage, LineExtractor: CountExtractor, builder: base.ForLabels(streamLabels, base.Hash(streamLabels))}
	}

	t.Run("grouping by a stream label is constant and matches the builder path", func(t *testing.T) {
		fast, err := NewLineSampleExtractor(CountExtractor, nil, []string{"namespace"}, false, false)
		require.NoError(t, err)

		fsse := fast.ForStream(lbs)
		require.IsType(t, &noopConstantLabelStreamExtractor{}, fsse)
		ref := builderExtractor([]string{"namespace"}, lbs)

		// BaseLabels is the stream's own identity (for StreamHash/dedup), not the grouped output.
		assertLabelResult(t, lbs, fsse.BaseLabels())
		require.Equal(t, ref.BaseLabels().String(), fsse.BaseLabels().String())

		for i := 0; i < 3; i++ {
			fs, ok := fsse.Process(int64(i), UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
			require.True(t, ok)
			rs, ok := ref.Process(int64(i), UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
			require.True(t, ok)
			require.Equal(t, 1., fs.Value)
			require.Equal(t, rs.Labels.String(), fs.Labels.String())
			assertLabelResult(t, labels.FromStrings("namespace", "dev"), fs.Labels)
		}
	})

	t.Run("structured metadata cannot change a stream-label grouping", func(t *testing.T) {
		// A line carrying SM "namespace" spills to namespace_extracted (stream labels win the base name),
		// so grouping by "namespace" still yields the stream value. The constant extractor ignores the SM
		// and stays in agreement with the builder path.
		fast, err := NewLineSampleExtractor(CountExtractor, nil, []string{"namespace"}, false, false)
		require.NoError(t, err)

		fsse := fast.ForStream(lbs)
		require.IsType(t, &noopConstantLabelStreamExtractor{}, fsse)

		sm := UnsafeLabels{UnsafeData: labels.FromStrings("namespace", "override", "trace_id", "t1")}
		fs, ok := fsse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, sm)
		require.True(t, ok)
		rs, ok := builderExtractor([]string{"namespace"}, lbs).Process(0, UnsafeBytes{UnsafeData: []byte("line")}, sm)
		require.True(t, ok)
		require.Equal(t, rs.Labels.String(), fs.Labels.String())
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), fs.Labels)
	})

	t.Run("noLabels grouping is constant and empty", func(t *testing.T) {
		se, err := NewLineSampleExtractor(CountExtractor, nil, nil, false, true)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &noopConstantLabelStreamExtractor{}, sse)

		fs, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, 1., fs.Value)
		assertLabelResult(t, labels.EmptyLabels(), fs.Labels)
	})

	t.Run("bytes value follows the line while labels stay constant", func(t *testing.T) {
		se, err := NewLineSampleExtractor(BytesExtractor, nil, []string{"namespace"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &noopConstantLabelStreamExtractor{}, sse)

		s1, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("hello")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, 5., s1.Value)
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), s1.Labels)

		s2, ok := sse.ProcessString(0, "hi", UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, 2., s2.Value)
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), s2.Labels)
	})

	t.Run("ungrouped is not constant: the full label set carries metadata per line", func(t *testing.T) {
		se, err := NewLineSampleExtractor(CountExtractor, nil, nil, false, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &streamLineSampleExtractor{}, sse)

		s, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("x")}, UnsafeLabels{UnsafeData: labels.FromStrings("trace_id", "t1")})
		require.True(t, ok)
		assertLabelResult(t, appendLabels(lbs, labels.FromStrings("trace_id", "t1")), s.Labels)
	})

	t.Run("grouping by a non-stream label (metadata) is not constant", func(t *testing.T) {
		se, err := NewLineSampleExtractor(CountExtractor, nil, []string{"trace_id"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs) // lbs has no trace_id, so it comes from per-line metadata
		require.IsType(t, &streamLineSampleExtractor{}, sse)
	})

	t.Run("a line-filter stage keeps the constant fast path and still filters", func(t *testing.T) {
		// A line filter cannot change the labels (Stage.Hints().CanModifyLabels is false), so the grouping
		// stays constant. The filtered constant path runs the stage per line to drop non-matching lines but
		// emits the cached constant labels.
		se, err := NewLineSampleExtractor(CountExtractor, []Stage{mustFilter(NewFilter("keep", LineMatchEqual)).ToStage()}, []string{"namespace"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &filteredConstantLabelStreamExtractor{}, sse)

		assertLabelResult(t, lbs, sse.BaseLabels())

		s, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("keep me")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, 1., s.Value)
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), s.Labels)

		_, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte("drop me")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.False(t, ok)
	})

	t.Run("a label-modifying stage disables the fast path", func(t *testing.T) {
		// label_format can add or rename a label, so the output labels are no longer the stream labels.
		lf, err := NewLabelsFormatter([]LabelFmt{NewRenameLabelFmt("region", "cluster")})
		require.NoError(t, err)
		se, err := NewLineSampleExtractor(CountExtractor, []Stage{lf}, []string{"namespace"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &streamLineSampleExtractor{}, sse)

		s, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, 1., s.Value)
	})

	t.Run("a filter reading a stream label keeps the constant fast path", func(t *testing.T) {
		// `| namespace="dev"` reads only a stream label, so the constant path runs it against the stream's
		// own labels. This stream matches, so every line is kept with the constant grouped labels.
		f := NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "namespace", "dev"))
		se, err := NewLineSampleExtractor(CountExtractor, []Stage{f}, []string{"namespace"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &filteredConstantLabelStreamExtractor{}, sse)

		s, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		require.Equal(t, 1., s.Value)
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), s.Labels)
	})

	t.Run("a filter reading a stream label drops a non-matching stream", func(t *testing.T) {
		// The fast path still applies (the filter reads a stream label), but this stream's namespace does
		// not match, so every line is dropped.
		f := NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "namespace", "other"))
		se, err := NewLineSampleExtractor(CountExtractor, []Stage{f}, []string{"namespace"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &filteredConstantLabelStreamExtractor{}, sse)

		_, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.False(t, ok)
	})

	t.Run("a filter reading a metadata label disables the fast path", func(t *testing.T) {
		// `| trace_id="t1"` reads a label the stream does not carry: it can only come from per-line
		// structured metadata, which the constant path does not build. The builder path must run instead.
		f := NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "trace_id", "t1"))
		se, err := NewLineSampleExtractor(CountExtractor, []Stage{f}, []string{"namespace"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &streamLineSampleExtractor{}, sse)

		// The builder path adds the metadata, so the filter matches the line carrying trace_id=t1.
		s, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.FromStrings("trace_id", "t1")})
		require.True(t, ok)
		require.Equal(t, 1., s.Value)
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), s.Labels)

		// A line whose metadata does not match is dropped.
		_, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.FromStrings("trace_id", "other")})
		require.False(t, ok)
	})

	t.Run("without grouping is not constant: the output keeps per-line metadata", func(t *testing.T) {
		// `without (pod)` keeps every other label, including per-line structured metadata, so the output
		// is not constant.
		se, err := NewLineSampleExtractor(CountExtractor, nil, []string{"pod"}, true, false)
		require.NoError(t, err)
		sse := se.ForStream(lbs)
		require.IsType(t, &streamLineSampleExtractor{}, sse)
	})

	t.Run("distinct streams get their own constant labels", func(t *testing.T) {
		se, err := NewLineSampleExtractor(CountExtractor, nil, []string{"app"}, false, false)
		require.NoError(t, err)

		a := labels.FromStrings("app", "a")
		b := labels.FromStrings("app", "b")
		ra, ok := se.ForStream(a).Process(0, UnsafeBytes{UnsafeData: []byte("x")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		rb, ok := se.ForStream(b).Process(0, UnsafeBytes{UnsafeData: []byte("x")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		assertLabelResult(t, a, ra.Labels)
		assertLabelResult(t, b, rb.Labels)
	})
}

// TestLineSampleExtractor_ForStream_FilteredConstantIsolatesFromSiblingStreams is a regression test: the
// filtered-constant fast path shares its LabelsBuilder overlay with the sibling normal-path extractors of
// the same SampleExtractor. A normal-path stream must not leave structured metadata in that overlay that a
// filtered-constant stream then reads.
func TestLineSampleExtractor_ForStream_FilteredConstantIsolatesFromSiblingStreams(t *testing.T) {
	se, err := NewLineSampleExtractor(CountExtractor,
		[]Stage{NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "namespace", "dev"))},
		[]string{"app"}, false, false)
	require.NoError(t, err)

	// Stream A carries namespace as a stream label → filtered-constant fast path.
	a := labels.FromStrings("app", "a", "namespace", "dev")
	// Stream B lacks namespace as a stream label; it arrives as metadata → normal builder path.
	b := labels.FromStrings("app", "b")

	seA := se.ForStream(a)
	seB := se.ForStream(b)
	require.IsType(t, &filteredConstantLabelStreamExtractor{}, seA)
	require.IsType(t, &streamLineSampleExtractor{}, seB)

	// Interleave A → B → A. B's line carries namespace="prod" in metadata; it does not match namespace="dev"
	// and is dropped, but it leaves namespace="prod" in the shared builder overlay.
	ra, ok := seA.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
	require.True(t, ok)
	assertLabelResult(t, labels.FromStrings("app", "a"), ra.Labels)

	_, ok = seB.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.FromStrings("namespace", "prod")})
	require.False(t, ok)

	// A's own stream label namespace="dev" matches, so its line must still be kept — not dropped because
	// of B's leftover metadata.
	ra, ok = seA.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
	require.True(t, ok, "stream A must match its own namespace stream label, not stream B's leftover metadata")
	require.Equal(t, 1., ra.Value)
	assertLabelResult(t, labels.FromStrings("app", "a"), ra.Labels)
}

// TestLineSampleExtractor_ForStream_ConstantPathFallsBackOnStructuredMetadataError verifies that a line
// whose structured metadata carries __error__ still surfaces the __error__ as series labels.
func TestLineSampleExtractor_ForStream_ConstantPathFallsBackOnStructuredMetadataError(t *testing.T) {
	var (
		// cluster is a stream label outside the grouping, so its absence from the fallback's result
		// is what proves the grouping was applied and not bypassed.
		streamLabels = labels.FromStrings("namespace", "dev", "cluster", "us-central1")
		errLabel     = labels.FromStrings(logqlerr.ErrorLabel, "SampleExtractionErr")
		// The fallback groups like any other line and carries the error labels on top.
		groupedWithErr = appendLabels(labels.FromStrings("namespace", "dev"), errLabel)
	)

	t.Run("noop constant path", func(t *testing.T) {
		se, err := NewLineSampleExtractor(CountExtractor, nil, []string{"namespace"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(streamLabels)
		require.IsType(t, &noopConstantLabelStreamExtractor{}, sse)

		// A normal line still takes the fast, constant-label path.
		s, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), s.Labels)

		// A line whose structured metadata carries __error__ must surface it, so it leaves the
		// cached constant labels for the per-line builder, exactly like the normal path.
		s, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: errLabel})
		require.True(t, ok)
		assertLabelResult(t, groupedWithErr, s.Labels)

		// ProcessString takes the same fallback as Process.
		s, ok = sse.ProcessString(0, "line", UnsafeLabels{UnsafeData: errLabel})
		require.True(t, ok)
		assertLabelResult(t, groupedWithErr, s.Labels)

		// The cached constant path still serves the next normal line unaffected by the error line.
		s, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte("line")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), s.Labels)
	})

	t.Run("filtered constant path", func(t *testing.T) {
		se, err := NewLineSampleExtractor(CountExtractor,
			[]Stage{mustFilter(NewFilter("keep", LineMatchEqual)).ToStage()},
			[]string{"namespace"}, false, false)
		require.NoError(t, err)
		sse := se.ForStream(streamLabels)
		require.IsType(t, &filteredConstantLabelStreamExtractor{}, sse)

		s, ok := sse.Process(0, UnsafeBytes{UnsafeData: []byte("keep me")}, UnsafeLabels{UnsafeData: errLabel})
		require.True(t, ok)
		assertLabelResult(t, groupedWithErr, s.Labels)

		// ProcessString takes the same fallback as Process.
		s, ok = sse.ProcessString(0, "keep me", UnsafeLabels{UnsafeData: errLabel})
		require.True(t, ok)
		assertLabelResult(t, groupedWithErr, s.Labels)

		// The stage still drops a line it rejects, even one whose structured metadata carries __error__.
		_, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte("drop me")}, UnsafeLabels{UnsafeData: errLabel})
		require.False(t, ok)

		// The cached constant path still serves the next normal line unaffected by the error line.
		s, ok = sse.Process(0, UnsafeBytes{UnsafeData: []byte("keep me")}, UnsafeLabels{UnsafeData: labels.EmptyLabels()})
		require.True(t, ok)
		assertLabelResult(t, labels.FromStrings("namespace", "dev"), s.Labels)
	})
}

func TestStageHints_Merge(t *testing.T) {
	t.Run("reports a field set on either side", func(t *testing.T) {
		require.False(t, StageHints{}.Merge(StageHints{}).CanModifyLabels)
		require.True(t, StageHints{CanModifyLabels: true}.Merge(StageHints{}).CanModifyLabels)
		require.True(t, StageHints{}.Merge(StageHints{CanModifyLabels: true}).CanModifyLabels)
	})

	t.Run("keeps the errored lines only when a stage asks to keep them", func(t *testing.T) {
		dropsError := StageHints{ReadsErrorLabel: true}
		keepsError := StageHints{ReadsErrorLabel: true, KeepsErroredLines: true}

		require.False(t, dropsError.Merge(StageHints{}).KeepsErroredLines)
		require.True(t, dropsError.Merge(keepsError).KeepsErroredLines)
		require.True(t, keepsError.Merge(StageHints{}).KeepsErroredLines)
	})

	t.Run("reports a line change set on either side", func(t *testing.T) {
		require.False(t, StageHints{}.Merge(StageHints{}).CanModifyLine)
		require.True(t, StageHints{CanModifyLine: true}.Merge(StageHints{}).CanModifyLine)
		require.True(t, StageHints{}.Merge(StageHints{CanModifyLine: true}).CanModifyLine)
	})

	t.Run("reports a line read set on either side", func(t *testing.T) {
		require.False(t, StageHints{}.Merge(StageHints{}).ReadsLine)
		require.True(t, StageHints{ReadsLine: true}.Merge(StageHints{}).ReadsLine)
		require.True(t, StageHints{}.Merge(StageHints{ReadsLine: true}).ReadsLine)
	})

	t.Run("reports an arbitrary label read set on either side", func(t *testing.T) {
		require.False(t, StageHints{}.Merge(StageHints{}).ReadsArbitraryLabels)
		require.True(t, StageHints{ReadsArbitraryLabels: true}.Merge(StageHints{}).ReadsArbitraryLabels)
		require.True(t, StageHints{}.Merge(StageHints{ReadsArbitraryLabels: true}).ReadsArbitraryLabels)
	})
}

func TestReduceStages_FoldsHintsAcrossStages(t *testing.T) {
	lineFilter := mustFilter(NewFilter("x", LineMatchEqual)).ToStage() // cannot modify labels
	parser := NewLogfmtParser(false, false)                            // adds parsed labels

	// The fold is OR across every stage, regardless of order: one label-modifying stage taints the pipeline.
	require.True(t, ReduceStages([]Stage{parser, lineFilter}).Hints().CanModifyLabels)
	require.True(t, ReduceStages([]Stage{lineFilter, parser}).Hints().CanModifyLabels)
	require.False(t, ReduceStages([]Stage{lineFilter, lineFilter}).Hints().CanModifyLabels)

	t.Run("a line-rewriting stage makes the reduced pipeline report that it can modify the line, in either order", func(t *testing.T) {
		decolorize := mustStage(NewDecolorizer())

		require.True(t, ReduceStages([]Stage{decolorize, lineFilter}).Hints().CanModifyLine)
		require.True(t, ReduceStages([]Stage{lineFilter, decolorize}).Hints().CanModifyLine)
		require.False(t, ReduceStages([]Stage{lineFilter, parser}).Hints().CanModifyLine)
	})
}

func BenchmarkLineSampleExtractor_Process(b *testing.B) {
	var (
		streamLabels       = labels.FromStrings("cluster", "us-central1", "namespace", "dev", "pod", "app-7d9f8c-abcde")
		structuredMetadata = labels.FromStrings("trace_id", "4bf92f3577b34da6a3ce929d0e0e4736")
		line               = []byte(`level=info msg="request handled" status=200`)
	)

	benchmarks := []struct {
		name  string
		build func(b *testing.B) SampleExtractor
	}{
		{
			name: "no labels and no structured metadata processing",
			build: func(b *testing.B) SampleExtractor {
				se, err := NewLineSampleExtractor(CountExtractor, nil, nil, false, true)
				require.NoError(b, err)
				return se
			},
		},
		{
			name: "group by labels but no stage processing",
			build: func(b *testing.B) SampleExtractor {
				se, err := NewLineSampleExtractor(CountExtractor, nil, []string{"namespace"}, false, false)
				require.NoError(b, err)
				return se
			},
		},
		{
			name: "group by labels with line filtering",
			build: func(b *testing.B) SampleExtractor {
				se, err := NewLineSampleExtractor(CountExtractor,
					[]Stage{mustFilter(NewFilter("info", LineMatchEqual)).ToStage()},
					[]string{"namespace"}, false, false)
				require.NoError(b, err)
				return se
			},
		},
		{
			name: "no grouping and no processing",
			build: func(b *testing.B) SampleExtractor {
				se, err := NewLineSampleExtractor(CountExtractor, nil, nil, false, false)
				require.NoError(b, err)
				return se
			},
		},
		{
			name: "group by structured metadata",
			build: func(b *testing.B) SampleExtractor {
				se, err := NewLineSampleExtractor(CountExtractor, nil, []string{"trace_id"}, false, false)
				require.NoError(b, err)
				return se
			},
		},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			sse := bm.build(b).ForStream(streamLabels)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _ = sse.Process(int64(i), UnsafeBytes{UnsafeData: line}, UnsafeLabels{UnsafeData: structuredMetadata})
			}
		})
	}
}

func TestBinaryLabelFilter_Hints(t *testing.T) {
	safe := NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "a", "1")) // reads only
	unsafeFilter := NewBytesLabelFilter(LabelFilterGreaterThan, "size", 5)           // sets __error__ on parse failure

	dropsError := NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, logqlerr.ErrorLabel, ""))
	keepsError := NewStringLabelFilter(labels.MustNewMatcher(labels.MatchNotEqual, logqlerr.ErrorLabel, ""))

	t.Run("can modify labels when either leg can", func(t *testing.T) {
		require.True(t, NewAndLabelFilter(safe, unsafeFilter).Hints().CanModifyLabels)
		require.True(t, NewOrLabelFilter(unsafeFilter, safe).Hints().CanModifyLabels)
		require.False(t, NewAndLabelFilter(safe, safe).Hints().CanModifyLabels)
	})

	t.Run("an and keeps the errored lines only when a leg asks to keep them", func(t *testing.T) {
		require.True(t, NewAndLabelFilter(keepsError, safe).Hints().KeepsErroredLines)
		require.False(t, NewAndLabelFilter(dropsError, safe).Hints().KeepsErroredLines)
	})

	t.Run("an or keeps the errored lines only when a leg asks to keep them", func(t *testing.T) {
		require.True(t, NewOrLabelFilter(keepsError, safe).Hints().KeepsErroredLines)
		require.True(t, NewOrLabelFilter(safe, keepsError).Hints().KeepsErroredLines)
		require.False(t, NewOrLabelFilter(dropsError, safe).Hints().KeepsErroredLines)
		require.False(t, NewOrLabelFilter(safe, safe).Hints().KeepsErroredLines)
	})

	t.Run("a nested binary filter keeps the errored lines only when a leg asks to keep them", func(t *testing.T) {
		keeping := NewOrLabelFilter(keepsError, safe)
		dropping := NewOrLabelFilter(dropsError, safe)

		require.True(t, NewAndLabelFilter(keeping, safe).Hints().KeepsErroredLines)
		require.False(t, NewAndLabelFilter(dropping, safe).Hints().KeepsErroredLines)
	})

	t.Run("an ip filter neither reads the error label nor keeps the errored lines", func(t *testing.T) {
		ipFilter := NewIPLabelFilter("10.0.0.0/8", "addr", LabelFilterEqual)

		require.False(t, ipFilter.Hints().ReadsErrorLabel)
		require.False(t, ipFilter.Hints().KeepsErroredLines)
	})

	t.Run("a binary filter reads the error label when a leg does", func(t *testing.T) {
		require.True(t, NewAndLabelFilter(safe, dropsError).Hints().ReadsErrorLabel)
		require.True(t, NewOrLabelFilter(dropsError, safe).Hints().ReadsErrorLabel)
		require.False(t, NewAndLabelFilter(safe, safe).Hints().ReadsErrorLabel)
	})
}

func TestStages_KeepsErroredLines(t *testing.T) {
	errorFilter := func(typ labels.MatchType, value string) LabelFilterer {
		return NewStringLabelFilter(labels.MustNewMatcher(typ, logqlerr.ErrorLabel, value))
	}
	renameError := func() Stage {
		f, err := NewLabelsFormatter([]LabelFmt{NewRenameLabelFmt("e", logqlerr.ErrorLabel)})
		require.NoError(t, err)
		return f
	}

	for _, tc := range []struct {
		name        string
		stages      Stages
		postFilters []LabelFilterer
		want        bool
	}{
		{
			name:   `__error__!="" keeps the errored lines`,
			stages: Stages{errorFilter(labels.MatchNotEqual, "")},
			want:   true,
		},
		{
			name:   `__error__="JSONParserErr" keeps the errored lines`,
			stages: Stages{errorFilter(labels.MatchEqual, "JSONParserErr")},
			want:   true,
		},
		{
			name:   `__error__="malformed" keeps the errored lines although no stage sets that value`,
			stages: Stages{errorFilter(labels.MatchEqual, "malformed")},
			want:   true,
		},
		{
			name:   `__error__!="JSONParserErr" keeps the lines carrying another error`,
			stages: Stages{errorFilter(labels.MatchNotEqual, "JSONParserErr")},
			want:   true,
		},
		{
			name:   `__error__=~".*" keeps every line, errored or not`,
			stages: Stages{errorFilter(labels.MatchRegexp, ".*")},
			want:   true,
		},
		{
			name:   `__error__!~"^$" keeps the errored lines`,
			stages: Stages{errorFilter(labels.MatchNotRegexp, "^$")},
			want:   true,
		},
		{
			name:   `__error__="" asks to drop the errored lines`,
			stages: Stages{errorFilter(labels.MatchEqual, "")},
			want:   false,
		},
		{
			name: `an and keeps the errored lines when its __error__ leg asks for them`,
			stages: Stages{NewAndLabelFilter(
				errorFilter(labels.MatchNotEqual, ""),
				NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "pod", "p1")),
			)},
			want: true,
		},
		{
			name: `an and drops the errored lines when its __error__ leg drops them`,
			stages: Stages{NewAndLabelFilter(
				errorFilter(labels.MatchEqual, ""),
				NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "pod", "p1")),
			)},
			want: false,
		},
		{
			name: `an or drops the errored lines when its only __error__ leg drops them`,
			stages: Stages{NewOrLabelFilter(
				errorFilter(labels.MatchEqual, ""),
				NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "pod", "p1")),
			)},
			want: false,
		},
		{
			name: `an or keeps the errored lines when its __error__ leg is an always-true comparison`,
			stages: Stages{NewOrLabelFilter(
				errorFilter(labels.MatchRegexp, ".*"),
				NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "pod", "p1")),
			)},
			want: true,
		},
		{
			name: `an or that never reads __error__ does not keep the errored lines`,
			stages: Stages{NewOrLabelFilter(
				NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "pod", "p1")),
				NewStringLabelFilter(labels.MustNewMatcher(labels.MatchEqual, "level", "info")),
			)},
			want: false,
		},
		{
			name:   `a filter with no matcher does not keep the errored lines`,
			stages: Stages{ReduceAndLabelFilter(nil)},
			want:   false,
		},
		{
			name:   `a filter on __error_details__ does not keep the errored lines`,
			stages: Stages{NewStringLabelFilter(labels.MustNewMatcher(labels.MatchRegexp, logqlerr.ErrorDetailsLabel, ".*"))},
			want:   false,
		},
		{
			name:   `label_format reading __error__ does not keep the errored lines, because only a filter decides`,
			stages: Stages{renameError()},
			want:   false,
		},
		{
			name:   `__error__=~"^$" asks to drop the errored lines, like __error__=""`,
			stages: Stages{errorFilter(labels.MatchRegexp, "^$")},
			want:   false,
		},
		{
			name:   `__error__!~".+" asks to drop the errored lines, like __error__=""`,
			stages: Stages{errorFilter(labels.MatchNotRegexp, ".+")},
			want:   false,
		},
		{
			name:   `a filter on another label does not keep the errored lines`,
			stages: Stages{NewStringLabelFilter(labels.MustNewMatcher(labels.MatchNotEqual, "level", ""))},
			want:   false,
		},
		{
			name:        `a __error__!="" post filter after the unwrap keeps the errored lines`,
			postFilters: []LabelFilterer{errorFilter(labels.MatchNotEqual, "")},
			want:        true,
		},
		{
			name:        `a __error__="" post filter after the unwrap drops the errored lines`,
			postFilters: []LabelFilterer{errorFilter(labels.MatchEqual, "")},
			want:        false,
		},
		{
			name: `a pipeline that never mentions __error__ does not keep the errored lines`,
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stages := tc.stages
			if tc.postFilters != nil {
				stages = append(append(Stages{}, stages...), ReduceAndLabelFilter(tc.postFilters))
			}
			require.Equal(t, tc.want, stages.Hints().KeepsErroredLines)
		})
	}
}
