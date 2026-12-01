package indexgateway

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/ring"
	dskitclient "github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/astmapper"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/validation"
)

const day = model.Time(24 * time.Hour / time.Millisecond)

// dayStart returns the start of table n's day.
func dayStart(n int) model.Time { return model.Time(n) * day }

// testTableRange returns the tables [start, end] of a period with an unsplit
// sharded index copy.
func testTableRange(start, end int64) config.TableRange {
	return config.TableRange{
		Start: start,
		End:   end,
		PeriodConfig: &config.PeriodConfig{
			IndexTables: config.IndexPeriodicTableConfig{
				ShardedPathPrefix:   "index_sharded/",
				PeriodicTableConfig: config.PeriodicTableConfig{Prefix: "index_", Period: 24 * time.Hour},
			},
		},
	}
}

func TestSplitByTable(t *testing.T) {
	const n = 20000
	tr := testTableRange(n-100, n+100)
	hour := model.Time(time.Hour / time.Millisecond)

	for _, tc := range []struct {
		name          string
		from, through model.Time
		tableRange    config.TableRange
		want          []tablePart
	}{
		{
			name: "within one day",
			from: dayStart(n) + hour, through: dayStart(n) + 2*hour,
			tableRange: tr,
			want:       []tablePart{{"index_20000", dayStart(n) + hour, dayStart(n) + 2*hour}},
		},
		{
			name: "whole day, end inclusive",
			from: dayStart(n), through: dayStart(n+1) - 1,
			tableRange: tr,
			want:       []tablePart{{"index_20000", dayStart(n), dayStart(n+1) - 1}},
		},
		{
			name: "through exactly at midnight reads the next table",
			from: dayStart(n), through: dayStart(n + 1),
			tableRange: tr,
			want: []tablePart{
				{"index_20000", dayStart(n), dayStart(n+1) - 1},
				{"index_20001", dayStart(n + 1), dayStart(n + 1)},
			},
		},
		{
			name: "from at midnight",
			from: dayStart(n + 1), through: dayStart(n+1) + hour,
			tableRange: tr,
			want:       []tablePart{{"index_20001", dayStart(n + 1), dayStart(n+1) + hour}},
		},
		{
			name: "several days",
			from: dayStart(n) + 12*hour, through: dayStart(n+2) + 6*hour,
			tableRange: tr,
			want: []tablePart{
				{"index_20000", dayStart(n) + 12*hour, dayStart(n+1) - 1},
				{"index_20001", dayStart(n + 1), dayStart(n+2) - 1},
				{"index_20002", dayStart(n + 2), dayStart(n+2) + 6*hour},
			},
		},
		{
			name: "only tables of the period",
			from: dayStart(n-1) + hour, through: dayStart(n+2) + hour,
			tableRange: testTableRange(n, n+1),
			want: []tablePart{
				{"index_20000", dayStart(n), dayStart(n+1) - 1},
				{"index_20001", dayStart(n + 1), dayStart(n+2) - 1},
			},
		},
		{
			name: "outside the period",
			from: dayStart(n), through: dayStart(n) + hour,
			tableRange: testTableRange(n+10, n+20),
			want:       nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, splitByTable(tc.from, tc.through, tc.tableRange))
		})
	}
}

// fanoutCall is one RPC a recordingGateways connection received.
type fanoutCall struct {
	addr, op      string
	from, through model.Time
	matchers      string
}

// recordingGateways fakes index gateways: it records every call and answers
// with responses derived from the request's time range.
type recordingGateways struct {
	failing     map[string]bool
	block       chan struct{} // when set, calls wait on it
	sharedChunk *logproto.ChunkRef

	mu          sync.Mutex
	calls       []fanoutCall
	inFlight    int
	maxInFlight int
}

func (g *recordingGateways) record(addr, op string, from, through model.Time, matchers string) error {
	g.mu.Lock()
	g.calls = append(g.calls, fanoutCall{addr: addr, op: op, from: from, through: through, matchers: matchers})
	g.inFlight++
	g.maxInFlight = max(g.maxInFlight, g.inFlight)
	block := g.block
	g.mu.Unlock()

	if block != nil {
		<-block
	}

	g.mu.Lock()
	g.inFlight--
	g.mu.Unlock()

	if g.failing[addr] {
		return fmt.Errorf("gateway %s failed", addr)
	}
	return nil
}

func (g *recordingGateways) recorded() []fanoutCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]fanoutCall(nil), g.calls...)
}

func (g *recordingGateways) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls, g.maxInFlight = nil, 0
}

type recordingConn struct {
	logproto.IndexGatewayClient
	grpc_health_v1.HealthClient
	g    *recordingGateways
	addr string
}

func (c *recordingConn) GetChunkRef(_ context.Context, in *logproto.GetChunkRefRequest, _ ...grpc.CallOption) (*logproto.GetChunkRefResponse, error) {
	if err := c.g.record(c.addr, "GetChunkRef", in.From, in.Through, in.Matchers); err != nil {
		return nil, err
	}
	filter := requestShard(in.Matchers)
	resp := &logproto.GetChunkRefResponse{}
	if filter == nil || filter.Match(model.Fingerprint(in.From)) {
		resp.Refs = append(resp.Refs, &logproto.ChunkRef{Fingerprint: uint64(in.From), UserID: "tenant", From: in.From, Through: in.Through})
	}
	if ref := c.g.sharedChunk; ref != nil && ref.From <= in.Through && ref.Through >= in.From && (filter == nil || filter.Match(model.Fingerprint(ref.Fingerprint))) {
		resp.Refs = append(resp.Refs, ref)
	}
	count := int64(len(resp.Refs))
	resp.Stats = stats.Index{TotalChunks: count, PostFilterChunks: count, TotalStreams: count}
	return resp, nil
}

func (c *recordingConn) GetSeries(_ context.Context, in *logproto.GetSeriesRequest, _ ...grpc.CallOption) (*logproto.GetSeriesResponse, error) {
	if err := c.g.record(c.addr, "GetSeries", in.From, in.Through, in.Matchers); err != nil {
		return nil, err
	}
	return &logproto.GetSeriesResponse{}, nil
}

func (c *recordingConn) GetStats(_ context.Context, in *logproto.IndexStatsRequest, _ ...grpc.CallOption) (*logproto.IndexStatsResponse, error) {
	if err := c.g.record(c.addr, "GetStats", in.From, in.Through, in.Matchers); err != nil {
		return nil, err
	}
	return &logproto.IndexStatsResponse{Streams: 1, Chunks: 2, Bytes: 3, Entries: 4}, nil
}

func (c *recordingConn) GetShards(_ context.Context, in *logproto.ShardsRequest, _ ...grpc.CallOption) (logproto.IndexGateway_GetShardsClient, error) {
	if err := c.g.record(c.addr, "GetShards", in.From, in.Through, in.Query); err != nil {
		return nil, err
	}
	return &mockShardsClient{}, nil
}

func (c *recordingConn) Check(context.Context, *grpc_health_v1.HealthCheckRequest, ...grpc.CallOption) (*grpc_health_v1.HealthCheckResponse, error) {
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

func (c *recordingConn) Close() error { return nil }

type fanoutFixture struct {
	client    *GatewayClient
	gateways  *recordingGateways
	ownership *IndexOwnership
	reg       *prometheus.Registry
}

func newFanoutFixture(t *testing.T, mutate func(*ClientConfig)) *fanoutFixture {
	t.Helper()
	return newShardedFanoutFixture(t, mutate, 0)
}

// newShardedFanoutFixture is newFanoutFixture with the sharded index copy of
// every tenant split into k shards.
func newShardedFanoutFixture(t *testing.T, mutate func(*ClientConfig), k int) *fanoutFixture {
	t.Helper()

	instances := newTestInstances(0, 6)
	addrs := make([]string, 0, len(instances))
	for _, inst := range instances {
		addrs = append(addrs, inst.id)
	}
	r := newTestRing(t, instances)

	cfg := ClientConfig{}
	flagext.DefaultValues(&cfg)
	cfg.Mode = RingMode
	cfg.Ring = r
	cfg.PerIndexOwnership = true
	cfg.TableRange = testTableRange(0, 1<<20)
	if mutate != nil {
		mutate(&cfg)
	}

	o, err := validation.NewOverrides(validation.Limits{IndexGatewayShardSize: 3, TSDBShardedIndexShardFactor: k}, nil)
	require.NoError(t, err)
	reg := prometheus.NewRegistry()
	client, err := NewGatewayClient(cfg, reg, o, log.NewNopLogger(), constants.Loki)
	require.NoError(t, err)
	t.Cleanup(client.Stop)

	gateways := &recordingGateways{}
	pool := dskitclient.NewPool("test", dskitclient.PoolConfig{CheckInterval: time.Hour},
		func() ([]string, error) { return addrs, nil },
		dskitclient.PoolAddrFunc(func(addr string) (dskitclient.PoolClient, error) {
			return &recordingConn{g: gateways, addr: addr}, nil
		}),
		nil, log.NewNopLogger())
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), pool))
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), client.pool))
	client.pool = pool

	return &fanoutFixture{client: client, gateways: gateways, ownership: NewIndexOwnership(r), reg: reg}
}

func (f *fanoutFixture) owners(t *testing.T, table string) ring.ReplicationSet {
	t.Helper()
	rs, err := f.ownership.Owners("tenant", table, WholeIndexShard, IndexOwnersRead)
	require.NoError(t, err)
	require.Len(t, rs.Instances, ReplicationFactor)
	return rs
}

func TestPerIndex_RoutesEachPartToItsTableOwners(t *testing.T) {
	f := newFanoutFixture(t, nil)
	ctx := user.InjectOrgID(context.Background(), "tenant")
	const n = 20000
	f.gateways.sharedChunk = &logproto.ChunkRef{Fingerprint: 1, UserID: "tenant", From: dayStart(n+1) - 1000, Through: dayStart(n + 1)}

	// Three whole days, ending exactly at midnight: four tables.
	from, through := dayStart(n), dayStart(n+3)
	resp, err := f.client.GetChunkRef(ctx, &logproto.GetChunkRefRequest{From: from, Through: through, Matchers: `{a="b"}`})
	require.NoError(t, err)

	calls := f.gateways.recorded()
	require.Len(t, calls, 4)
	byTable := map[string]fanoutCall{}
	for _, c := range calls {
		require.Equal(t, "GetChunkRef", c.op)
		table := fmt.Sprintf("index_%d", int64(c.from/day))
		require.True(t, f.owners(t, table).Includes(c.addr), "%s sent to %s, which does not own it", table, c.addr)
		byTable[table] = c
	}
	for i, part := range splitByTable(from, through, f.client.cfg.TableRange) {
		require.Equal(t, part.From, byTable[part.Table].from, i)
		require.Equal(t, part.Through, byTable[part.Table].through, i)
	}

	// One ref per part, plus the ref spanning midnight in the first two parts.
	require.Len(t, resp.Refs, 5)
	require.Equal(t, int64(5), resp.Stats.TotalChunks)
	require.Equal(t, int64(5), resp.Stats.PostFilterChunks)
	require.Equal(t, int64(6), resp.Stats.TotalStreams)

	tables := findMetric(t, f.reg, "loki_index_gateway_client_request_tables", map[string]string{"operation": "GetChunkRef"})
	require.NotNil(t, tables)
	require.Equal(t, uint64(1), tables.GetHistogram().GetSampleCount())
	require.Equal(t, float64(4), tables.GetHistogram().GetSampleSum())
	require.NotEmpty(t, tables.GetHistogram().GetPositiveSpan())
	boundary := findMetric(t, f.reg, "loki_index_gateway_client_boundary_parts_total", map[string]string{"operation": "GetChunkRef"})
	require.NotNil(t, boundary)
	require.Equal(t, float64(1), boundary.GetCounter().GetValue())
}

func TestPerIndex_SingleTableSendsRequestUnchanged(t *testing.T) {
	const n = 20000
	// Table n-1 is outside this client's period, so only table n is read.
	f := newFanoutFixture(t, func(cfg *ClientConfig) { cfg.TableRange = testTableRange(n, n+10) })
	ctx := user.InjectOrgID(context.Background(), "tenant")

	from, through := dayStart(n)-1000, dayStart(n)+1000
	resp, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: from, Through: through, Matchers: `{a="b"}`})
	require.NoError(t, err)
	require.Equal(t, &logproto.IndexStatsResponse{Streams: 1, Chunks: 2, Bytes: 3, Entries: 4}, resp)

	calls := f.gateways.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, from, calls[0].from)
	require.Equal(t, through, calls[0].through)
	require.True(t, f.owners(t, "index_20000").Includes(calls[0].addr))
	require.Nil(t, findMetric(t, f.reg, "loki_index_gateway_client_boundary_parts_total", nil))
}

func TestPerIndex_OutsideThePeriodUsesDefaultRouting(t *testing.T) {
	f := newFanoutFixture(t, func(cfg *ClientConfig) { cfg.TableRange = testTableRange(100, 200) })
	ctx := user.InjectOrgID(context.Background(), "tenant")

	_, err := f.client.GetSeries(ctx, &logproto.GetSeriesRequest{From: dayStart(20000), Through: dayStart(20001), Matchers: `{a="b"}`})
	require.NoError(t, err)
	require.Len(t, f.gateways.recorded(), 1)
	require.Nil(t, findMetric(t, f.reg, "loki_index_gateway_client_request_tables", nil))
}

func TestPerIndex_DisabledOwnershipSendsWholeRequest(t *testing.T) {
	f := newFanoutFixture(t, func(cfg *ClientConfig) { cfg.PerIndexOwnership = false })
	ctx := user.InjectOrgID(context.Background(), "tenant")

	_, err := f.client.GetChunkRef(ctx, &logproto.GetChunkRefRequest{From: dayStart(20000), Through: dayStart(20003), Matchers: `{a="b"}`})
	require.NoError(t, err)
	calls := f.gateways.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, dayStart(20000), calls[0].from)
	require.Equal(t, dayStart(20003), calls[0].through)

	addrs, err := f.client.getServerAddresses("tenant")
	require.NoError(t, err)
	require.Contains(t, addrs, calls[0].addr)

	require.Nil(t, findMetric(t, f.reg, "loki_index_gateway_client_request_tables", nil))
	require.Nil(t, findMetric(t, f.reg, "loki_index_gateway_client_get_shards_requests_total", nil))
}

func TestPerIndex_PeriodWithoutShardedCopyUsesDefaultRouting(t *testing.T) {
	f := newFanoutFixture(t, func(cfg *ClientConfig) { cfg.TableRange.PeriodConfig.IndexTables.ShardedPathPrefix = "" })
	ctx := user.InjectOrgID(context.Background(), "tenant")

	_, err := f.client.GetChunkRef(ctx, &logproto.GetChunkRefRequest{From: dayStart(20000), Through: dayStart(20003), Matchers: `{a="b"}`})
	require.NoError(t, err)
	calls := f.gateways.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, dayStart(20000), calls[0].from)
	require.Equal(t, dayStart(20003), calls[0].through)

	addrs, err := f.client.getServerAddresses("tenant")
	require.NoError(t, err)
	require.Contains(t, addrs, calls[0].addr)

	_, err = f.client.GetShards(ctx, &logproto.ShardsRequest{From: dayStart(20000), Through: dayStart(20003), Query: `{a="b"}`})
	require.NoError(t, err)
	require.Len(t, f.gateways.recorded(), 2)
	require.Nil(t, findMetric(t, f.reg, "loki_index_gateway_client_request_tables", nil))
	require.Nil(t, findMetric(t, f.reg, "loki_index_gateway_client_get_shards_requests_total", nil))
}

func TestPerIndex_RetriesStayWithinOwners(t *testing.T) {
	f := newFanoutFixture(t, func(cfg *ClientConfig) { cfg.MaxInFlightRequests = 2 })
	ctx := user.InjectOrgID(context.Background(), "tenant")
	const n = 20000
	owners := f.owners(t, "index_20000").GetAddresses()

	t.Run("one owner down", func(t *testing.T) {
		f.gateways.reset()
		f.gateways.failing = map[string]bool{owners[0]: true}
		for range 20 {
			_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: dayStart(n), Through: dayStart(n) + 1000, Matchers: `{a="b"}`})
			require.NoError(t, err)
		}
		for _, c := range f.gateways.recorded() {
			require.Contains(t, owners, c.addr)
		}
	})

	t.Run("every owner down", func(t *testing.T) {
		f.gateways.reset()
		f.gateways.failing = map[string]bool{}
		for _, o := range owners {
			f.gateways.failing[o] = true
		}
		_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: dayStart(n), Through: dayStart(n) + 1000, Matchers: `{a="b"}`})
		require.Error(t, err)
		calls := f.gateways.recorded()
		require.Len(t, calls, len(owners))
		for _, c := range calls {
			require.Contains(t, owners, c.addr)
		}
	})

	t.Run("a failed part fails the request", func(t *testing.T) {
		f.gateways.reset()
		// Every owner of index_20000 is still down.
		_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: dayStart(n - 2), Through: dayStart(n+2) + 1000, Matchers: `{a="b"}`})
		require.Error(t, err)
		reserved := findMetric(t, f.reg, "loki_index_gateway_client_gate_queries_in_flight", nil)
		require.Zero(t, reserved.GetGauge().GetValue())
	})
}

func TestPerIndex_ConcurrencyIsCapped(t *testing.T) {
	f := newFanoutFixture(t, func(cfg *ClientConfig) { cfg.PerIndexMaxConcurrentParts = 2 })
	ctx := user.InjectOrgID(context.Background(), "tenant")
	const n = 20000

	block := make(chan struct{})
	f.gateways.block = block
	done := make(chan error)
	go func() {
		_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: dayStart(n), Through: dayStart(n+5) - 1, Matchers: `{a="b"}`})
		done <- err
	}()

	require.Eventually(t, func() bool { return len(f.gateways.recorded()) == 2 }, 5*time.Second, time.Millisecond)
	// No third part starts while two are in flight.
	time.Sleep(50 * time.Millisecond)
	require.Len(t, f.gateways.recorded(), 2)
	close(block)

	require.NoError(t, <-done)
	require.Len(t, f.gateways.recorded(), 5)
	require.Equal(t, 2, f.gateways.maxInFlight)
}

func TestPerIndex_ReservesSlotsAcrossFanoutWaves(t *testing.T) {
	f := newFanoutFixture(t, func(cfg *ClientConfig) { cfg.MaxInFlightRequests = 2 })
	ctx := user.InjectOrgID(context.Background(), "tenant")
	const n = 20000

	block := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(block) })
	defer unblock()
	f.gateways.block = block
	done := make(chan error, 1)
	go func() {
		_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: dayStart(n), Through: dayStart(n+5) - 1, Matchers: `{a="b"}`})
		done <- err
	}()
	require.Eventually(t, func() bool { return len(f.gateways.recorded()) == 2 }, 5*time.Second, time.Millisecond)

	// Advance one part at a time until only the last RPC is left. The other
	// slot should still be held for the first request even though it is idle.
	for started := 3; started <= 5; started++ {
		block <- struct{}{}
		require.Eventually(t, func() bool { return len(f.gateways.recorded()) == started }, 5*time.Second, time.Millisecond)
	}
	block <- struct{}{}
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(f.client.fanoutMetrics.activeRPCs) == 1
	}, 5*time.Second, time.Millisecond)
	reserved := findMetric(t, f.reg, "loki_index_gateway_client_gate_queries_in_flight", nil)
	require.Equal(t, float64(2), reserved.GetGauge().GetValue())
	_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: dayStart(n), Through: dayStart(n) + 1000})
	requireShedError(t, err)
	require.Len(t, f.gateways.recorded(), 5)

	unblock()
	require.NoError(t, <-done)
	reserved = findMetric(t, f.reg, "loki_index_gateway_client_gate_queries_in_flight", nil)
	require.Zero(t, reserved.GetGauge().GetValue())
	active := findMetric(t, f.reg, "loki_index_gateway_client_active_rpcs", nil)
	require.Zero(t, active.GetGauge().GetValue())
}

func TestPerIndex_KeepsReducedConcurrencyForRequest(t *testing.T) {
	f := newFanoutFixture(t, func(cfg *ClientConfig) { cfg.MaxInFlightRequests = 2 })
	ctx := user.InjectOrgID(context.Background(), "tenant")
	const n = 20000

	slots, err := f.client.inFlight.reserve(ctx, 1)
	require.NoError(t, err)
	release := sync.OnceFunc(func() { f.client.inFlight.release(slots) })
	defer release()

	block := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(block) })
	defer unblock()
	f.gateways.block = block
	done := make(chan error, 1)
	go func() {
		_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: dayStart(n), Through: dayStart(n+3) - 1})
		done <- err
	}()
	require.Eventually(t, func() bool { return len(f.gateways.recorded()) == 1 }, 5*time.Second, time.Millisecond)
	release()
	reserved := findMetric(t, f.reg, "loki_index_gateway_client_gate_queries_in_flight", nil)
	require.Equal(t, float64(1), reserved.GetGauge().GetValue())
	limited := findMetric(t, f.reg, "loki_index_gateway_client_fanout_concurrency_limited_requests", nil)
	require.Equal(t, float64(1), limited.GetGauge().GetValue())

	unblock()
	require.NoError(t, <-done)
	require.Len(t, f.gateways.recorded(), 3)
	require.Equal(t, 1, f.gateways.maxInFlight)
	limited = findMetric(t, f.reg, "loki_index_gateway_client_fanout_concurrency_limited_requests", nil)
	require.Zero(t, limited.GetGauge().GetValue())
}

func TestPerIndex_GetShardsReadsEveryTableOwner(t *testing.T) {
	f := newFanoutFixture(t, nil)
	ctx := user.InjectOrgID(context.Background(), "tenant")
	const n = 20000
	_, err := f.client.GetShards(ctx, &logproto.ShardsRequest{From: dayStart(n) + 1000, Through: dayStart(n + 3), Query: `{a="b"}`})
	require.NoError(t, err)
	calls := f.gateways.recorded()
	require.Len(t, calls, 4)
	for _, c := range calls {
		table := fmt.Sprintf("index_%d", int64(c.from/day))
		require.True(t, f.owners(t, table).Includes(c.addr))
		require.LessOrEqual(t, c.through-c.from, day-1)
	}
}

func TestPerIndex_SimpleModeSendsWholeRequest(t *testing.T) {
	f := newFanoutFixture(t, func(cfg *ClientConfig) {
		cfg.Mode = SimpleMode
		cfg.Address = "index-gateway"
	})
	ctx := user.InjectOrgID(context.Background(), "tenant")
	from, through := dayStart(20000), dayStart(20003)

	_, err := f.client.GetChunkRef(ctx, &logproto.GetChunkRefRequest{From: from, Through: through})
	require.NoError(t, err)
	require.Equal(t, []fanoutCall{{addr: "index-gateway", op: "GetChunkRef", from: from, through: through}}, f.gateways.recorded())
	require.Nil(t, findMetric(t, f.reg, "loki_index_gateway_client_request_tables", nil))
}

func TestMergeChunkRefResponses(t *testing.T) {
	midnight := dayStart(20000)
	a := &logproto.ChunkRef{Fingerprint: 1, UserID: "t", From: midnight - 10, Through: midnight - 1, Checksum: 1}
	b := &logproto.ChunkRef{Fingerprint: 2, UserID: "t", From: midnight, Through: midnight + 10, Checksum: 2}
	spanning := &logproto.ChunkRef{Fingerprint: 1, UserID: "t", From: midnight - 5, Through: midnight, Checksum: 3}
	duplicate := *spanning

	got := mergeChunkRefResponses([]*logproto.GetChunkRefResponse{
		{Refs: []*logproto.ChunkRef{a, spanning}, Stats: stats.Index{TotalChunks: 3, PostFilterChunks: 2, TotalStreams: 1, UsedBloomFilters: true}},
		{Refs: []*logproto.ChunkRef{b, &duplicate}, Stats: stats.Index{TotalChunks: 2, PostFilterChunks: 2, TotalStreams: 2}},
	})
	require.Equal(t, []*logproto.ChunkRef{a, spanning, b}, got.Refs)
	require.Equal(t, int64(4), got.Stats.TotalChunks)
	require.Equal(t, int64(3), got.Stats.PostFilterChunks)
	require.Equal(t, int64(3), got.Stats.TotalStreams)
	require.True(t, got.Stats.UsedBloomFilters)
}

func TestMergeSeriesResponses(t *testing.T) {
	s := func(kv ...string) logproto.IndexSeries {
		var ls []logproto.LabelAdapter
		for i := 0; i < len(kv); i += 2 {
			ls = append(ls, logproto.LabelAdapter{Name: kv[i], Value: kv[i+1]})
		}
		return logproto.IndexSeries{Labels: ls}
	}
	got := mergeSeriesResponses([]*logproto.GetSeriesResponse{
		{Series: []logproto.IndexSeries{s("a", "1"), s("a", "2")}},
		{Series: []logproto.IndexSeries{s("a", "2"), s("a", "3")}},
	})
	require.Equal(t, []logproto.IndexSeries{s("a", "1"), s("a", "2"), s("a", "3")}, got.Series)
}

func TestMergeStatsAndVolumeResponses(t *testing.T) {
	require.Equal(t, &logproto.IndexStatsResponse{Streams: 3, Chunks: 5, Bytes: 7, Entries: 9}, mergeStatsResponses([]*logproto.IndexStatsResponse{
		{Streams: 1, Chunks: 2, Bytes: 3, Entries: 4},
		{Streams: 2, Chunks: 3, Bytes: 4, Entries: 5},
	}))

	got := mergeVolumeResponses([]*logproto.VolumeResponse{
		{Volumes: []logproto.Volume{{Name: `{a="1"}`, Volume: 10}, {Name: `{a="2"}`, Volume: 5}}, Limit: 2},
		{Volumes: []logproto.Volume{{Name: `{a="3"}`, Volume: 8}, {Name: `{a="2"}`, Volume: 4}}, Limit: 2},
	}, 2)
	require.Equal(t, []logproto.Volume{{Name: `{a="1"}`, Volume: 10}, {Name: `{a="2"}`, Volume: 9}}, got.Volumes)
}

// shardOwnerAddrs returns the addresses of the owners of any of shards of the
// tenant's index in table.
func (f *fanoutFixture) shardOwnerAddrs(t *testing.T, table string, shards ...index.ShardAnnotation) map[string]struct{} {
	t.Helper()
	addrs := map[string]struct{}{}
	for _, shard := range shards {
		rs, err := f.ownership.Owners("tenant", table, shard, IndexOwnersRead)
		require.NoError(t, err)
		require.Len(t, rs.Instances, ReplicationFactor)
		for _, a := range rs.GetAddresses() {
			addrs[a] = struct{}{}
		}
	}
	return addrs
}

// shardLabelsOf returns the shard label value each call's matchers carry.
func shardLabelsOf(t *testing.T, calls []fanoutCall) []string {
	t.Helper()
	var values []string
	for _, c := range calls {
		values = append(values, requestShardLabel(t, c.matchers))
	}
	return values
}

// requestShardLabel returns the value of the shard label in matchers, or "".
func requestShardLabel(t *testing.T, matchers string) string {
	t.Helper()
	ms, err := syntax.ParseMatchers(matchers, true)
	require.NoError(t, err, matchers)
	for _, m := range ms {
		if m.Name == astmapper.ShardLabel {
			return m.Value
		}
	}
	return ""
}

// callsByTable groups the recorded calls by the table their range falls in.
func callsByTable(calls []fanoutCall) map[string][]fanoutCall {
	byTable := map[string][]fanoutCall{}
	for _, c := range calls {
		table := fmt.Sprintf("index_%d", int64(c.from/day))
		byTable[table] = append(byTable[table], c)
	}
	return byTable
}

func TestPerIndexShards_FanOutByShard(t *testing.T) {
	const (
		k = 4
		n = 20000
	)
	f := newShardedFanoutFixture(t, nil, k)
	f.gateways.sharedChunk = &logproto.ChunkRef{Fingerprint: 1, UserID: "tenant", From: dayStart(n+1) - 1000, Through: dayStart(n + 1)}
	ctx := user.InjectOrgID(context.Background(), "tenant")
	tables := []string{"index_20000", "index_20001"}
	from, through := dayStart(n), dayStart(n+2)-1

	t.Run("without a shard annotation every shard of every table is read", func(t *testing.T) {
		f.gateways.reset()
		resp, err := f.client.GetChunkRef(ctx, &logproto.GetChunkRefRequest{From: from, Through: through, Matchers: `{a="b"}`})
		require.NoError(t, err)

		byTable := callsByTable(f.gateways.recorded())
		require.Len(t, byTable, len(tables))
		for _, table := range tables {
			calls := byTable[table]
			require.Len(t, calls, k, table)
			// each part carries its shard, and goes to an owner of that shard
			require.ElementsMatch(t, []string{"0_of_4", "1_of_4", "2_of_4", "3_of_4"}, shardLabelsOf(t, calls))
			for _, c := range calls {
				shard, err := index.ParseShardString(requestShardLabel(t, c.matchers))
				require.NoError(t, err)
				require.Contains(t, f.shardOwnerAddrs(t, table, shard), c.addr, "%s %s sent to %s, which does not own it", table, shard, c.addr)
			}
		}
		// The fake data falls in the first shard. The chunk that crosses
		// the table boundary is returned once.
		require.Len(t, resp.Refs, len(tables)+1)
		require.Contains(t, resp.Refs, f.gateways.sharedChunk)

		parts := findMetric(t, f.reg, "loki_index_gateway_client_request_parts", map[string]string{"operation": "GetChunkRef"})
		require.NotNil(t, parts)
		require.Equal(t, uint64(1), parts.GetHistogram().GetSampleCount())
		require.Equal(t, float64(len(tables)*k), parts.GetHistogram().GetSampleSum())
		tbls := findMetric(t, f.reg, "loki_index_gateway_client_request_tables", map[string]string{"operation": "GetChunkRef"})
		require.NotNil(t, tbls)
		require.Equal(t, float64(len(tables)), tbls.GetHistogram().GetSampleSum())
	})

	t.Run("a power of two shard annotation reads the shards it overlaps", func(t *testing.T) {
		f.gateways.reset()
		// 1_of_2 is the upper half of the fingerprint space: shards 2 and 3 of 4.
		_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: from, Through: through, Matchers: `{a="b", __cortex_shard__="1_of_2"}`})
		require.NoError(t, err)

		byTable := callsByTable(f.gateways.recorded())
		require.Len(t, byTable, len(tables))
		for _, table := range tables {
			calls := byTable[table]
			require.Len(t, calls, 2, table)
			// the coarser request shard is narrowed to each part's shard
			require.ElementsMatch(t, []string{"2_of_4", "3_of_4"}, shardLabelsOf(t, calls))
			for _, c := range calls {
				shard, err := index.ParseShardString(requestShardLabel(t, c.matchers))
				require.NoError(t, err)
				require.Contains(t, f.shardOwnerAddrs(t, table, shard), c.addr)
			}
		}
	})

	t.Run("a finer power of two shard annotation reads the one shard holding it", func(t *testing.T) {
		f.gateways.reset()
		// 5_of_8 lies within 2_of_4.
		_, err := f.client.GetSeries(ctx, &logproto.GetSeriesRequest{From: from, Through: through, Matchers: `{a="b", __cortex_shard__="5_of_8"}`})
		require.NoError(t, err)

		byTable := callsByTable(f.gateways.recorded())
		for _, table := range tables {
			calls := byTable[table]
			require.Len(t, calls, 1, table)
			require.Contains(t, f.shardOwnerAddrs(t, table, index.NewShard(2, 4)), calls[0].addr)
			// the finer request shard is kept
			require.Equal(t, "5_of_8", requestShardLabel(t, calls[0].matchers))
		}
	})

	t.Run("a bounded shard annotation reads the shards it overlaps", func(t *testing.T) {
		f.gateways.reset()
		// a bounded shard across the boundary between shards 0 and 1 of 4
		bounded := logql.NewBoundedShard(logproto.Shard{Bounds: logproto.FPBounds{Min: 1<<62 - 10, Max: 1<<62 + 10}})
		_, err := f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: from, Through: through, Matchers: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded.String())})
		require.NoError(t, err)

		byTable := callsByTable(f.gateways.recorded())
		for _, table := range tables {
			calls := byTable[table]
			require.Len(t, calls, 2, table)
			// the bounded range is clipped to each part's shard
			require.ElementsMatch(t, []string{
				logql.NewBoundedShard(logproto.Shard{Bounds: logproto.FPBounds{Min: 1<<62 - 10, Max: 1<<62 - 1}}).String(),
				logql.NewBoundedShard(logproto.Shard{Bounds: logproto.FPBounds{Min: 1 << 62, Max: 1<<62 + 10}}).String(),
			}, shardLabelsOf(t, calls))
			owners := f.shardOwnerAddrs(t, table, index.NewShard(0, 4), index.NewShard(1, 4))
			for _, c := range calls {
				require.Contains(t, owners, c.addr)
			}
		}

		f.gateways.reset()
		// a bounded shard within shard 3 of 4
		bounded = logql.NewBoundedShard(logproto.Shard{Bounds: logproto.FPBounds{Min: 3<<62 + 1, Max: math.MaxUint64}})
		_, err = f.client.GetStats(ctx, &logproto.IndexStatsRequest{From: from, Through: through, Matchers: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded.String())})
		require.NoError(t, err)
		byTable = callsByTable(f.gateways.recorded())
		for _, table := range tables {
			calls := byTable[table]
			require.Len(t, calls, 1, table)
			require.Contains(t, f.shardOwnerAddrs(t, table, index.NewShard(3, 4)), calls[0].addr)
		}
	})

	t.Run("a single table request with a shard annotation is sent unchanged", func(t *testing.T) {
		f.gateways.reset()
		req := &logproto.IndexStatsRequest{From: dayStart(n) + 10, Through: dayStart(n) + 20, Matchers: `{a="b", __cortex_shard__="3_of_4"}`}
		_, err := f.client.GetStats(ctx, req)
		require.NoError(t, err)
		calls := f.gateways.recorded()
		require.Len(t, calls, 1)
		require.Equal(t, req.From, calls[0].from)
		require.Equal(t, req.Through, calls[0].through)
		require.Contains(t, f.shardOwnerAddrs(t, "index_20000", index.NewShard(3, 4)), calls[0].addr)
	})

	t.Run("GetShards over one table is planned by the owners of every shard", func(t *testing.T) {
		f.gateways.reset()
		resp, err := f.client.GetShards(ctx, &logproto.ShardsRequest{From: dayStart(n) + 10, Through: dayStart(n) + 20, Query: `{a="b"}`})
		require.NoError(t, err)
		calls := f.gateways.recorded()
		require.Len(t, calls, k)
		// each part plans one shard, by one of its owners
		require.ElementsMatch(t, []string{"0_of_4", "1_of_4", "2_of_4", "3_of_4"}, shardLabelsOf(t, calls))
		for _, c := range calls {
			require.Equal(t, "GetShards", c.op)
			shard, err := index.ParseShardString(requestShardLabel(t, c.matchers))
			require.NoError(t, err)
			require.Contains(t, f.shardOwnerAddrs(t, "index_20000", shard), c.addr)
		}
		// The fake gateways plan nothing: the concatenation is the single full shard.
		require.Equal(t, []logproto.Shard{{Bounds: logproto.FPBounds{Min: 0, Max: math.MaxUint64}, Stats: &logproto.IndexStatsResponse{}}}, resp.Shards)

		single := findMetric(t, f.reg, "loki_index_gateway_client_get_shards_requests_total", map[string]string{"tables": "single"})
		require.NotNil(t, single)
		require.Equal(t, float64(1), single.GetCounter().GetValue())
		parts := findMetric(t, f.reg, "loki_index_gateway_client_request_parts", map[string]string{"operation": "GetShards"})
		require.NotNil(t, parts)
		require.Equal(t, float64(k), parts.GetHistogram().GetSampleSum())
	})

	t.Run("GetShards over several tables reads every shard owner", func(t *testing.T) {
		f.gateways.reset()
		_, err := f.client.GetShards(ctx, &logproto.ShardsRequest{From: from, Through: through, Query: `{a="b"}`})
		require.NoError(t, err)
		byTable := callsByTable(f.gateways.recorded())
		require.Len(t, byTable, len(tables))
		for _, table := range tables {
			require.Len(t, byTable[table], k)
			require.ElementsMatch(t, []string{"0_of_4", "1_of_4", "2_of_4", "3_of_4"}, shardLabelsOf(t, byTable[table]))
			for _, c := range byTable[table] {
				shard, err := index.ParseShardString(requestShardLabel(t, c.matchers))
				require.NoError(t, err)
				require.Contains(t, f.shardOwnerAddrs(t, table, shard), c.addr)
			}
		}
	})
}

func TestNarrowMatchers(t *testing.T) {
	bounded := func(minFP, maxFP model.Fingerprint) string {
		return logql.NewBoundedShard(logproto.Shard{Bounds: logproto.FPBounds{Min: minFP, Max: maxFP}}).String()
	}
	for _, tc := range []struct {
		desc     string
		matchers string
		shard    index.ShardAnnotation
		want     string
	}{
		{desc: "unsplit index leaves the matchers alone", matchers: `{a="b"}`, shard: WholeIndexShard, want: `{a="b"}`},
		{desc: "no request shard: the part's shard", matchers: `{a="b"}`, shard: index.NewShard(1, 4), want: `{a="b", __cortex_shard__="1_of_4"}`},
		{desc: "empty matchers: the part's shard", matchers: ``, shard: index.NewShard(1, 4), want: `{__cortex_shard__="1_of_4"}`},
		{desc: "coarser request shard: the part's shard", matchers: `{a="b", __cortex_shard__="0_of_2"}`, shard: index.NewShard(1, 4), want: `{a="b", __cortex_shard__="1_of_4"}`},
		{desc: "same request shard: unchanged", matchers: `{a="b", __cortex_shard__="1_of_4"}`, shard: index.NewShard(1, 4), want: `{a="b", __cortex_shard__="1_of_4"}`},
		{desc: "finer request shard: kept", matchers: `{a="b", __cortex_shard__="3_of_8"}`, shard: index.NewShard(1, 4), want: `{a="b", __cortex_shard__="3_of_8"}`},
		{desc: "bounded inside the shard: kept", matchers: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(1<<62+5, 1<<62+10)), shard: index.NewShard(1, 4), want: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(1<<62+5, 1<<62+10))},
		{desc: "bounded across the start of the shard: clipped", matchers: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(1<<62-5, 1<<62+10)), shard: index.NewShard(1, 4), want: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(1<<62, 1<<62+10))},
		{desc: "bounded covering the last shard: the part's shard", matchers: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(3<<62-5, math.MaxUint64)), shard: index.NewShard(3, 4), want: `{a="b", __cortex_shard__="3_of_4"}`},
		{desc: "bounded across the start of the last shard: clipped", matchers: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(3<<62-5, math.MaxUint64-100)), shard: index.NewShard(3, 4), want: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(3<<62, math.MaxUint64-100))},
		{desc: "bounded inside the last shard up to the maximum fingerprint: kept whole", matchers: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(3<<62+5, math.MaxUint64)), shard: index.NewShard(3, 4), want: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(3<<62+5, math.MaxUint64))},
		{desc: "bounded covering the shard: the part's shard", matchers: fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded(0, math.MaxUint64)), shard: index.NewShard(1, 4), want: `{a="b", __cortex_shard__="1_of_4"}`},
		{desc: "unparsable matchers: unchanged", matchers: `nope`, shard: index.NewShard(1, 4), want: `nope`},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			got := narrowMatchers(tc.matchers, requestShard(tc.matchers), tc.shard)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestRequestShard(t *testing.T) {
	require.Nil(t, requestShard(""))
	require.Nil(t, requestShard(`{a="b"}`))
	require.Nil(t, requestShard(`not matchers`))
	require.Nil(t, requestShard(`{a="b", __cortex_shard__="bogus"}`))

	shard := requestShard(`{a="b", __cortex_shard__="1_of_2"}`)
	require.NotNil(t, shard)
	from, through := shard.GetFromThrough()
	require.Equal(t, model.Fingerprint(1<<63), from)
	require.Equal(t, model.Fingerprint(math.MaxUint64), through)

	bounded := logql.NewBoundedShard(logproto.Shard{Bounds: logproto.FPBounds{Min: 10, Max: 20}})
	shard = requestShard(fmt.Sprintf(`{a="b", __cortex_shard__=%q}`, bounded.String()))
	require.NotNil(t, shard)
	from, through = shard.GetFromThrough()
	require.Equal(t, model.Fingerprint(10), from)
	require.Equal(t, model.Fingerprint(21), through)
}

func TestShardsFor(t *testing.T) {
	f := newShardedFanoutFixture(t, nil, 4)
	unsplit := newFanoutFixture(t, nil)

	require.Equal(t, []index.ShardAnnotation{WholeIndexShard}, unsplit.client.shardsFor("tenant", nil))
	require.Equal(t, []index.ShardAnnotation{WholeIndexShard}, unsplit.client.shardsFor("tenant", requestShard(`{__cortex_shard__="3_of_4"}`)))

	require.Equal(t, IndexShards(4), f.client.shardsFor("tenant", nil))
	require.Equal(t, []index.ShardAnnotation{index.NewShard(3, 4)}, f.client.shardsFor("tenant", requestShard(`{__cortex_shard__="3_of_4"}`)))
	require.Equal(t, []index.ShardAnnotation{index.NewShard(0, 4), index.NewShard(1, 4)}, f.client.shardsFor("tenant", requestShard(`{__cortex_shard__="0_of_2"}`)))
	// an empty bounded range selects nothing; one owner answers it
	empty := emptyFilter{}
	require.Equal(t, []index.ShardAnnotation{index.NewShard(0, 4)}, f.client.shardsFor("tenant", empty))
}

type emptyFilter struct{}

func (emptyFilter) Match(model.Fingerprint) bool                           { return false }
func (emptyFilter) GetFromThrough() (model.Fingerprint, model.Fingerprint) { return 5, 5 }

func TestConcatShardsResponses(t *testing.T) {
	st := func(streams uint64) *logproto.IndexStatsResponse {
		return &logproto.IndexStatsResponse{Streams: streams, Chunks: streams * 2}
	}
	shard := func(minFP, maxFP uint64, streams uint64) logproto.Shard {
		return logproto.Shard{Bounds: logproto.FPBounds{Min: model.Fingerprint(minFP), Max: model.Fingerprint(maxFP)}, Stats: st(streams)}
	}
	group := func(n int) logproto.ChunkRefGroup {
		return logproto.ChunkRefGroup{Refs: []*logproto.ChunkRef{{Fingerprint: uint64(n)}}}
	}
	shards := IndexShards(2)
	half := uint64(1 << 63)

	t.Run("plans are clipped to their shard and joined in order", func(t *testing.T) {
		got := concatShardsResponses([]*logproto.ShardsResponse{
			// the owners of shard 0 plan over the whole space from what they hold
			{Shards: []logproto.Shard{shard(0, 100, 3), shard(101, math.MaxUint64, 2)}, ChunkGroups: []logproto.ChunkRefGroup{group(1), group(2)}},
			{Shards: []logproto.Shard{shard(0, math.MaxUint64, 4)}, ChunkGroups: []logproto.ChunkRefGroup{group(3)}},
		}, shards)
		require.Equal(t, []logproto.Shard{
			shard(0, 100, 3),
			shard(101, half-1, 2),
			shard(half, math.MaxUint64, 4),
		}, got.Shards)
		require.Equal(t, []logproto.ChunkRefGroup{group(1), group(2), group(3)}, got.ChunkGroups)

		// the plan covers the fingerprint space contiguously
		require.Equal(t, model.Fingerprint(0), got.Shards[0].Bounds.Min)
		for i := 1; i < len(got.Shards); i++ {
			require.Equal(t, got.Shards[i-1].Bounds.Max+1, got.Shards[i].Bounds.Min)
		}
		require.Equal(t, model.Fingerprint(math.MaxUint64), got.Shards[len(got.Shards)-1].Bounds.Max)
	})

	t.Run("an empty plan of one shard is folded into its neighbour", func(t *testing.T) {
		got := concatShardsResponses([]*logproto.ShardsResponse{
			{Shards: []logproto.Shard{shard(0, math.MaxUint64, 0)}},
			{Shards: []logproto.Shard{shard(0, math.MaxUint64, 4)}},
		}, shards)
		require.Equal(t, []logproto.Shard{shard(0, math.MaxUint64, 4)}, got.Shards)

		got = concatShardsResponses([]*logproto.ShardsResponse{
			{Shards: []logproto.Shard{shard(0, 10, 2), shard(11, math.MaxUint64, 1)}},
			{Shards: []logproto.Shard{shard(0, math.MaxUint64, 0)}},
		}, shards)
		require.Equal(t, []logproto.Shard{shard(0, 10, 2), shard(11, math.MaxUint64, 1)}, got.Shards)
	})

	t.Run("no chunks at all is the single full shard", func(t *testing.T) {
		got := concatShardsResponses([]*logproto.ShardsResponse{
			{Shards: []logproto.Shard{shard(0, math.MaxUint64, 0)}},
			{},
		}, shards)
		require.Equal(t, []logproto.Shard{{Bounds: logproto.FPBounds{Min: 0, Max: math.MaxUint64}, Stats: &logproto.IndexStatsResponse{}}}, got.Shards)
	})

	t.Run("statistics are merged", func(t *testing.T) {
		a := &logproto.ShardsResponse{Shards: []logproto.Shard{shard(0, 10, 1)}}
		a.Statistics.Index.TotalChunks = 3
		b := &logproto.ShardsResponse{Shards: []logproto.Shard{shard(0, math.MaxUint64, 1)}}
		b.Statistics.Index.TotalChunks = 4
		got := concatShardsResponses([]*logproto.ShardsResponse{a, b}, shards)
		require.Equal(t, int64(7), got.Statistics.Index.TotalChunks)
	})
}
