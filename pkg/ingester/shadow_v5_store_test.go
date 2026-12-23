package ingester

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	kitlog "github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper"
	storagetypes "github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/validation"
)

// Keep the production flush, filesystem object envelope, TSDB tenant routing,
// store selection, and LogQL evaluation in one test. Auditing Put does not
// replace any store behavior: every accepted write goes to the real store.
func TestShadowV5FlushStoreQuery(t *testing.T) {
	store := newShadowV5LocalStore(t)
	audit := &shadowV5AuditedStore{Store: store, t: t}
	cfg := defaultIngesterTestConfig(t)
	cfg.V5ShadowTenant = shadowV5SourceTenant
	// The source remains a v4 resident chunk; only its flushed shadow is v5.
	ing := &Ingester{
		cfg: cfg, store: audit, logger: kitlog.NewNopLogger(),
		metrics:         newIngesterMetrics(prometheus.NewRegistry(), constants.Loki),
		periodicConfigs: store.GetSchemaConfigs(),
	}
	base := time.Unix(1700000000, 123456789)
	lbs := labels.FromStrings("job", "shadow-test", constants.BackfillLabel, "true")
	fp := client.Fingerprint(lbs)
	rows := make([]logproto.Entry, 12)
	for j := range rows {
		latency := fmt.Sprint(j + 1)
		if j == 7 {
			latency = "bad"
		}
		rows[j] = logproto.Entry{
			Timestamp: base.Add(time.Duration(j) * time.Second),
			Line:      fmt.Sprintf("level=info number=%d payload=%s", j, strings.Repeat("x", 1024)),
			StructuredMetadata: []logproto.LabelAdapter{
				{Name: "status", Value: fmt.Sprint(200 + j%2)},
				{Name: "latency", Value: latency},
				{Name: "original.name", Value: "retained"},
			},
		}
	}
	// Calculate TSDB's v4-compatible logical size from the original input, not
	// from the chunk's own reported size (which would hide accounting bugs).
	wantLogicalBytes := 0
	symbols := map[string]struct{}{}
	for _, row := range rows {
		wantLogicalBytes += len(row.Line) + 8*len(row.StructuredMetadata)
		for _, pair := range row.StructuredMetadata {
			symbols[pair.Name] = struct{}{}
			symbols[pair.Value] = struct{}{}
		}
	}
	for symbol := range symbols {
		wantLogicalBytes += len(symbol)
	}
	makeDesc := func() *chunkDesc {
		c := chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.Snappy, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, 256, 1<<20)
		for j := range rows {
			_, err := c.Append(&rows[j])
			require.NoError(t, err)
		}
		return &chunkDesc{chunk: c, closed: true, ingestedAt: base.Add(time.Hour), reason: flushReasonForced}
	}
	source := makeDesc()
	require.NoError(t, ing.flushChunks(user.InjectOrgID(context.Background(), shadowV5SourceTenant), fp, lbs, []*chunkDesc{source}, &sync.Mutex{}))
	require.Equal(t, byte(chunkenc.ChunkFormatV4), source.chunk.Format(), "shadow conversion must not change the resident source")
	require.False(t, source.flushed.IsZero())
	// Another tenant must remain an ordinary v4 write, without a shadow tenant.
	require.NoError(t, ing.flushChunks(user.InjectOrgID(context.Background(), "control"), fp, lbs, []*chunkDesc{makeDesc()}, &sync.Mutex{}))
	require.Len(t, audit.writes, 3)
	require.Equal(t, []string{shadowV5SourceTenant, shadowV5Tenant, "control"}, []string{audit.writes[0].UserID, audit.writes[1].UserID, audit.writes[2].UserID})

	from, through := util.RoundToMilliseconds(base.Add(-time.Second), base.Add(13*time.Second))
	matcher := labels.MustNewMatcher(labels.MatchEqual, "job", "shadow-test")
	fetched := map[string]chunk.Chunk{}
	for _, tenantID := range []string{shadowV5SourceTenant, shadowV5Tenant, "control", "control-v5", "unrelated"} {
		ctx := user.InjectOrgID(context.Background(), tenantID)
		groups, fetchers, err := store.GetChunks(ctx, tenantID, from, through, chunk.NewPredicate([]*labels.Matcher{matcher}, nil), nil)
		require.NoError(t, err)
		var chunks []chunk.Chunk
		for j, refs := range groups {
			got, err := fetchers[j].FetchChunks(ctx, refs)
			require.NoError(t, err)
			chunks = append(chunks, got...)
		}
		stats, err := store.Stats(ctx, tenantID, from, through, nil, matcher)
		require.NoError(t, err)
		if tenantID == "control-v5" || tenantID == "unrelated" {
			require.Empty(t, chunks)
			require.Zero(t, stats.Chunks)
			require.Zero(t, stats.Entries)
			continue
		}
		require.Len(t, chunks, 1, "tenant %s", tenantID)
		c := chunks[0]
		fetched[tenantID] = c
		require.Equal(t, tenantID, c.UserID)
		require.Equal(t, uint64(fp), c.Fingerprint)
		require.Equal(t, model.TimeFromUnixNano(base.Add(time.Hour).UnixNano()), c.IngestedAt)
		require.Equal(t, uint64(1), stats.Streams)
		require.Equal(t, uint64(1), stats.Chunks)
		require.Equal(t, uint64(len(rows)), stats.Entries)
		require.Equal(t, wantLogicalBytes, c.Data.UncompressedSize())
		require.Equal(t, uint64(math.Round(float64(wantLogicalBytes)/1024))*1024, stats.Bytes, "TSDB must store logical uncompressed bytes rounded per chunk, for both v4 and v5")
		object, err := c.Encoded()
		require.NoError(t, err)
		require.NotEqual(t, uint64(math.Round(float64(len(object))/1024))*1024, stats.Bytes, "the fixture must distinguish index size from compressed object size")
		encoded := c.Data.(*chunkenc.Facade).LokiChunk()
		if tenantID == shadowV5Tenant {
			require.IsType(t, &chunkenc.PagedChunk{}, encoded)
		} else {
			require.IsType(t, &chunkenc.MemChunk{}, encoded)
			require.Equal(t, byte(chunkenc.ChunkFormatV4), encoded.(*chunkenc.MemChunk).Format())
		}
	}
	require.Equal(t, fetched[shadowV5SourceTenant].From, fetched[shadowV5Tenant].From)
	require.Equal(t, fetched[shadowV5SourceTenant].Through, fetched[shadowV5Tenant].Through)
	require.Equal(t, fetched[shadowV5SourceTenant].Metric, fetched[shadowV5Tenant].Metric)
	require.NotEqual(t, fetched[shadowV5SourceTenant].Checksum, fetched[shadowV5Tenant].Checksum)
	// Check exact per-write statistics before publication: a read/write shipper
	// temporarily exposes both retained and published index copies, whose chunk
	// statistics may overlap. Queries below also exercise the published indexes.
	require.NoError(t, store.FlushIndexes(context.Background()))

	engine := logql.NewEngine(logql.EngineOpts{}, store, logql.NoLimits, kitlog.NewNopLogger())
	queries := []string{
		`sum(count_over_time({job="shadow-test"}[20s]))`,
		`sum(bytes_over_time({job="shadow-test"}[20s]))`,
		`sum by (status) (count_over_time({job="shadow-test"}[20s]))`,
		`sum(count_over_time({job="shadow-test"} | status="201" [20s]))`,
		`sum(sum_over_time({job="shadow-test"} | unwrap latency | __error__="" [20s]))`,
		`sum(sum_over_time({job="shadow-test"} | unwrap latency [20s]))`,
		`sum(count_over_time({job="shadow-test"} |= "number=7" [20s]))`,
		`sum(count_over_time({job="shadow-test"} | logfmt | number="7" [20s]))`,
		`{job="shadow-test"}`,
		`{job="shadow-test"} |= "number=7"`,
	}
	for _, version := range []uint8{0, util.SampleHashV2} {
		for _, query := range queries {
			t.Run(fmt.Sprintf("hash%d/%s", version, query), func(t *testing.T) {
				lo, hi, step := base.Add(12*time.Second), base.Add(14*time.Second), time.Second
				directions := []logproto.Direction{logproto.FORWARD}
				if _, err := syntax.ParseSampleExpr(query); err != nil {
					lo, hi, step = base.Add(-time.Second), base.Add(13*time.Second), 0
					directions = append(directions, logproto.BACKWARD)
				}
				for _, direction := range directions {
					run := func(tenantID string) (logqlmodel.Result, error) {
						params, err := logql.NewLiteralParams(query, lo, hi, step, 0, direction, 100, nil, nil)
						require.NoError(t, err)
						ctx := util.WithSampleHashVersion(user.InjectOrgID(context.Background(), tenantID), version)
						return engine.Query(params).Exec(ctx)
					}
					want, werr := run(shadowV5SourceTenant)
					got, gerr := run(shadowV5Tenant)
					require.Equal(t, fmt.Sprint(werr), fmt.Sprint(gerr))
					if werr == nil {
						require.NotEmpty(t, want.Data)
						require.Equal(t, want.Data, got.Data)
						require.Equal(t, want.Warnings, got.Warnings)
					}
				}
			})
		}
	}
}

type shadowV5AuditedStore struct {
	storage.Store
	t      *testing.T
	writes []chunk.Chunk
}

func (s *shadowV5AuditedStore) Put(ctx context.Context, chunks []chunk.Chunk) error {
	tenantID, err := user.ExtractOrgID(ctx)
	require.NoError(s.t, err)
	for _, c := range chunks {
		require.Equal(s.t, tenantID, c.UserID, "storage context and object/index tenant must agree")
	}
	if err := s.Store.Put(ctx, chunks); err != nil {
		return err
	}
	s.writes = append(s.writes, chunks...)
	return nil
}

func newShadowV5LocalStore(t *testing.T) storage.Store {
	t.Helper()
	dir := t.TempDir()
	limits, err := validation.NewOverrides(validation.Limits{MaxQueryLength: model.Duration(6000 * time.Hour)}, nil)
	require.NoError(t, err)
	cfg := storage.Config{
		FSConfig: local.FSConfig{Directory: filepath.Join(dir, "chunks")},
		TSDBShipperConfig: indexshipper.Config{
			ActiveIndexDirectory: filepath.Join(dir, "index"), CacheLocation: filepath.Join(dir, "cache"),
			ResyncInterval: time.Minute, IngesterDBRetainPeriod: time.Minute,
			IngesterName: "shadow-test", IndexReaderMode: indexshipper.DefaultIndexReaderMode, Mode: indexshipper.ModeReadWrite,
		},
		MaxChunkBatchSize: 10,
	}
	schema := config.SchemaConfig{Configs: []config.PeriodConfig{{
		From: config.DayTime{Time: 0}, IndexType: storagetypes.IndexTypeTSDB, ObjectType: storagetypes.StorageTypeFileSystem, Schema: "v14",
		IndexTables: config.IndexPeriodicTableConfig{PathPrefix: "index/", PeriodicTableConfig: config.PeriodicTableConfig{Prefix: "index_", Period: 24 * time.Hour}},
	}}}
	cm := storage.NewClientMetrics()
	store, err := storage.NewStore(cfg, config.ChunkStoreConfig{}, schema, limits, cm, nil, kitlog.NewNopLogger(), constants.Loki)
	require.NoError(t, err)
	t.Cleanup(func() { store.Stop(); cm.Unregister() })
	return store
}
