package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	kitlog "github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	lokilog "github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
)

// Exercise real filesystem chunks and TSDB selection, not a custom querier that
// bypasses store projection, batching, overlap merging, or the outer envelope.
func TestPagedMixedStoreEngine(t *testing.T) {
	base := time.Unix(1700000000, 0)
	entries := make([]logproto.Entry, 12)
	for i := range entries {
		latency := fmt.Sprint(i + 1)
		if i == 7 {
			latency = "bad"
		}
		entries[i] = logproto.Entry{
			Timestamp:          base.Add(time.Duration(i) * time.Second),
			Line:               fmt.Sprintf("level=info number=%d", i),
			StructuredMetadata: []logproto.LabelAdapter{{Name: "latency", Value: latency}, {Name: "status", Value: fmt.Sprint(200 + i%2)}},
		}
	}
	lbs := labels.FromStrings("job", "paged-test")
	metric := labels.NewBuilder(lbs).Set(model.MetricNameLabel, "logs").Labels()
	makeStore := func(paged bool) Store {
		s := getLocalStore(t.TempDir(), cm)
		t.Cleanup(s.Stop)
		// Deliberate overlap: duplicate samples must deduplicate across v4/v5.
		for i, rows := range [][]logproto.Entry{entries[:8], entries[6:]} {
			var enc chunkenc.Chunk
			if paged && i == 1 {
				var err error
				enc, err = chunkenc.BuildPagedChunk(rows, []int{len(rows)}, compression.Snappy)
				require.NoError(t, err)
			} else {
				m := chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.Snappy, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 1<<20)
				for j := range rows {
					_, err := m.Append(&rows[j])
					require.NoError(t, err)
				}
				require.NoError(t, m.Close())
				enc = m
			}
			lo, hi := enc.Bounds()
			c := chunk.NewChunk("fake", client.Fingerprint(lbs), metric, chunkenc.NewFacade(enc, 0, 0), model.TimeFromUnixNano(lo.UnixNano()), model.TimeFromUnixNano(hi.UnixNano()), 0)
			require.NoError(t, c.Encode())
			require.NoError(t, s.Put(user.InjectOrgID(context.Background(), "fake"), []chunk.Chunk{c}))
		}
		return s
	}
	legacy, mixed := makeStore(false), makeStore(true)
	queries := []string{
		`sum(count_over_time({job="paged-test"}[20s]))`,
		`sum(rate({job="paged-test"}[20s]))`,
		`sum(bytes_over_time({job="paged-test"}[20s]))`,
		`sum by (status) (count_over_time({job="paged-test"}[20s]))`,
		`sum(count_over_time({job="paged-test"} | status="201" [20s]))`,
		`sum(sum_over_time({job="paged-test"} | unwrap latency | __error__="" [20s]))`,
		`sum(sum_over_time({job="paged-test"} | unwrap latency [20s]))`,
		`sum(count_over_time({job="paged-test"} |= "number=7" [20s]))`,
		`sum(count_over_time({job="paged-test"} | logfmt | number="7" [20s]))`,
		`sum(bytes_over_time({job="paged-test"} | line_format "{{.status}}" [20s]))`,
		`{job="paged-test"}`, `{job="paged-test"} |= "number=7"`,
	}
	for _, version := range []uint8{0, util.SampleHashV2} {
		qctx := util.WithSampleHashVersion(user.InjectOrgID(context.Background(), "fake"), version)
		engines := []logql.Engine{logql.NewEngine(logql.EngineOpts{}, legacy, logql.NoLimits, kitlog.NewNopLogger()), logql.NewEngine(logql.EngineOpts{}, mixed, logql.NoLimits, kitlog.NewNopLogger())}
		for _, query := range queries {
			t.Run(fmt.Sprintf("hash%d/%s", version, query), func(t *testing.T) {
				lo, hi, step := base.Add(12*time.Second), base.Add(14*time.Second), time.Second
				if _, err := syntax.ParseSampleExpr(query); err != nil {
					lo, hi, step = base, base.Add(12*time.Second), 0
				}
				params, err := logql.NewLiteralParams(query, lo, hi, step, 0, logproto.FORWARD, 100, nil, nil)
				require.NoError(t, err)
				want, werr := engines[0].Query(params).Exec(qctx)
				got, gerr := engines[1].Query(params).Exec(qctx)
				require.Equal(t, fmt.Sprint(werr), fmt.Sprint(gerr))
				if werr == nil {
					require.Equal(t, want.Data, got.Data)
					require.Equal(t, want.Warnings, got.Warnings)
				}
				if step == 0 {
					params, err = logql.NewLiteralParams(query, lo, hi, step, 0, logproto.BACKWARD, 100, nil, nil)
					require.NoError(t, err)
					want, werr = engines[0].Query(params).Exec(qctx)
					got, gerr = engines[1].Query(params).Exec(qctx)
					require.NoError(t, werr)
					require.NoError(t, gerr)
					require.Equal(t, want.Data, got.Data)
				}
			})
		}
		// Both batch orders and deletion filters must retain the same samples.
		for _, order := range []logproto.SampleOrder{logproto.SAMPLE_ORDER_BY_TIMESTAMP, logproto.SAMPLE_ORDER_BY_STREAM} {
			query := `count_over_time({job="paged-test"}[20s])`
			req := &logproto.SampleQueryRequest{Selector: query, Start: base, End: base.Add(12 * time.Second), Order: order, Plan: testutil.MustPlan(query), Deletes: []*logproto.Delete{{Selector: `{job="paged-test"} |= "number=7"`, Start: base.UnixNano(), End: base.Add(12 * time.Second).UnixNano()}}}
			read := func(s Store) map[string][]logproto.Sample {
				it, err := s.SelectSamples(qctx, logql.SelectSampleParams{SampleQueryRequest: req})
				require.NoError(t, err)
				out := map[string][]logproto.Sample{}
				for it.Next() {
					out[it.Labels()] = append(out[it.Labels()], it.At())
				}
				require.NoError(t, it.Err())
				require.NoError(t, it.Close())
				return out
			}
			require.Equal(t, read(legacy), read(mixed))
		}
		for _, tc := range []struct {
			wrapper, disabled bool
			want              int
		}{
			{true, false, 11}, {true, true, 12}, {false, true, 11},
		} {
			var results []map[string][]logproto.Sample
			for _, store := range []Store{legacy, mixed} {
				s := store.(*LokiStore)
				if tc.wrapper {
					s.SetExtractorWrapper(pagedBodyWrapper{})
				} else {
					s.SetChunkFilterer(pagedBodyFilter{})
				}
				requestCtx := qctx
				if tc.disabled {
					requestCtx = httpreq.InjectHeader(requestCtx, httpreq.LokiDisablePipelineWrappersHeader, "true")
				}
				query := `count_over_time({job="paged-test"}[20s])`
				it, err := s.SelectSamples(requestCtx, logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{Selector: query, Start: base, End: base.Add(12 * time.Second), Plan: testutil.MustPlan(query)}})
				require.NoError(t, err)
				out := map[string][]logproto.Sample{}
				count := 0
				for it.Next() {
					out[it.Labels()] = append(out[it.Labels()], it.At())
					count++
				}
				require.NoError(t, it.Err())
				require.NoError(t, it.Close())
				require.Equal(t, tc.want, count)
				results = append(results, out)
				s.SetExtractorWrapper(nil)
				s.SetChunkFilterer(nil)
			}
			require.Equal(t, results[0], results[1])
		}
	}
}

type pagedBodyFilter struct{}

func (pagedBodyFilter) ForRequest(context.Context) chunk.Filterer   { return pagedBodyFilter{} }
func (pagedBodyFilter) ShouldFilter(labels.Labels) bool             { return false }
func (pagedBodyFilter) ShouldFilterReadingLines(labels.Labels) bool { return false }
func (pagedBodyFilter) RequiredLabelNames() []string                { return nil }
func (pagedBodyFilter) PushableLabelMatchers() []*labels.Matcher    { return nil }
func (pagedBodyFilter) LineFilterForStream(labels.Labels) func([]byte) bool {
	return func(line []byte) bool { return strings.Contains(string(line), "number=7") }
}

type pagedBodyWrapper struct{}

func (pagedBodyWrapper) Wrap(_ context.Context, ex lokilog.SampleExtractor, _, _ string) lokilog.SampleExtractor {
	return chunk.SetupLineFilterExtractor(pagedBodyFilter{}, ex)
}

// Direct LazyChunk reads additionally make body-skipping observable. The full
// store test above includes decoding anew from disk on each query.
func TestPagedStoreProjectionBodyReads(t *testing.T) {
	for _, version := range []uint8{0, util.SampleHashV2} {
		entry := logproto.Entry{Timestamp: time.Unix(1, 0), Line: "original line", StructuredMetadata: []logproto.LabelAdapter{{Name: "status", Value: "200"}}}
		c, err := chunkenc.BuildPagedChunk([]logproto.Entry{entry}, []int{1}, compression.Snappy)
		require.NoError(t, err)
		expr, err := syntax.ParseSampleExpr(`count_over_time({job="test"}[1m])`)
		require.NoError(t, err)
		p, err := sampleProjection(expr, false)
		require.NoError(t, err)
		ex, err := expr.Extractor()
		require.NoError(t, err)
		ctx := chunkenc.ContextWithProjectionPlan(util.WithSampleHashVersion(context.Background(), version), p)
		it := c.SampleIterator(ctx, time.Unix(0, 0), time.Unix(2, 0), ex.ForStream(labels.FromStrings("job", "test")))
		for it.Next() {
		}
		require.NoError(t, it.Err())
		require.NoError(t, it.Close())
		if version == util.SampleHashV2 {
			require.Zero(t, c.DecodeStats().BodyBytes)
		} else {
			require.Positive(t, c.DecodeStats().BodyBytes)
		}
	}
}
