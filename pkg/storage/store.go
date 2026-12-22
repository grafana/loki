package storage

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/tenant"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"go.opentelemetry.io/otel"

	"github.com/grafana/loki/v3/pkg/analytics"
	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/indexgateway"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	lokilog "github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/astmapper"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/congestion"
	"github.com/grafana/loki/v3/pkg/storage/chunk/fetcher"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores"
	"github.com/grafana/loki/v3/pkg/storage/stores/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/series"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb"
	"github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/deletion"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
)

var tracer = otel.Tracer("pkg/storage")

var (
	indexTypeStats  = analytics.NewString("store_index_type")
	objectTypeStats = analytics.NewString("store_object_type")
	schemaStats     = analytics.NewString("store_schema")

	errWritingChunkUnsupported = errors.New("writing chunks is not supported while running store in read-only mode")
)

type SelectStore interface {
	SelectSamples(ctx context.Context, req logql.SelectSampleParams) (iter.SampleIterator, error)
	SelectLogs(ctx context.Context, req logql.SelectLogParams) (iter.EntryIterator, error)
	SelectSeries(ctx context.Context, req logql.SelectLogParams) ([]logproto.SeriesIdentifier, error)
}

type SchemaConfigProvider interface {
	GetSchemaConfigs() []config.PeriodConfig
}

type Instrumentable interface {
	SetExtractorWrapper(wrapper lokilog.SampleExtractorWrapper)

	SetPipelineWrapper(wrapper lokilog.PipelineWrapper)
}

type Store interface {
	stores.Store
	SelectStore
	SchemaConfigProvider
	Instrumentable
	index.Flusher
}

// syncerFlusher is the union of the index store's optional on-demand
// capabilities: flushing the in-memory head to object storage (write side, used
// by the ingester), and refreshing the object-listing cache + downloading newly
// shipped indexes or the indexes it should be query ready for (read side, used
// by the index-gateway). The TSDB store -- the only store implementing any of
// them -- implements all of them, so LokiStore collects them through this
// single interface (see storeForPeriod). The public index.Flusher, index.Syncer
// and index.QueryReadinessEnsurer stay separate so each consumer depends only
// on the capability it uses.
type syncerFlusher interface {
	index.Flusher
	index.Syncer
	index.QueryReadinessEnsurer
}

// namedSyncerFlusher pairs a collected per-period store with its store name, so
// SyncStatuses can label each index's status.
type namedSyncerFlusher struct {
	name string
	syncerFlusher
}

type LokiStore struct {
	stores.Store

	cfg       Config
	storeCfg  config.ChunkStoreConfig
	schemaCfg config.SchemaConfig

	chunkMetrics       *ChunkMetrics
	chunkClientMetrics client.ChunkClientMetrics
	clientMetrics      ClientMetrics
	registerer         prometheus.Registerer

	chunksCache   cache.Cache
	chunksCacheL2 cache.Cache

	limits StoreLimits
	logger log.Logger

	chunkFilterer               chunk.RequestChunkFilterer
	extractorWrapper            lokilog.SampleExtractorWrapper
	pipelineWrapper             lokilog.PipelineWrapper
	congestionControllerFactory func(cfg congestion.Config, logger log.Logger, metrics *congestion.Metrics) congestion.Controller

	metricsNamespace string

	// syncerFlushers are the per-period TSDB index stores collected at
	// construction, used to force the in-memory head to object storage
	// (FlushIndexes), to refresh the object-listing cache + download newly
	// shipped indexes on demand (TriggerSync/SyncStatuses), and to download the
	// indexes they should be query ready for (EnsureQueryReadiness).
	syncerFlushers []namedSyncerFlusher
}

// NewStore creates a new Loki Store using configuration supplied.
func NewStore(cfg Config, storeCfg config.ChunkStoreConfig, schemaCfg config.SchemaConfig,
	limits StoreLimits, clientMetrics ClientMetrics, registerer prometheus.Registerer, logger log.Logger,
	metricsNamespace string,
) (*LokiStore, error) {
	if len(schemaCfg.Configs) != 0 {
		if index := config.ActivePeriodConfig(schemaCfg.Configs); index != -1 && index < len(schemaCfg.Configs) {
			indexTypeStats.Set(schemaCfg.Configs[index].IndexType)
			objectTypeStats.Set(schemaCfg.Configs[index].ObjectType)
			schemaStats.Set(schemaCfg.Configs[index].Schema)
		}
	}

	chunkCacheCfg := storeCfg.ChunkCacheConfig
	chunkCacheCfg.Prefix = "chunks"
	chunksCache, err := cache.New(chunkCacheCfg, registerer, logger, stats.ChunkCache, metricsNamespace)
	if err != nil {
		return nil, err
	}

	chunkCacheCfgL2 := storeCfg.ChunkCacheConfigL2
	chunkCacheCfgL2.Prefix = "chunksl2"
	// TODO(E.Welch) would we want to disambiguate this cache in the stats? I think not but we'd need to change stats.ChunkCache to do so.
	chunksCacheL2, err := cache.New(chunkCacheCfgL2, registerer, logger, stats.ChunkCache, metricsNamespace)
	if err != nil {
		return nil, err
	}

	// Cache is shared by multiple stores, which means they will try and Stop
	// it more than once.  Wrap in a StopOnce to prevent this.
	chunksCache = cache.StopOnce(chunksCache)
	chunksCacheL2 = cache.StopOnce(chunksCacheL2)

	err = schemaCfg.Load()
	if err != nil {
		return nil, errors.Wrap(err, "error loading schema config")
	}
	stores := stores.NewCompositeStore(limits)
	cfg.TSDBShipperConfig.InitSeriesReadWorkerSlots()

	s := &LokiStore{
		Store:     stores,
		cfg:       cfg,
		storeCfg:  storeCfg,
		schemaCfg: schemaCfg,

		congestionControllerFactory: congestion.NewController,

		chunkClientMetrics: client.NewChunkClientMetrics(registerer),
		clientMetrics:      clientMetrics,
		chunkMetrics:       NewChunkMetrics(registerer, cfg.MaxChunkBatchSize),
		registerer:         registerer,

		chunksCache:   chunksCache,
		chunksCacheL2: chunksCacheL2,

		logger: logger,
		limits: limits,

		metricsNamespace: metricsNamespace,
	}
	if err := s.init(); err != nil {
		return nil, err
	}
	return s, nil
}

// FlushIndexes forces every writable index store collected at construction to
// build and ship its in-memory indexes (the TSDB head) to object storage.
func (s *LokiStore) FlushIndexes(ctx context.Context) error {
	for _, sf := range s.syncerFlushers {
		if err := sf.FlushIndexes(ctx); err != nil {
			return err
		}
	}
	return nil
}

// TriggerSync starts a background index sync on every readable index store
// collected at construction, returning true if any started a new sync.
func (s *LokiStore) TriggerSync() bool {
	started := false
	for _, sf := range s.syncerFlushers {
		if sf.TriggerSync() {
			started = true
		}
	}
	return started
}

// EnsureQueryReadiness downloads the missing indexes of every readable index
// store.
func (s *LokiStore) EnsureQueryReadiness(ctx context.Context) error {
	for _, sf := range s.syncerFlushers {
		if err := sf.EnsureQueryReadiness(ctx); err != nil {
			return err
		}
	}
	return nil
}

// SyncStatuses reports the sync status of each per-period index store, labeled
// with that store's name -- one entry per index the store syncs.
func (s *LokiStore) SyncStatuses() []index.SyncStatus {
	statuses := make([]index.SyncStatus, 0, len(s.syncerFlushers))
	for _, sf := range s.syncerFlushers {
		st := sf.SyncStatus()
		st.Name = sf.name
		statuses = append(statuses, st)
	}
	return statuses
}

func (s *LokiStore) init() error {
	for i, p := range s.schemaCfg.Configs {
		chunkClient, err := s.chunkClientForPeriod(p)
		if err != nil {
			return err
		}
		f, err := fetcher.New(s.chunksCache, s.chunksCacheL2, s.storeCfg.ChunkCacheStubs(), s.schemaCfg, chunkClient, s.storeCfg.L2ChunkCacheHandoff, s.storeCfg.SkipQueryWritebackOlderThan)
		if err != nil {
			return err
		}

		periodEndTime := config.DayTime{Time: math.MaxInt64}
		if i < len(s.schemaCfg.Configs)-1 {
			periodEndTime = config.DayTime{Time: s.schemaCfg.Configs[i+1].From.Add(-time.Millisecond)}
		}
		w, idx, stop, err := s.storeForPeriod(p, p.GetIndexTableNumberRange(periodEndTime), chunkClient, f)
		if err != nil {
			return err
		}

		// s.Store is always assigned the CompositeStore implementation of the Store interface
		s.Store.(*stores.CompositeStore).AddStore(p.From.Time, f, idx, w, stop)
	}

	if s.cfg.EnableAsyncStore {
		s.Store = NewAsyncStore(s.cfg.AsyncStoreConfig, s.Store, s.schemaCfg)
	}

	return nil
}

func (s *LokiStore) chunkClientForPeriod(p config.PeriodConfig) (client.Client, error) {
	objectStoreType := p.ObjectType
	if objectStoreType == "" {
		objectStoreType = p.IndexType
	}

	component := "chunk-store-" + p.From.String()
	chunkClientReg := prometheus.WrapRegistererWith(
		prometheus.Labels{"component": component}, s.registerer)
	chunks, err := NewChunkClient(objectStoreType, component, s.cfg, s.schemaCfg, p, chunkClientReg, s.clientMetrics, s.logger)
	if err != nil {
		return nil, errors.Wrap(err, "error creating object client")
	}

	chunks = client.NewMetricsChunkClient(chunks, s.chunkClientMetrics)
	return chunks, nil
}

func shouldUseIndexGatewayClient(cfg indexshipper.Config) bool {
	if cfg.Mode != indexshipper.ModeReadOnly || cfg.IndexGatewayClientConfig.Disabled {
		return false
	}

	gatewayCfg := cfg.IndexGatewayClientConfig
	if gatewayCfg.Mode == indexgateway.SimpleMode && gatewayCfg.Address == "" {
		return false
	}

	return true
}

func (s *LokiStore) storeForPeriod(p config.PeriodConfig, tableRange config.TableRange, chunkClient client.Client, f *fetcher.Fetcher) (stores.ChunkWriter, index.ReaderWriter, func(), error) {
	// currently we only support one index type "tsdb" so all the code below here applies to tsdb only. this method will need to be improved should we ever support another type
	if !slices.Contains(types.SupportedIndexTypes, p.IndexType) {
		return nil, nil, nil, fmt.Errorf("unsupported index type %s for schema period starting at %s", p.IndexType, p.From.String())
	}

	component := fmt.Sprintf("index-store-%s-%s", p.IndexType, p.From.String())
	indexClientReg := prometheus.WrapRegistererWith(prometheus.Labels{"component": component}, s.registerer)
	indexClientLogger := log.With(s.logger, "index-store", fmt.Sprintf("%s-%s", p.IndexType, p.From.String()))

	if shouldUseIndexGatewayClient(s.cfg.TSDBShipperConfig) {
		// inject the index-gateway client into the index store
		// Each period gets its own client, which needs the period's tables to
		// route requests by table.
		gwCfg := s.cfg.TSDBShipperConfig.IndexGatewayClientConfig
		gwCfg.TableRange = tableRange
		gw, err := indexgateway.NewGatewayClient(gwCfg, indexClientReg, s.limits, indexClientLogger, s.metricsNamespace)
		if err != nil {
			return nil, nil, nil, err
		}
		idx := series.NewIndexGatewayClientStore(gw, indexClientLogger)

		return failingChunkWriter{}, index.NewMonitoredReaderWriter(idx, indexClientReg), func() {
			f.Stop()
			gw.Stop()
		}, nil
	}

	objectClient, err := NewObjectClient(p.ObjectType, component, s.cfg, s.clientMetrics)
	if err != nil {
		return nil, nil, nil, err
	}

	name := fmt.Sprintf("%s_%s", p.ObjectType, p.From.String())
	shipperCfg, prefix := s.cfg.TSDBShipperConfig.ForPeriod(p)
	indexReaderWriter, stopTSDBStoreFunc, err := tsdb.NewStore(name, prefix, shipperCfg, s.schemaCfg, objectClient, s.limits, tableRange, indexClientReg, s.registerer, indexClientLogger)
	if err != nil {
		return nil, nil, nil, err
	}

	// Collect the TSDB index store's on-demand capabilities -- flushing the
	// in-memory head to object storage (used by the ingester) and refreshing the
	// listing + downloading newly shipped or query ready indexes (used by the
	// index-gateway) -- captured here before the monitored-reader-writer wrap,
	// which implements none of them.
	//
	// We deliberately keep these off the index.Reader/Writer/ReaderWriter
	// interfaces: those are also implemented by stores with nothing to flush or
	// sync -- e.g. the read-only index-gateway client store (which only stubs
	// IndexChunk) and the monitored wrapper -- so putting them there would force
	// meaningless no-ops onto every store. Instead we treat them as optional
	// capabilities and collect only the stores that implement them. The TSDB store
	// (today the only such store) implements all of them, so a single
	// syncerFlusher assertion collects it for every use.
	if sf, ok := indexReaderWriter.(syncerFlusher); ok {
		s.syncerFlushers = append(s.syncerFlushers, namedSyncerFlusher{name: name, syncerFlusher: sf})
	}

	indexReaderWriter = index.NewMonitoredReaderWriter(indexReaderWriter, indexClientReg)
	chunkWriter := stores.NewChunkWriter(f, s.schemaCfg, indexReaderWriter, s.storeCfg.DisableIndexDeduplication)

	return chunkWriter, indexReaderWriter,
		func() {
			f.Stop()
			chunkClient.Stop()
			stopTSDBStoreFunc()
			objectClient.Stop()
		}, nil
}

// decodeReq sanitizes an incoming request, rounds bounds, appends the __name__ matcher,
// and adds the "__cortex_shard__" label if this is a sharded query.
// todo(cyriltovena) refactor this.
func decodeReq(req logql.QueryParams) ([]*labels.Matcher, model.Time, model.Time, error) {
	expr, err := req.LogSelector()
	if err != nil {
		return nil, 0, 0, err
	}

	matchers := expr.Matchers()
	nameLabelMatcher, err := labels.NewMatcher(labels.MatchEqual, model.MetricNameLabel, "logs")
	if err != nil {
		return nil, 0, 0, err
	}
	matchers = append(matchers, nameLabelMatcher)
	matchers, err = injectShardLabel(req.GetShards(), matchers)
	if err != nil {
		return nil, 0, 0, err
	}
	from, through := util.RoundToMilliseconds(req.GetStart(), req.GetEnd())
	return matchers, from, through, nil
}

// TODO(owen-d): refactor this. Injecting shard labels via matchers is a big hack and we shouldn't continue
// doing it, _but_ it requires adding `fingerprintfilter` support to much of our storage interfaces
// or a way to transform the base store into a more specialized variant.
func injectShardLabel(shards []string, matchers []*labels.Matcher) ([]*labels.Matcher, error) {
	if shards != nil {
		parsed, _, err := logql.ParseShards(shards)
		if err != nil {
			return nil, err
		}
		for _, s := range parsed {
			shardMatcher, err := labels.NewMatcher(
				labels.MatchEqual,
				astmapper.ShardLabel,
				s.String(),
			)
			if err != nil {
				return nil, err
			}
			matchers = append(matchers, shardMatcher)
			break // nolint:staticcheck
		}
	}
	return matchers, nil
}

func (s *LokiStore) SetChunkFilterer(chunkFilterer chunk.RequestChunkFilterer) {
	s.chunkFilterer = chunkFilterer
	s.Store.SetChunkFilterer(chunkFilterer)
}

func (s *LokiStore) SetExtractorWrapper(wrapper lokilog.SampleExtractorWrapper) {
	s.extractorWrapper = wrapper
}

func (s *LokiStore) SetPipelineWrapper(wrapper lokilog.PipelineWrapper) {
	s.pipelineWrapper = wrapper
}

// lazyChunks is an internal function used to resolve a set of lazy chunks from the store without actually loading them.
func (s *LokiStore) lazyChunks(
	ctx context.Context,
	from, through model.Time,
	predicate chunk.Predicate,
	storeChunksOverride *logproto.ChunkRefGroup,
	hintRanges iter.HintTimeRanges,
) ([]*LazyChunk, error) {
	userID, err := tenant.TenantID(ctx)
	if err != nil {
		return nil, err
	}

	if hintRanges.Enabled() {
		hintFrom, hintThrough, ok := hintRanges.Bounds()
		if !ok {
			return nil, nil
		}
		from, through = util.RoundToMilliseconds(hintFrom, hintThrough)
	}

	stats := stats.FromContext(ctx)

	start := time.Now()
	chks, fetchers, err := s.GetChunks(ctx, userID, from, through, predicate, storeChunksOverride)
	stats.AddChunkRefsFetchTime(time.Since(start))

	if err != nil {
		return nil, err
	}

	var prefiltered int
	var filtered int
	for i := range chks {
		prefiltered += len(chks[i])
		stats.AddChunksRef(int64(len(chks[i])))
		chks[i] = filterChunksByTime(from, through, chks[i])
		chks[i] = filterChunksByHintRanges(chks[i], hintRanges)
		filtered += len(chks[i])
	}
	stats.AddChunksScanned(int64(filtered))

	if storeChunksOverride != nil {
		s.chunkMetrics.refsBypassed.Add(float64(len(storeChunksOverride.Refs)))
	}
	s.chunkMetrics.refs.WithLabelValues(statusDiscarded).Add(float64(prefiltered - filtered))
	s.chunkMetrics.refs.WithLabelValues(statusMatched).Add(float64(filtered))

	// creates lazychunks with chunks ref.
	lazyChunks := make([]*LazyChunk, 0, filtered)
	for i := range chks {
		for _, c := range chks[i] {
			lazyChunks = append(lazyChunks, &LazyChunk{Chunk: c, Fetcher: fetchers[i]})
		}
	}
	return lazyChunks, nil
}

func (s *LokiStore) SelectSeries(ctx context.Context, req logql.SelectLogParams) ([]logproto.SeriesIdentifier, error) {
	userID, err := tenant.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	// decodeReq resolves matchers from Plan.AST only. Callers that have not been
	// migrated yet set the deprecated Selector field instead, so parse it into a plan.
	if (req.Plan == nil || req.Plan.AST == nil) && req.Selector != "" {
		expr, err := syntax.ParseExpr(req.Selector)
		if err != nil {
			return nil, err
		}
		cpy := *req.QueryRequest
		cpy.Plan = &plan.QueryPlan{AST: expr}
		req = logql.SelectLogParams{QueryRequest: &cpy}
	}

	var from, through model.Time
	var matchers []*labels.Matcher

	// The Loki parser doesn't allow for an empty label matcher but for the Series API
	// we allow this to select all series in the time range.
	if req.Plan == nil || req.Plan.AST == nil {
		from, through = util.RoundToMilliseconds(req.Start, req.End)
		nameLabelMatcher, err := labels.NewMatcher(labels.MatchEqual, model.MetricNameLabel, "logs")
		if err != nil {
			return nil, err
		}
		matchers = []*labels.Matcher{nameLabelMatcher}
		matchers, err = injectShardLabel(req.GetShards(), matchers)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		matchers, from, through, err = decodeReq(req)
		if err != nil {
			return nil, err
		}
	}
	series, err := s.GetSeries(ctx, userID, from, through, matchers...)
	if err != nil {
		return nil, err
	}
	result := make([]logproto.SeriesIdentifier, len(series))
	for i, s := range series {
		result[i] = logproto.SeriesIdentifierFromLabels(s)
	}
	return result, nil
}

// SelectLogs returns an iterator that will query the store for more chunks while iterating instead of fetching all chunks upfront
// for that request.
func (s *LokiStore) SelectLogs(ctx context.Context, req logql.SelectLogParams) (iter.EntryIterator, error) {
	ctx = chunkenc.ContextWithProjectionPlan(ctx, chunkenc.ProjectionPlan{NeedBody: true, NeedMetadata: true})
	matchers, from, through, err := decodeReq(req)
	if err != nil {
		return nil, err
	}

	hintRanges := iter.NewHintTimeRanges(req.GetHintRanges(), req.Start, req.End)
	lazyChunks, err := s.lazyChunks(ctx, from, through, chunk.NewPredicate(matchers, req.Plan), req.GetStoreChunks(), hintRanges)
	if err != nil {
		return nil, err
	}

	if len(lazyChunks) == 0 {
		return iter.NoopEntryIterator, nil
	}

	expr, err := req.LogSelector()
	if err != nil {
		return nil, err
	}

	pipeline, err := expr.Pipeline()
	if err != nil {
		return nil, err
	}

	pipeline, err = deletion.SetupPipeline(req, pipeline)
	if err != nil {
		return nil, err
	}

	var chunkFilterer chunk.Filterer
	if s.chunkFilterer != nil {
		chunkFilterer = s.chunkFilterer.ForRequest(ctx)
	}
	// Before the pipeline wrapper, which a request header can disable.
	pipeline = chunk.SetupLineFilterPipeline(chunkFilterer, pipeline)

	if s.pipelineWrapper != nil && httpreq.ExtractHeader(ctx, httpreq.LokiDisablePipelineWrappersHeader) != "true" {
		userID, err := tenant.TenantID(ctx)
		if err != nil {
			return nil, err
		}

		pipeline = s.pipelineWrapper.Wrap(ctx, pipeline, req.Plan.String(), userID)
	}

	return newLogBatchIterator(ctx, s.schemaCfg, s.chunkMetrics, lazyChunks, s.cfg.MaxChunkBatchSize, matchers, pipeline, req.Direction, req.Start, req.End, chunkFilterer, hintRanges)
}

func (s *LokiStore) SelectSamples(ctx context.Context, req logql.SelectSampleParams) (iter.SampleIterator, error) {
	matchers, from, through, err := decodeReq(req)
	if err != nil {
		return nil, err
	}

	hintRanges := iter.NewHintTimeRanges(req.GetHintRanges(), req.Start, req.End)
	lazyChunks, err := s.lazyChunks(ctx, from, through, chunk.NewPredicate(matchers, req.Plan), req.GetStoreChunks(), hintRanges)
	if err != nil {
		return nil, err
	}

	if len(lazyChunks) == 0 {
		return iter.NoopSampleIterator, nil
	}

	expr, err := req.Expr()
	if err != nil {
		return nil, err
	}

	extractor, err := expr.Extractor()
	if err != nil {
		return nil, err
	}
	// A literal or a vector expression produces samples without reading logs, so its
	// extractor is nil and there is no chunk worth touching. The plan is
	// caller-supplied, so guard rather than assume such a request never arrives.
	//
	// Guard before SetupExtractor: given deletes it wraps the nil extractor into a
	// non-nil filtering one, and this check would stop firing.
	if extractor == nil {
		return iter.NoopSampleIterator, nil
	}

	extractor, err = deletion.SetupExtractor(req, extractor)
	if err != nil {
		return nil, err
	}

	var chunkFilterer chunk.Filterer
	if s.chunkFilterer != nil {
		chunkFilterer = s.chunkFilterer.ForRequest(ctx)
	}
	// Before the extractor wrapper, which a request header can disable.
	extractor = chunk.SetupLineFilterExtractor(chunkFilterer, extractor)

	if s.extractorWrapper != nil &&
		httpreq.ExtractHeader(ctx, httpreq.LokiDisablePipelineWrappersHeader) != "true" {
		userID, err := tenant.TenantID(ctx)
		if err != nil {
			return nil, err
		}

		extractor = s.extractorWrapper.Wrap(ctx, extractor, req.Plan.String(), userID)
	}

	projection := chunkenc.ProjectionPlan{NeedBody: true, NeedMetadata: true}
	// Legacy sample identity requires the original line regardless of extractor
	// demand, so leave that path unchanged and avoid rebuilding stage hints.
	if util.SampleHashVersionFromContext(ctx) == util.SampleHashV2 {
		projection, err = sampleProjection(expr, len(req.GetDeletes()) > 0 || chunkFilterer != nil ||
			(s.extractorWrapper != nil && httpreq.ExtractHeader(ctx, httpreq.LokiDisablePipelineWrappersHeader) != "true"))
		if err != nil {
			return nil, err
		}
	}
	ctx = chunkenc.ContextWithProjectionPlan(ctx, projection)

	switch req.Order {
	case logproto.SAMPLE_ORDER_BY_TIMESTAMP:
		return newTimestampFirstSampleBatchIterator(
			ctx,
			s.schemaCfg,
			s.chunkMetrics,
			lazyChunks,
			s.cfg.MaxChunkBatchSize,
			matchers,
			req.Start,
			req.End,
			chunkFilterer,
			extractor,
			hintRanges,
		)
	case logproto.SAMPLE_ORDER_BY_STREAM:
		return newStreamFirstSampleBatchIterator(
			ctx,
			s.schemaCfg,
			s.chunkMetrics,
			lazyChunks,
			s.cfg.MaxChunkBatchSize,
			matchers,
			req.Start,
			req.End,
			chunkFilterer,
			streamFirstPrefetchConcurrency(s.cfg.MaxParallelGetChunk, s.cfg.MaxChunkBatchSize),
			fetchLazyChunks,
			extractor,
			hintRanges,
		)
	default:
		return nil, fmt.Errorf("unknown sample order %v", req.Order)
	}
}

func (s *LokiStore) GetSchemaConfigs() []config.PeriodConfig {
	return s.schemaCfg.Configs
}

func filterChunksByTime(from, through model.Time, chunks []chunk.Chunk) []chunk.Chunk {
	filtered := make([]chunk.Chunk, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk.Through < from || through < chunk.From {
			continue
		}
		filtered = append(filtered, chunk)
	}
	return filtered
}

func filterChunksByHintRanges(chunks []chunk.Chunk, hintRanges iter.HintTimeRanges) []chunk.Chunk {
	if !hintRanges.Enabled() {
		return chunks
	}

	filtered := make([]chunk.Chunk, 0, len(chunks))
	for _, chk := range chunks {
		if hintRanges.ForFingerprint(chk.Fingerprint).OverlapsClosed(chk.From.Time(), chk.Through.Time()) {
			filtered = append(filtered, chk)
		}
	}
	return filtered
}

type failingChunkWriter struct{}

func (f failingChunkWriter) Put(_ context.Context, _ []chunk.Chunk) error {
	return errWritingChunkUnsupported
}

func (f failingChunkWriter) PutOne(_ context.Context, _, _ model.Time, _ chunk.Chunk) error {
	return errWritingChunkUnsupported
}
