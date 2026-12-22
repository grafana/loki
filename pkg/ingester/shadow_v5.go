package ingester

import (
	"context"
	"fmt"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"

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

func (i *Ingester) flushShadowV5(ctx context.Context, source *chunk.Chunk) (err error) {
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
	select {
	case shadowV5FlushSlots <- struct{}{}:
		defer func() { <-shadowV5FlushSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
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
	private := chunk.Chunk{ChunkRef: source.ChunkRef}
	if err := private.Decode(chunk.NewDecodeContext(), encoded); err != nil {
		return fmt.Errorf("v5 shadow source decode: %w", err)
	}
	facade, ok := private.Data.(*chunkenc.Facade)
	if !ok {
		return fmt.Errorf("v5 shadow source has unexpected encoding %T", private.Data)
	}
	paged, err := chunkenc.ReencodeV4AsV5(ctx, facade.LokiChunk())
	if err != nil {
		return fmt.Errorf("v5 shadow conversion: %w", err)
	}

	// A fresh envelope is required: changing UserID/Data on a decoded Chunk
	// would leave its cached encoded v4 bytes (and original tenant) intact.
	shadowTenant := source.UserID + shadowV5TenantSuffix
	shadow := chunk.NewChunk(shadowTenant, model.Fingerprint(source.Fingerprint), source.Metric,
		chunkenc.NewFacade(paged, i.cfg.BlockSize, i.cfg.TargetChunkSize),
		source.From, source.Through, source.IngestedAt)
	if err := shadow.EncodeTo(nil, i.logger); err != nil {
		return fmt.Errorf("v5 shadow encoding: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Both the context and chunk identity must use the shadow tenant. The
	// object client and TSDB index route by the chunk's own tenant identity.
	if err := i.store.Put(user.InjectOrgID(ctx, shadowTenant), []chunk.Chunk{shadow}); err != nil {
		return fmt.Errorf("v5 shadow store put chunk: %w", err)
	}
	shadowBytes, err := shadow.Encoded()
	if err != nil {
		return fmt.Errorf("v5 shadow encoded size: %w", err)
	}
	i.metrics.shadowV5Bytes.Add(float64(len(shadowBytes)))
	return nil
}
