package ingester

import (
	"context"
	"fmt"
	"runtime/pprof"
	"sync"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
)

const shadowV5TenantSuffix = "-v5"

func (cfg *Config) shadowV5EnabledFor(tenantID string) bool {
	return cfg != nil && cfg.V5ShadowTenant != "" && cfg.V5ShadowTenant == tenantID
}

// Bound transient conversion memory across all flush workers in this process.
// Hold the permit through Put so slow storage cannot retain unbounded v5 copies.
var shadowV5FlushSlots = make(chan struct{}, 2)

// flushPendingShadowV5 recreates one source envelope after the primary pass,
// without retaining encoded copies of the whole batch. Account for this extra
// serialization as shadow work in CPU profiles and phase timings.
func (i *Ingester) flushPendingShadowV5(ctx context.Context, userID string, fp model.Fingerprint, metric labels.Labels, desc *chunkDesc, chunkMtx sync.Locker) (source chunk.Chunk, err error) {
	pprof.Do(ctx, pprof.Labels("loki_operation", "v5_shadow_flush"), func(ctx context.Context) {
		start := time.Now()
		source, err = i.encodeFlushChunk(ctx, userID, fp, metric, desc, chunkMtx)
		i.observeShadowV5Phase("prepare", start, err)
	})
	if err != nil {
		i.metrics.shadowV5Flushes.WithLabelValues("error").Inc()
		return source, err
	}
	return source, i.flushShadowV5(ctx, &source)
}

func (i *Ingester) flushShadowV5(ctx context.Context, source *chunk.Chunk) (err error) {
	// Attribute CPU samples to shadow work without treating process-wide CPU
	// deltas (which include unrelated ingestion/queries) as per-chunk costs.
	pprof.Do(ctx, pprof.Labels("loki_operation", "v5_shadow_flush"), func(ctx context.Context) {
		err = i.writeShadowV5(ctx, source)
	})
	return err
}

func (i *Ingester) writeShadowV5(ctx context.Context, source *chunk.Chunk) (err error) {
	defer func() {
		status := "success"
		if err != nil {
			status = "error"
		}
		i.metrics.shadowV5Flushes.WithLabelValues(status).Inc()
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := i.acquireShadowV5Slot(ctx); err != nil {
		return err
	}
	defer func() { <-shadowV5FlushSlots }()
	start := time.Now()
	i.metrics.shadowV5InFlight.Inc()
	defer func() {
		i.metrics.shadowV5InFlight.Dec()
		i.metrics.shadowV5FlushDuration.Observe(time.Since(start).Seconds())
	}()
	if err := ctx.Err(); err != nil {
		return err
	}

	// Decode the already encoded v4 bytes into a private chunk. The resident
	// chunk can still be read or checkpointed; its symbol table and offsets must
	// never be used as mutable transcoder scratch.
	encoded, err := source.Encoded()
	if err != nil {
		return fmt.Errorf("v5 shadow source bytes: %w", err)
	}
	i.metrics.shadowV5EncodedInFlight.WithLabelValues("v4").Add(float64(len(encoded)))
	defer i.metrics.shadowV5EncodedInFlight.WithLabelValues("v4").Sub(float64(len(encoded)))
	private := chunk.Chunk{ChunkRef: source.ChunkRef}
	phaseStart := time.Now()
	err = private.Decode(chunk.NewDecodeContext(), encoded)
	i.observeShadowV5Phase("decode", phaseStart, err)
	if err != nil {
		return fmt.Errorf("v5 shadow source decode: %w", err)
	}
	facade, ok := private.Data.(*chunkenc.Facade)
	if !ok {
		return fmt.Errorf("v5 shadow source has unexpected encoding %T", private.Data)
	}
	phaseStart = time.Now()
	paged, characteristics, err := chunkenc.ReencodeV4AsV5WithStats(ctx, facade.LokiChunk())
	i.observeShadowV5Phase("convert", phaseStart, err)
	if err != nil {
		return fmt.Errorf("v5 shadow conversion: %w", err)
	}

	// A fresh envelope is required: changing UserID/Data on a decoded Chunk
	// would leave its cached encoded v4 bytes (and original tenant) intact.
	shadowTenant := source.UserID + shadowV5TenantSuffix
	shadow := chunk.NewChunk(shadowTenant, model.Fingerprint(source.Fingerprint), source.Metric,
		chunkenc.NewFacade(paged, i.cfg.BlockSize, i.cfg.TargetChunkSize),
		source.From, source.Through, source.IngestedAt)
	phaseStart = time.Now()
	err = shadow.EncodeTo(nil, i.logger)
	i.observeShadowV5Phase("encode", phaseStart, err)
	if err != nil {
		return fmt.Errorf("v5 shadow encoding: %w", err)
	}
	shadowBytes, err := shadow.Encoded()
	if err != nil {
		return fmt.Errorf("v5 shadow encoded size: %w", err)
	}
	i.metrics.shadowV5EncodedInFlight.WithLabelValues("v5").Add(float64(len(shadowBytes)))
	defer i.metrics.shadowV5EncodedInFlight.WithLabelValues("v5").Sub(float64(len(shadowBytes)))
	if err := ctx.Err(); err != nil {
		return err
	}
	// Both the context and chunk identity must use the shadow tenant. The
	// object client and TSDB index route by the chunk's own tenant identity.
	phaseStart = time.Now()
	err = i.store.Put(user.InjectOrgID(ctx, shadowTenant), []chunk.Chunk{shadow})
	i.observeShadowV5Phase("store", phaseStart, err)
	if err != nil {
		return fmt.Errorf("v5 shadow store put chunk: %w", err)
	}
	i.metrics.shadowV5Bytes.Add(float64(len(shadowBytes)))
	i.observeShadowV5Pair(len(encoded), len(shadowBytes), private.Data.UncompressedSize(), shadow.Data.UncompressedSize(), paged.Encoding().String(), characteristics)
	return nil
}
