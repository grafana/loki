package ingester

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	kitlog "github.com/go-kit/log"
	"github.com/grafana/dskit/tenant"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util/constants"
)

const (
	shadowV5SourceTenant = "shadow-source"
	shadowV5Tenant       = shadowV5SourceTenant + "-v5"
)

type shadowUnitWrite struct {
	tenant  string
	chunk   chunk.Chunk
	encoded []byte
}

type shadowUnitStore struct {
	Store
	t            *testing.T
	writes       []shadowUnitWrite
	onPut        func(shadowUnitWrite) error
	onPutContext func(context.Context, shadowUnitWrite) error
}

func (s *shadowUnitStore) Put(ctx context.Context, chunks []chunk.Chunk) error {
	org, err := tenant.TenantID(ctx)
	require.NoError(s.t, err)
	require.Len(s.t, chunks, 1)
	c := chunks[0]
	require.Equal(s.t, org, c.UserID, "context and object tenant must agree")
	b, err := c.Encoded()
	require.NoError(s.t, err)
	decoded := chunk.Chunk{ChunkRef: c.ChunkRef}
	require.NoError(s.t, decoded.Decode(chunk.NewDecodeContext(), b))
	require.Equal(s.t, org, decoded.UserID, "stored envelope must match its key")
	w := shadowUnitWrite{tenant: org, chunk: decoded, encoded: append([]byte(nil), b...)}
	s.writes = append(s.writes, w)
	if s.onPutContext != nil {
		if err := s.onPutContext(ctx, w); err != nil {
			return err
		}
	}
	if s.onPut != nil {
		return s.onPut(w)
	}
	return nil
}

func shadowUnitFixture(t *testing.T, version byte) (*Ingester, *shadowUnitStore, *chunkDesc, labels.Labels, model.Fingerprint) {
	t.Helper()
	cfg := defaultIngesterTestConfig(t)
	cfg.BlockSize = 128
	cfg.V5ShadowTenant = shadowV5SourceTenant
	store := &shadowUnitStore{t: t}
	i := &Ingester{
		cfg: cfg, store: store, logger: kitlog.NewNopLogger(),
		metrics:         newIngesterMetrics(prometheus.NewRegistry(), constants.Loki),
		periodicConfigs: []config.PeriodConfig{{From: config.DayTime{Time: 0}, IndexType: "tsdb", ObjectType: "filesystem", Schema: "v14"}},
	}
	lbs := labels.FromStrings("job", "shadow-unit", constants.BackfillLabel, "true")
	mc := chunkenc.NewMemChunk(version, compression.Snappy, chunkenc.ChunkHeadFormatFor(version), cfg.BlockSize, cfg.TargetChunkSize)
	base := time.Unix(1700000000, 123456789)
	for j := 0; j < 16; j++ {
		e := logproto.Entry{Timestamp: base.Add(time.Duration(j) * time.Second), Line: "same body with original structured metadata"}
		if version >= chunkenc.ChunkFormatV4 {
			e.StructuredMetadata = []logproto.LabelAdapter{{Name: "original.name", Value: "retained"}, {Name: "status", Value: "200"}}
		}
		_, err := mc.Append(&e)
		require.NoError(t, err)
	}
	require.NoError(t, mc.Close())
	desc := &chunkDesc{chunk: mc, closed: true, reason: flushReasonForced, lastUpdated: base, ingestedAt: base.Add(time.Hour)}
	return i, store, desc, lbs, model.Fingerprint(client.Fingerprint(lbs))
}

func TestShadowV5FlushPrimaryFailurePreventsShadow(t *testing.T) {
	i, store, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	store.onPut = func(shadowUnitWrite) error { return errors.New("index failed after object upload") }
	ctx := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	lock := &sync.Mutex{}
	require.Error(t, i.flushChunks(ctx, fp, lbs, []*chunkDesc{desc}, lock))
	require.Len(t, store.writes, 1)
	require.Equal(t, shadowV5SourceTenant, store.writes[0].tenant)
	require.False(t, desc.primaryFlushed, "partial store success is not a completed primary Put")
	require.True(t, desc.flushed.IsZero())
	store.onPut = nil
	require.NoError(t, i.flushChunks(ctx, fp, lbs, []*chunkDesc{desc}, lock))
	require.Len(t, store.writes, 3)
	require.Equal(t, shadowV5SourceTenant, store.writes[1].tenant)
	require.Equal(t, shadowV5Tenant, store.writes[2].tenant)
	require.Equal(t, store.writes[0].encoded, store.writes[1].encoded)
	require.False(t, desc.flushed.IsZero())
}

func TestShadowV5FlushRetrySkipsPrimaryAndPreservesSource(t *testing.T) {
	i, store, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	before, err := desc.chunk.Bytes()
	require.NoError(t, err)
	before = append([]byte(nil), before...)
	store.onPut = func(w shadowUnitWrite) error {
		if w.tenant == shadowV5Tenant {
			return errors.New("shadow unavailable")
		}
		return nil
	}
	ctx := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	lock := &sync.Mutex{}
	require.Error(t, i.flushChunks(ctx, fp, lbs, []*chunkDesc{desc}, lock))
	require.True(t, desc.primaryFlushed)
	require.True(t, desc.flushed.IsZero())
	require.Len(t, store.writes, 2)
	store.onPut = nil
	require.NoError(t, i.flushChunks(ctx, fp, lbs, []*chunkDesc{desc}, lock))
	require.Len(t, store.writes, 3)
	require.Equal(t, []string{shadowV5SourceTenant, shadowV5Tenant, shadowV5Tenant}, []string{store.writes[0].tenant, store.writes[1].tenant, store.writes[2].tenant})
	require.Equal(t, store.writes[1].encoded, store.writes[2].encoded, "retry must keep shadow identity stable")
	require.False(t, desc.flushed.IsZero())
	require.Equal(t, byte(chunkenc.ChunkFormatV4), desc.chunk.Format())
	after, err := desc.chunk.Bytes()
	require.NoError(t, err)
	require.Equal(t, before, after, "conversion must not mutate resident source bytes or symbols")
	primary, shadow := store.writes[0].chunk, store.writes[2].chunk
	require.Equal(t, primary.Fingerprint, shadow.Fingerprint)
	require.Equal(t, primary.Metric, shadow.Metric)
	require.Equal(t, primary.From, shadow.From)
	require.Equal(t, primary.Through, shadow.Through)
	require.Equal(t, primary.IngestedAt, shadow.IngestedAt)
	require.NotZero(t, shadow.IngestedAt)
	require.NotEqual(t, primary.Checksum, shadow.Checksum)
	require.IsType(t, &chunkenc.PagedChunk{}, shadow.Data.(*chunkenc.Facade).LokiChunk())
	require.Equal(t, primary.Data.Entries(), shadow.Data.Entries())
}

func TestShadowV5FlushCheckpointDropsTransientPrimaryFlag(t *testing.T) {
	i, store, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	store.onPut = func(w shadowUnitWrite) error {
		if w.tenant == shadowV5Tenant {
			return errors.New("shadow unavailable")
		}
		return nil
	}
	ctx := user.InjectOrgID(context.Background(), shadowV5SourceTenant)
	require.Error(t, i.flushChunks(ctx, fp, lbs, []*chunkDesc{desc}, &sync.Mutex{}))
	require.True(t, desc.primaryFlushed)
	wire, err := toWireChunks([]*chunkDesc{desc}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = toWireChunks(nil, wire) })
	require.True(t, wire[0].FlushedAt.IsZero(), "checkpoint must retain incomplete shadow obligation")
	recovered, err := fromWireChunks(&i.cfg, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, []Chunk{wire[0].Chunk})
	require.NoError(t, err)
	require.Len(t, recovered, 1)
	require.False(t, recovered[0].primaryFlushed)
	require.True(t, recovered[0].flushed.IsZero())
	recovered[0].reason = flushReasonForced
	store.onPut = nil
	require.NoError(t, i.flushChunks(ctx, fp, lbs, recovered, &sync.Mutex{}))
	require.Len(t, store.writes, 4)
	require.Equal(t, []string{shadowV5SourceTenant, shadowV5Tenant}, []string{store.writes[2].tenant, store.writes[3].tenant})
	require.Equal(t, store.writes[0].encoded, store.writes[2].encoded, "recovery repeats primary idempotently")
	require.Equal(t, store.writes[1].encoded, store.writes[3].encoded, "recovery repeats shadow idempotently")
	require.False(t, recovered[0].flushed.IsZero())
}

func TestShadowV5FlushSkipsOtherTenantsAndFormats(t *testing.T) {
	for _, tc := range []struct {
		name, tenant string
		version      byte
	}{
		{"other-tenant", "control", chunkenc.ChunkFormatV4},
		{"shadow-tenant", shadowV5Tenant, chunkenc.ChunkFormatV4},
		{"legacy-v3", shadowV5SourceTenant, chunkenc.ChunkFormatV3},
		{"recovered-v5", shadowV5SourceTenant, chunkenc.ChunkFormatV5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, store, desc, lbs, fp := shadowUnitFixture(t, tc.version)
			require.NoError(t, i.flushChunks(user.InjectOrgID(context.Background(), tc.tenant), fp, lbs, []*chunkDesc{desc}, &sync.Mutex{}))
			require.Len(t, store.writes, 1)
			require.Equal(t, tc.tenant, store.writes[0].tenant)
			require.Equal(t, tc.version, desc.chunk.Format())
			require.False(t, desc.flushed.IsZero())
		})
	}
}

func TestShadowV5FlushDisabledByDefault(t *testing.T) {
	i, store, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	defaults := defaultIngesterTestConfig(t)
	require.Empty(t, defaults.V5ShadowTenant)
	i.cfg.V5ShadowTenant = defaults.V5ShadowTenant
	require.NoError(t, i.flushChunks(user.InjectOrgID(context.Background(), shadowV5SourceTenant), fp, lbs, []*chunkDesc{desc}, &sync.Mutex{}))
	require.Len(t, store.writes, 1)
	require.Equal(t, shadowV5SourceTenant, store.writes[0].tenant)
	require.False(t, desc.primaryFlushed, "disabled mirroring must not track a shadow obligation")
	require.False(t, desc.flushed.IsZero())
}

func TestShadowV5FlushSemaphoreCancellationAndRelease(t *testing.T) {
	i, store, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	from, through := desc.chunk.Bounds()
	c := chunk.NewChunk(shadowV5SourceTenant, fp, lbs, chunkenc.NewFacade(desc.chunk, i.cfg.BlockSize, i.cfg.TargetChunkSize), model.TimeFromUnixNano(from.UnixNano()), model.TimeFromUnixNano(through.UnixNano()), 0)
	require.NoError(t, c.Encode())
	require.Equal(t, 2, cap(shadowV5FlushSlots))
	require.Empty(t, shadowV5FlushSlots)
	for n := 0; n < cap(shadowV5FlushSlots); n++ {
		shadowV5FlushSlots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(user.InjectOrgID(context.Background(), shadowV5SourceTenant), 20*time.Millisecond)
	defer cancel()
	err := i.flushShadowV5(ctx, &c)
	require.Len(t, shadowV5FlushSlots, cap(shadowV5FlushSlots), "waiting cancellation must not release another conversion's permit")
	for n := 0; n < cap(shadowV5FlushSlots); n++ {
		<-shadowV5FlushSlots
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, store.writes)
	corrupt := c
	corrupt.Checksum++
	require.Error(t, i.flushShadowV5(user.InjectOrgID(context.Background(), shadowV5SourceTenant), &corrupt))
	require.Empty(t, store.writes)
	require.Empty(t, shadowV5FlushSlots, "private decode failure must release permit")
	store.onPut = func(shadowUnitWrite) error { return errors.New("shadow write failed") }
	require.Error(t, i.flushShadowV5(user.InjectOrgID(context.Background(), shadowV5SourceTenant), &c))
	require.Empty(t, shadowV5FlushSlots, "store failure must release permit")
	store.onPut = nil
	require.NoError(t, i.flushShadowV5(user.InjectOrgID(context.Background(), shadowV5SourceTenant), &c))
	require.Empty(t, shadowV5FlushSlots, "success must release permit")
}

func TestShadowV5FlushEmptyV4DoesNotBlock(t *testing.T) {
	i, store, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	desc.chunk = chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.Snappy, chunkenc.ChunkHeadFormatFor(chunkenc.ChunkFormatV4), i.cfg.BlockSize, i.cfg.TargetChunkSize)
	require.NoError(t, i.flushChunks(user.InjectOrgID(context.Background(), shadowV5SourceTenant), fp, lbs, []*chunkDesc{desc}, &sync.Mutex{}))
	require.Len(t, store.writes, 1)
	require.Equal(t, shadowV5SourceTenant, store.writes[0].tenant)
	require.False(t, desc.flushed.IsZero(), "empty chunks must not retain an impossible shadow obligation")
}

type shadowBlockingStore struct {
	Store
	entered chan struct{}
	release chan struct{}
}

func (s *shadowBlockingStore) Put(ctx context.Context, _ []chunk.Chunk) error {
	s.entered <- struct{}{}
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestShadowV5FlushSlotsHeldThroughStorePut(t *testing.T) {
	i, _, desc, lbs, fp := shadowUnitFixture(t, chunkenc.ChunkFormatV4)
	from, through := desc.chunk.Bounds()
	c := chunk.NewChunk(shadowV5SourceTenant, fp, lbs, chunkenc.NewFacade(desc.chunk, i.cfg.BlockSize, i.cfg.TargetChunkSize), model.TimeFromUnixNano(from.UnixNano()), model.TimeFromUnixNano(through.UnixNano()), 0)
	require.NoError(t, c.Encode())
	store := &shadowBlockingStore{entered: make(chan struct{}, 3), release: make(chan struct{})}
	i.store = store
	ctx, cancel := context.WithTimeout(user.InjectOrgID(context.Background(), shadowV5SourceTenant), 5*time.Second)
	defer cancel()
	results := make(chan error, 2)
	for n := 0; n < 2; n++ {
		go func() { results <- i.flushShadowV5(ctx, &c) }()
	}
	// Always release and join the workers, including when an assertion fails.
	defer func() {
		close(store.release)
		for n := 0; n < 2; n++ {
			if err := <-results; err != nil {
				t.Errorf("blocked conversion failed: %v", err)
			}
		}
		require.Empty(t, shadowV5FlushSlots)
	}()
	for n := 0; n < 2; n++ {
		select {
		case <-store.entered:
		case <-ctx.Done():
			t.Fatal("conversion did not reach store")
		}
	}
	require.Len(t, shadowV5FlushSlots, 2, "slow store must retain conversion permits")
	thirdCtx, thirdCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer thirdCancel()
	require.ErrorIs(t, i.flushShadowV5(thirdCtx, &c), context.DeadlineExceeded)
	require.Empty(t, store.entered, "third conversion must not reach storage while both permits are held")
}
