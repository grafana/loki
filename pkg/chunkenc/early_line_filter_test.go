package chunkenc

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
)

var earlyLineFilterStream = labels.FromStrings("app", "foo")

// setEarlyLineFilter sets the process-wide switch until the test ends. A test that uses it must
// not run in parallel with others.
func setEarlyLineFilter(t testing.TB, enabled bool) {
	SetEarlyLineFilter(enabled)
	t.Cleanup(func() { SetEarlyLineFilter(false) })
}

type countingStreamPipeline struct {
	log.StreamPipeline
	calls       int
	filterCalls int
}

func (p *countingStreamPipeline) LineFilter() func(line []byte) bool {
	filter := p.StreamPipeline.LineFilter()
	return func(line []byte) bool {
		p.filterCalls++
		return filter(line)
	}
}

func (p *countingStreamPipeline) Process(ts int64, line log.UnsafeBytes, metadata log.UnsafeLabels) (log.UnsafeBytes, log.LabelsResult, bool) {
	p.calls++
	return p.StreamPipeline.Process(ts, line, metadata)
}

type countingStreamExtractor struct {
	log.StreamSampleExtractor
	calls int
}

func (e *countingStreamExtractor) Process(ts int64, line log.UnsafeBytes, metadata log.UnsafeLabels) (log.ExtractedSample, bool) {
	e.calls++
	return e.StreamSampleExtractor.Process(ts, line, metadata)
}

func TestEarlyLineFilter_SkipsProcess(t *testing.T) {
	expr, err := syntax.ParseLogSelector(`{app="foo"} |= "keep"`, true)
	require.NoError(t, err)
	pipeline, err := expr.Pipeline()
	require.NoError(t, err)
	sampleExpr, err := syntax.ParseSampleExpr(`count_over_time({app="foo"} |= "keep" [1m])`)
	require.NoError(t, err)
	extractor, err := sampleExpr.Extractor()
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		metadata []logproto.LabelAdapter
		enabled  bool
		want     int
	}{
		{"disabled", []logproto.LabelAdapter{{Name: "pod", Value: "a"}}, false, 10},
		{"enabled", []logproto.LabelAdapter{{Name: "pod", Value: "a"}}, true, 3},
		{"disabled, no metadata to resolve", nil, false, 10},
		{"enabled, no metadata to resolve", nil, true, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEarlyLineFilter(t, tc.enabled)
			c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, testTargetSize)
			for i := range 10 {
				line := fmt.Sprintf("drop %d", i)
				if i%4 == 1 {
					line = fmt.Sprintf("keep %d", i)
				}
				_, err := c.Append(logprotoEntryWithStructuredMetadata(int64(i), line, tc.metadata))
				require.NoError(t, err)
			}
			require.NoError(t, c.Close())

			sp := &countingStreamPipeline{StreamPipeline: pipeline.ForStream(earlyLineFilterStream)}
			it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, 100), logproto.FORWARD, sp)
			require.NoError(t, err)
			kept := 0
			for it.Next() {
				kept++
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, 3, kept)
			require.Equal(t, tc.want, sp.calls)

			se := &countingStreamExtractor{StreamSampleExtractor: extractor.ForStream(earlyLineFilterStream)}
			samples := c.SampleIterator(context.Background(), time.Unix(0, 0), time.Unix(0, 100), se)
			kept = 0
			for samples.Next() {
				kept++
			}
			require.NoError(t, samples.Err())
			require.NoError(t, samples.Close())
			require.Equal(t, 3, kept)
			require.Equal(t, tc.want, se.calls)
		})
	}
}

// A line that passes runs the filter twice, so early filtering must stop when it rarely drops a line.
func TestEarlyLineFilter_StopsWhenManyLinesPass(t *testing.T) {
	const lines = 1000
	expr, err := syntax.ParseLogSelector(`{app="foo"} |= "keep"`, true)
	require.NoError(t, err)
	pipeline, err := expr.Pipeline()
	require.NoError(t, err)
	setEarlyLineFilter(t, true)

	for _, tc := range []struct {
		name               string
		keepEvery          int
		minCalls, maxCalls int // calls to the early filter
	}{
		{"every line passes", 1, 1, 20},
		{"every second line passes", 2, 1, 50},
		{"every tenth line passes", 10, lines, lines},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, testTargetSize)
			for i := range lines {
				line := "drop"
				if i%tc.keepEvery == 0 {
					line = "keep"
				}
				_, err := c.Append(logprotoEntryWithStructuredMetadata(int64(i), line, []logproto.LabelAdapter{{Name: "pod", Value: "a"}}))
				require.NoError(t, err)
			}
			require.NoError(t, c.Close())
			require.Equal(t, 1, c.BlockCount())

			sp := &countingStreamPipeline{StreamPipeline: pipeline.ForStream(earlyLineFilterStream)}
			it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, lines), logproto.FORWARD, sp)
			require.NoError(t, err)
			kept := 0
			for it.Next() {
				kept++
			}
			require.NoError(t, it.Close())
			require.Equal(t, lines/tc.keepEvery, kept)
			require.GreaterOrEqual(t, sp.filterCalls, tc.minCalls)
			require.LessOrEqual(t, sp.filterCalls, tc.maxCalls)
		})
	}
}

// earlyLineFilterChunk returns a chunk with several blocks of lines. The lines mix the cases that
// a query can treat differently: with and without "keep", an IP address, a number to unwrap, no
// metadata, and metadata with an error.
func earlyLineFilterChunk(t *testing.T, format byte, headFormat HeadBlockFmt) *MemChunk {
	c := NewMemChunk(format, compression.Snappy, headFormat, 4*1024, testTargetSize)
	for i := range 300 {
		word := []string{"keep", "drop", "other"}[i%3]
		line := fmt.Sprintf("msg=%s n=%d ip=10.0.0.%d v=%d", word, i, i%4, i%20)

		var metadata []logproto.LabelAdapter
		switch {
		case format < ChunkFormatV4 || i%5 == 0:
		case i%7 == 0:
			metadata = []logproto.LabelAdapter{{Name: "__error__", Value: "from metadata"}, {Name: "pod", Value: "broken"}}
		default:
			metadata = []logproto.LabelAdapter{{Name: "pod", Value: fmt.Sprintf("pod-%d", i%4)}, {Name: "trace_id", Value: fmt.Sprintf("%x", i*7919)}}
		}
		_, err := c.Append(logprotoEntryWithStructuredMetadata(int64(i), line, metadata))
		require.NoError(t, err)
	}
	require.NoError(t, c.Close())
	require.Greater(t, c.BlockCount(), 1)
	return c
}

// denyLines is an access-control filter that drops the lines that contain it.
type denyLines string

func (denyLines) ShouldFilter(labels.Labels) bool             { return false }
func (denyLines) ShouldFilterReadingLines(labels.Labels) bool { return false }
func (denyLines) RequiredLabelNames() []string                { return nil }
func (denyLines) PushableLabelMatchers() []*labels.Matcher    { return nil }

func (d denyLines) LineFilterForStream(labels.Labels) func([]byte) bool {
	return func(line []byte) bool { return bytes.Contains(line, []byte(d)) }
}

type earlyLineFilterResult struct {
	Labels  []string
	Entries []logproto.Entry  // log queries
	Samples []logproto.Sample // metric queries
	Stats   stats.Store
}

func runEarlyLineFilterQuery(t *testing.T, c *MemChunk, query string, direction logproto.Direction, wrapper string) earlyLineFilterResult {
	t.Helper()
	deletePipeline := func() log.Pipeline {
		expr, err := syntax.ParseLogSelector(`{app="foo"} |= "v=6" | pod="pod-2"`, true)
		require.NoError(t, err)
		pipeline, err := expr.Pipeline()
		require.NoError(t, err)
		return pipeline
	}
	deletes := []log.PipelineFilter{{Start: 0, End: 200, Pipeline: deletePipeline()}}

	expr, err := syntax.ParseExpr(query)
	require.NoError(t, err)
	statsCtx, ctx := stats.NewContext(context.Background())
	from, through := time.Unix(0, 0), time.Unix(0, 1000)
	var res earlyLineFilterResult

	if sampleExpr, ok := expr.(syntax.SampleExpr); ok {
		extractor, err := sampleExpr.Extractor()
		require.NoError(t, err)
		switch wrapper {
		case "delete request":
			extractor = log.NewFilteringSampleExtractor(deletes, extractor)
		case "access control":
			extractor = chunk.SetupLineFilterExtractor(denyLines("n=12"), extractor)
		}
		it := c.SampleIterator(ctx, from, through, extractor.ForStream(earlyLineFilterStream))
		for it.Next() {
			res.Labels = append(res.Labels, it.Labels())
			res.Samples = append(res.Samples, it.At())
		}
		require.NoError(t, it.Err())
		require.NoError(t, it.Close())
	} else {
		pipeline, err := expr.(syntax.LogSelectorExpr).Pipeline()
		require.NoError(t, err)
		switch wrapper {
		case "delete request":
			pipeline = log.NewFilteringPipeline(deletes, pipeline)
		case "access control":
			pipeline = chunk.SetupLineFilterPipeline(denyLines("n=12"), pipeline)
		}
		it, err := c.Iterator(ctx, from, through, direction, pipeline.ForStream(earlyLineFilterStream))
		require.NoError(t, err)
		for it.Next() {
			res.Labels = append(res.Labels, it.Labels())
			res.Entries = append(res.Entries, it.At())
		}
		require.NoError(t, it.Err())
		require.NoError(t, it.Close())
	}
	res.Stats = statsCtx.Store()
	return res
}

func TestEarlyLineFilter_SameResults(t *testing.T) {
	const matchesNothing = `{app="foo"} |= "matches nothing"`
	queries := []string{
		`{app="foo"}`,
		`{app="foo"} |= "keep"`,
		`{app="foo"} != "keep"`,
		`{app="foo"} |~ "ke+p"`,
		`{app="foo"} !~ "ke+p"`,
		`{app="foo"} |> "<_>keep<_>"`,
		`{app="foo"} |= "keep" or "other"`,
		`{app="foo"} |= ip("10.0.0.1")`,
		`{app="foo"} |= "" |= "keep"`,
		matchesNothing,
		`{app="foo"} |= "keep" | logfmt | v > 10`,
		`{app="foo"} |= "keep" | trace_id =~ "[0-7].*"`,
		`{app="foo"} |= "keep" | __error__ = ""`,
		`{app="foo"} | line_format "{{.pod}} keep" |= "keep"`,
		`count_over_time({app="foo"} |= "keep" [1m])`,
		`sum by (app) (count_over_time({app="foo"} |= "keep" [1m]))`,
		`sum by (pod) (count_over_time({app="foo"} |= "keep" [1m]))`,
		`sum_over_time({app="foo"} |= "keep" | logfmt | unwrap v [1m])`,
		`approx_count_distinct(v, {app="foo"} |= "keep" | logfmt [1m])`,
	}

	for _, tc := range []struct {
		name     string
		chunk    *MemChunk
		wrappers []string
	}{
		{"v4", earlyLineFilterChunk(t, ChunkFormatV4, UnorderedWithStructuredMetadataHeadBlockFmt), []string{"none", "delete request", "access control"}},
		{"v3", earlyLineFilterChunk(t, ChunkFormatV3, UnorderedHeadBlockFmt), []string{"none"}},
	} {
		for _, wrapper := range tc.wrappers {
			for _, query := range queries {
				for _, direction := range []logproto.Direction{logproto.FORWARD, logproto.BACKWARD} {
					if direction == logproto.BACKWARD && !strings.HasPrefix(query, "{") {
						continue // a metric query has no direction
					}
					t.Run(fmt.Sprintf("%s/%s/%s/%s", tc.name, wrapper, query, direction), func(t *testing.T) {
						setEarlyLineFilter(t, false)
						want := runEarlyLineFilterQuery(t, tc.chunk, query, direction, wrapper)
						if query == matchesNothing {
							require.Empty(t, want.Labels)
						} else if !(tc.name == "v3" && strings.Contains(query, "trace_id")) {
							require.NotEmpty(t, want.Labels)
						}

						SetEarlyLineFilter(true)
						require.Equal(t, want, runEarlyLineFilterQuery(t, tc.chunk, query, direction, wrapper))
					})
				}
			}
		}
	}
}

func BenchmarkEarlyLineFilter(b *testing.B) {
	const lines = 8000
	// Ordinary words, so that the filter and the decompression do a realistic amount of work.
	words := strings.Fields("request completed for user session while checking the backend queue took longer than expected and kept retrying key lookup")
	rnd := rand.New(rand.NewSource(1))
	padding := func() string {
		var sb strings.Builder
		for sb.Len() < 600 {
			sb.WriteString(words[rnd.Intn(len(words))])
			sb.WriteByte(' ')
		}
		return sb.String()
	}

	for _, kind := range []string{"log", "metric"} {
		for _, keep := range []struct {
			percent string
			every   int
		}{{"0.1", 1000}, {"10", 10}, {"100", 1}} {
			c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, 100*testTargetSize)
			for i := range lines {
				word := "drop"
				if i%keep.every == 0 {
					word = "keep"
				}
				_, err := c.Append(logprotoEntryWithStructuredMetadata(int64(i), fmt.Sprintf("line=%d %smsg=%s", i, padding(), word), []logproto.LabelAdapter{
					{Name: "detected_level", Value: "info"},
					{Name: "pod", Value: fmt.Sprintf("pod-%d", i%20)},
					{Name: "service_version", Value: "1.2.3"},
					{Name: "trace_id", Value: fmt.Sprintf("%032x", i*7919)},
				}))
				require.NoError(b, err)
			}
			require.NoError(b, c.Close())

			for _, early := range []bool{false, true} {
				b.Run(fmt.Sprintf("kind=%s/keep=%s/early=%t", kind, keep.percent, early), func(b *testing.B) {
					setEarlyLineFilter(b, early)
					b.ReportAllocs()

					if kind == "log" {
						expr, err := syntax.ParseLogSelector(`{app="foo"} |= "keep"`, true)
						require.NoError(b, err)
						pipeline, err := expr.Pipeline()
						require.NoError(b, err)
						for b.Loop() {
							it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, lines), logproto.FORWARD, pipeline.ForStream(earlyLineFilterStream))
							require.NoError(b, err)
							for it.Next() {
							}
							require.NoError(b, it.Close())
						}
						return
					}

					expr, err := syntax.ParseSampleExpr(`sum by (pod) (count_over_time({app="foo"} |= "keep" [1m]))`)
					require.NoError(b, err)
					extractor, err := expr.Extractor()
					require.NoError(b, err)
					for b.Loop() {
						it := c.SampleIterator(context.Background(), time.Unix(0, 0), time.Unix(0, lines), extractor.ForStream(earlyLineFilterStream))
						for it.Next() {
						}
						require.NoError(b, it.Close())
					}
				})
			}
		}
	}
}
