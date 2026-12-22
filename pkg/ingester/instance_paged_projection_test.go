package ingester

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
)

// Exercise the receiver's demand analysis through instance.QuerySample. Native
// cut pages and the remaining writable head must agree with v4 on both identity
// contracts; no context projection injected by the test may bypass this path.
func TestInstancePagedProjection(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	rows := make([]logproto.Entry, 9)
	byTimestamp := map[int64]string{}
	for n := range rows {
		rows[n] = logproto.Entry{Timestamp: base.Add(time.Duration(n) * time.Millisecond), Line: fmt.Sprintf("number=%d message=%s", n, strings.Repeat("x", 80)), StructuredMetadata: []logproto.LabelAdapter{{Name: "status", Value: fmt.Sprint(200 + n%2)}, {Name: "latency", Value: fmt.Sprint(n + 1)}}}
		byTimestamp[rows[n].Timestamp.UnixNano()] = rows[n].Line
	}
	newLive := func(paged bool) *instance {
		i := newEmptyInstance(t)
		i.cfg.BlockSize = 512
		i.cfg.TargetChunkSize = 1 << 20
		i.cfg.SyncPeriod = 0
		i.cfg.parsedEncoding = compression.Snappy
		period := defaultPeriodConfigs[0]
		if paged {
			period.ChunkFormatVersion = "v5"
		}
		i.schemaconfig = &config.SchemaConfig{Configs: []config.PeriodConfig{period}}
		require.NoError(t, i.Push(context.Background(), &logproto.PushRequest{Streams: []logproto.Stream{{Labels: `{job="paged-live"}`, Entries: rows}}}))
		require.NoError(t, i.streams.ForEach(func(s *stream) (bool, error) {
			require.Len(t, s.chunks, 1)
			require.False(t, s.chunks[0].closed)
			require.Positive(t, s.chunks[0].chunk.BlockCount(), "test must read native cut pages, not just the writable head")
			want := chunkenc.ChunkFormatV4
			if paged {
				want = chunkenc.ChunkFormatV5
			}
			require.Equal(t, want, s.chunks[0].chunk.Format())
			return true, nil
		}))
		return i
	}
	v4, v5 := newLive(false), newLive(true)
	for _, version := range []uint8{0, util.SampleHashV2} {
		ctx := util.WithSampleHashVersion(user.InjectOrgID(context.Background(), "fake"), version)
		for _, tc := range []struct {
			name, query, gate string
			want              int
		}{
			{"count", `count_over_time({job="paged-live"}[1m])`, "", 9},
			{"bytes", `bytes_over_time({job="paged-live"}[1m])`, "", 9},
			{"metadata", `count_over_time({job="paged-live"} | status="201" [1m])`, "", 4},
			{"unwrap", `sum_over_time({job="paged-live"} | unwrap latency | __error__="" [1m])`, "", 9},
			{"body", `count_over_time({job="paged-live"} |= "number=7" [1m])`, "", 1},
			{"line-format", `bytes_over_time({job="paged-live"} | line_format "{{.status}}" [1m])`, "", 9},
			{"delete", `count_over_time({job="paged-live"}[1m])`, "delete", 8},
			{"opaque-wrapper", `count_over_time({job="paged-live"}[1m])`, "wrapper", 8},
			{"disabled-wrapper", `count_over_time({job="paged-live"}[1m])`, "disabled", 9},
			{"chunk-filter", `count_over_time({job="paged-live"}[1m])`, "chunk-filter", 8},
		} {
			t.Run(fmt.Sprintf("hash%d/%s", version, tc.name), func(t *testing.T) {
				var results []map[string][]logproto.Sample
				for _, i := range []*instance{v4, v5} {
					i.extractorWrapper = nil
					i.chunkFilter = nil
					qctx := ctx
					req := &logproto.SampleQueryRequest{Selector: tc.query, Start: base, End: base.Add(time.Second), Plan: testutil.MustPlan(tc.query)}
					switch tc.gate {
					case "delete":
						req.Deletes = []*logproto.Delete{{Selector: `{job="paged-live"} |= "number=7"`, Start: base.UnixNano(), End: base.Add(time.Second).UnixNano()}}
					case "wrapper":
						i.extractorWrapper = livePagedBodyWrapper{}
					case "disabled":
						i.extractorWrapper = livePagedBodyWrapper{}
						qctx = httpreq.InjectHeader(qctx, httpreq.LokiDisablePipelineWrappersHeader, "true")
					case "chunk-filter":
						i.chunkFilter = livePagedBodyFilter{}
						qctx = httpreq.InjectHeader(qctx, httpreq.LokiDisablePipelineWrappersHeader, "true")
					}
					it, err := i.QuerySample(qctx, logql.SelectSampleParams{SampleQueryRequest: req})
					require.NoError(t, err)
					out := map[string][]logproto.Sample{}
					count := 0
					hasher := util.NewSampleHasher(ctx)
					for it.Next() {
						sample := it.At()
						out[it.Labels()] = append(out[it.Labels()], sample)
						count++
						require.Equal(t, hasher.Hash(it.Labels(), []byte(byTimestamp[sample.Timestamp])), sample.Hash, "original-line identity must be preserved")
					}
					require.NoError(t, it.Err())
					require.NoError(t, it.Close())
					require.Equal(t, tc.want, count)
					results = append(results, out)
				}
				require.Equal(t, results[0], results[1])
			})
		}
	}
}

type livePagedBodyFilter struct{}

func (livePagedBodyFilter) ForRequest(context.Context) chunk.Filterer   { return livePagedBodyFilter{} }
func (livePagedBodyFilter) ShouldFilter(labels.Labels) bool             { return false }
func (livePagedBodyFilter) ShouldFilterReadingLines(labels.Labels) bool { return false }
func (livePagedBodyFilter) RequiredLabelNames() []string                { return nil }
func (livePagedBodyFilter) PushableLabelMatchers() []*labels.Matcher    { return nil }
func (livePagedBodyFilter) LineFilterForStream(labels.Labels) func([]byte) bool {
	return func(line []byte) bool { return strings.Contains(string(line), "number=7") }
}

type livePagedBodyWrapper struct{}

func (livePagedBodyWrapper) Wrap(_ context.Context, ex log.SampleExtractor, _, _ string) log.SampleExtractor {
	return chunk.SetupLineFilterExtractor(livePagedBodyFilter{}, ex)
}
