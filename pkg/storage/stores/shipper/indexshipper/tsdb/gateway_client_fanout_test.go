package tsdb

import (
	"context"
	"fmt"
	"math/rand"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/middleware"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/grafana/loki/v3/pkg/indexgateway"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/fetcher"
	"github.com/grafana/loki/v3/pkg/storage/config"
	shipperindex "github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/validation"
)

// These tests check that an index gateway client with per_index sharding,
// which splits each request by table and merges the answers, returns what one
// request answered by one index gateway returns. The index gateways are real,
// over real TSDB files, one set per table, built the way ingesters build them:
// each chunk is indexed in every table its time range overlaps.

const (
	fanoutTenant = "fake"
	fanoutBase   = 20000 // first table number of the fixture
)

var fanoutDay = model.Time(config.ObjectStorageIndexRequiredPeriod / time.Millisecond)

func fanoutDayStart(n int) model.Time { return model.Time(fanoutBase+n) * fanoutDay }

var (
	fanoutHour = model.Time(time.Hour / time.Millisecond)
)

// fanoutParts returns the part of [from, through] each table that
// IndexBuckets picks covers: what the per_index client should send.
func fanoutParts(from, through model.Time, tableRange config.TableRange) [][2]model.Time {
	var parts [][2]model.Time
	for _, b := range IndexBuckets(from, through, config.TableRanges{tableRange}) {
		parts = append(parts, [2]model.Time{max(from, b.BucketStart), min(through, b.BucketStart+fanoutDay-1)})
	}
	return parts
}

// fanoutSeries is the fixture: four days, with chunks within a day, chunks
// spanning one or two midnights, a chunk starting exactly at midnight and a
// single-sample chunk exactly at midnight.
func fanoutSeries() []LoadableSeries {
	var checksum uint32
	chk := func(from, through model.Time) index.ChunkMeta {
		checksum++
		return index.ChunkMeta{MinTime: int64(from), MaxTime: int64(through), Checksum: checksum, KB: 10 + checksum, Entries: 100 + checksum}
	}
	d := fanoutDayStart
	return []LoadableSeries{
		{
			Labels: labels.FromStrings("app", "a", "env", "prod"),
			Chunks: index.ChunkMetas{
				chk(d(0)+fanoutHour, d(0)+2*fanoutHour),
				chk(d(0)+23*fanoutHour, d(1)+fanoutHour), // spans midnight
				chk(d(1)+5*fanoutHour, d(1)+6*fanoutHour),
				chk(d(2)+5*fanoutHour, d(2)+6*fanoutHour),
				chk(d(3)+5*fanoutHour, d(3)+6*fanoutHour),
			},
		},
		{
			Labels: labels.FromStrings("app", "b", "env", "dev"),
			Chunks: index.ChunkMetas{
				chk(d(1), d(1)),            // a single sample at midnight
				chk(d(2), d(2)+fanoutHour), // starts at midnight
				chk(d(0)+3*fanoutHour, d(0)+4*fanoutHour),
			},
		},
		{
			Labels: labels.FromStrings("app", "c", "env", "prod", "pod", "x"),
			Chunks: index.ChunkMetas{
				chk(d(3)+fanoutHour, d(3)+2*fanoutHour),
			},
		},
		{
			Labels: labels.FromStrings("app", "a", "env", "dev"),
			Chunks: index.ChunkMetas{
				chk(d(1)+23*fanoutHour, d(3)+fanoutHour), // spans two midnights
			},
		},
	}
}

// fanoutTableRange returns the tables of a period with a sharded index copy.
func fanoutTableRange() config.TableRange {
	return config.TableRange{
		Start: fanoutBase - 10,
		End:   fanoutBase + 10,
		PeriodConfig: &config.PeriodConfig{
			IndexType: "tsdb",
			Schema:    "v13",
			IndexTables: config.IndexPeriodicTableConfig{
				ShardedPathPrefix:   "index_sharded/",
				PeriodicTableConfig: config.PeriodicTableConfig{Prefix: "index_", Period: config.ObjectStorageIndexRequiredPeriod},
			},
		},
	}
}

// fanoutShipper serves the fixture's TSDB files by table.
type fanoutShipper map[string][]*TSDBFile

func (s fanoutShipper) ForEachConcurrent(_ context.Context, table, _ string, callback shipperindex.ForEachIndexCallback) error {
	for _, f := range s[table] {
		if err := callback(false, f); err != nil {
			return err
		}
	}
	return nil
}

// buildFanoutShipper indexes each chunk of series in every table its time
// range overlaps, as ingesters do.
func buildFanoutShipperWithShards(t *testing.T, series []LoadableSeries, tableRange config.TableRange, k int) fanoutShipper {
	byTable := map[string][]LoadableSeries{}
	for _, s := range series {
		perTable := map[string]index.ChunkMetas{}
		for _, c := range s.Chunks {
			for _, b := range IndexBuckets(model.Time(c.MinTime), model.Time(c.MaxTime), config.TableRanges{tableRange}) {
				perTable[b.Prefix] = append(perTable[b.Prefix], c)
			}
		}
		for table, chks := range perTable {
			byTable[table] = append(byTable[table], LoadableSeries{Labels: s.Labels, Chunks: chks})
		}
	}

	shipper := fanoutShipper{}
	for table, ss := range byTable {
		if k < 2 {
			shipper[table] = []*TSDBFile{BuildIndex(t, t.TempDir(), ss)}
			continue
		}
		for _, shard := range indexgateway.IndexShards(k) {
			var inShard []LoadableSeries
			for _, s := range ss {
				if shard.Match(model.Fingerprint(labels.StableHash(s.Labels))) {
					inShard = append(inShard, s)
				}
			}
			if len(inShard) == 0 {
				continue
			}
			shipper[table] = append(shipper[table], buildTestIndex(t, t.TempDir(), inShard, shard))
		}
	}
	return shipper
}

// fanoutQuerier is the index gateway's view of the index, as the TSDB store
// builds it: an IndexClient over an indexShipperQuerier, which reads the tables
// IndexBuckets picks, with GetChunks keeping the chunks the store's time range
// filter keeps.
type fanoutQuerier struct {
	*IndexClient
}

func (q fanoutQuerier) GetChunks(ctx context.Context, userID string, from, through model.Time, predicate chunk.Predicate, _ *logproto.ChunkRefGroup) ([][]chunk.Chunk, []*fetcher.Fetcher, error) {
	refs, err := q.GetChunkRefs(ctx, userID, from, through, predicate)
	if err != nil {
		return nil, nil, err
	}
	// Same rule as filterForTimeRange in pkg/storage/stores.
	chunks := make([]chunk.Chunk, 0, len(refs))
	for _, ref := range refs {
		if (through >= ref.From && from < ref.Through) || (ref.From == from && ref.Through == from) {
			chunks = append(chunks, chunk.Chunk{ChunkRef: ref})
		}
	}
	return [][]chunk.Chunk{chunks}, []*fetcher.Fetcher{nil}, nil
}

func (q fanoutQuerier) Stop() {}

// fanoutCalls records which index gateway received which request.
type fanoutCalls struct {
	mu    sync.Mutex
	calls []fanoutCall
}

type fanoutCall struct {
	addr, method  string
	from, through model.Time
}

func (c *fanoutCalls) record(addr, method string, req any) {
	call := fanoutCall{addr: addr, method: method}
	switch r := req.(type) {
	case *logproto.GetChunkRefRequest:
		call.from, call.through = r.From, r.Through
	case *logproto.GetSeriesRequest:
		call.from, call.through = r.From, r.Through
	case *logproto.LabelNamesForMetricNameRequest:
		call.from, call.through = r.From, r.Through
	case *logproto.LabelValuesForMetricNameRequest:
		call.from, call.through = r.From, r.Through
	case *logproto.IndexStatsRequest:
		call.from, call.through = r.From, r.Through
	case *logproto.VolumeRequest:
		call.from, call.through = r.From, r.Through
	case *logproto.ShardsRequest:
		call.from, call.through = r.From, r.Through
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

func (c *fanoutCalls) take() []fanoutCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	calls := c.calls
	c.calls = nil
	return calls
}

type fanoutEnv struct {
	perIndex, single *indexgateway.GatewayClient
	ownership        *indexgateway.IndexOwnership
	calls            *fanoutCalls
	tableRange       config.TableRange
	// shardFactor is the tenant's shard factor: the files of each table are
	// split k ways and the per_index client routes per shard.
}

func newFanoutEnv(t *testing.T) *fanoutEnv {
	return newFanoutEnvWithShards(t, 1)
}

// newFanoutEnvWithShards is newFanoutEnv for a period whose index is split k
// ways. Every gateway serves every file; which files an owner would hold is
// covered by the ownership filter tests, this checks routing and answers.
func newFanoutEnvWithShards(t *testing.T, k int) *fanoutEnv {
	t.Helper()
	logger := log.NewNopLogger()
	tableRange := fanoutTableRange()

	limits, err := validation.NewOverrides(validation.Limits{IndexGatewayShardSize: 0, VolumeMaxSeries: 1000, TSDBMaxBytesPerShard: 1 << 30, TSDBShardedIndexShardFactor: k}, nil)
	require.NoError(t, err)

	idx := newIndexShipperQuerier(buildFanoutShipperWithShards(t, fanoutSeries(), tableRange, k), tableRange)
	gw, err := indexgateway.NewIndexGateway(indexgateway.Config{}, limits, logger, nil, fanoutQuerier{NewIndexClient(idx, DefaultIndexClientOptions(), limits)}, nil, nil)
	require.NoError(t, err)

	// Six index gateways, all answering from the same index.
	calls := &fanoutCalls{}
	var addrs []string
	for range 6 {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := lis.Addr().String()
		srv := grpc.NewServer(
			grpc.ChainUnaryInterceptor(middleware.ServerUserHeaderInterceptor, func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				if info.FullMethod != grpc_health_v1.Health_Check_FullMethodName {
					calls.record(addr, info.FullMethod, req)
				}
				return handler(ctx, req)
			}),
			grpc.ChainStreamInterceptor(middleware.StreamServerUserHeaderInterceptor, func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
				return handler(srv, &recordingStream{ServerStream: ss, record: func(req any) { calls.record(addr, info.FullMethod, req) }})
			}),
		)
		logproto.RegisterIndexGatewayServer(srv, gw)
		grpc_health_v1.RegisterHealthServer(srv, servingHealth{})
		go func() { _ = srv.Serve(lis) }()
		t.Cleanup(srv.Stop)
		addrs = append(addrs, addr)
	}

	r := newFanoutRing(t, addrs)
	newClient := func(perIndex bool) *indexgateway.GatewayClient {
		cfg := indexgateway.ClientConfig{}
		flagext.DefaultValues(&cfg)
		cfg.Mode = indexgateway.RingMode
		cfg.Ring = r
		cfg.PerIndexOwnership = perIndex
		cfg.TableRange = tableRange
		c, err := indexgateway.NewGatewayClient(cfg, prometheus.NewRegistry(), limits, logger, constants.Loki)
		require.NoError(t, err)
		t.Cleanup(c.Stop)
		return c
	}

	return &fanoutEnv{
		perIndex:   newClient(true),
		single:     newClient(false),
		ownership:  indexgateway.NewIndexOwnership(r),
		calls:      calls,
		tableRange: tableRange,
	}
}

// servingHealth reports every service as serving.
type servingHealth struct {
	grpc_health_v1.UnimplementedHealthServer
}

func (servingHealth) Check(context.Context, *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

type recordingStream struct {
	grpc.ServerStream
	record func(any)
}

func (s *recordingStream) RecvMsg(m any) error {
	err := s.ServerStream.RecvMsg(m)
	if err == nil {
		s.record(m)
	}
	return err
}

func newFanoutRing(t *testing.T, addrs []string) *ring.Ring {
	t.Helper()
	logger := log.NewNopLogger()
	descs := map[string]ring.InstanceDesc{}
	rnd := rand.New(rand.NewSource(1))
	for _, addr := range addrs {
		tokens := make([]uint32, 0, 16)
		for range 16 {
			tokens = append(tokens, rnd.Uint32())
		}
		slices.Sort(tokens)
		descs[addr] = ring.InstanceDesc{
			Addr:                addr,
			State:               ring.ACTIVE,
			Timestamp:           time.Now().Unix(),
			RegisteredTimestamp: time.Now().Add(-time.Hour).Unix(),
			Tokens:              tokens,
		}
	}

	kvStore, closer := consul.NewInMemoryClient(ring.GetCodec(), logger, nil)
	t.Cleanup(func() { _ = closer.Close() })
	require.NoError(t, kvStore.CAS(context.Background(), "ring", func(any) (any, bool, error) {
		return &ring.Desc{Ingesters: descs}, true, nil
	}))
	r, err := ring.New(ring.Config{KVStore: kv.Config{Mock: kvStore}, HeartbeatTimeout: time.Hour, ReplicationFactor: 2}, "indexgateway", "ring", logger, nil)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), r))
	t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), r) })
	require.Eventually(t, func() bool { return r.InstancesCount() == len(addrs) }, time.Minute, 10*time.Millisecond)
	return r
}

// checkCallsGoToOwners checks that the per_index client sent each part to an
// owner of its table, and returns the number of calls.
func (e *fanoutEnv) checkCallsGoToOwners(t *testing.T) int {
	t.Helper()
	calls := e.calls.take()
	for _, c := range calls {
		table := fmt.Sprintf("index_%d", int64(c.from/fanoutDay))
		rs, err := e.ownership.Owners(fanoutTenant, table, indexgateway.WholeIndexShard, indexgateway.IndexOwnersRead)
		require.NoError(t, err)
		require.True(t, rs.Includes(c.addr), "%s [%d, %d] for %s sent to %s, not an owner", c.method, c.from, c.through, table, c.addr)
	}
	return len(calls)
}

func TestGatewayClientPerIndex_ShardsReadEveryTable(t *testing.T) {
	e := newFanoutEnv(t)
	ctx := user.InjectOrgID(context.Background(), fanoutTenant)
	req := &logproto.ShardsRequest{From: fanoutDayStart(0) + fanoutHour, Through: fanoutDayStart(3), Query: `{app=~".+"}`, TargetBytesPerShard: 1 << 20}
	var want logproto.IndexStatsResponse
	for _, part := range fanoutParts(req.From, req.Through, e.tableRange) {
		r := *req
		r.From, r.Through = part[0], part[1]
		response, err := e.single.GetShards(ctx, &r)
		require.NoError(t, err)
		sum := sumShardStats(response.Shards)
		want.Streams += sum.Streams
		want.Chunks += sum.Chunks
		want.Bytes += sum.Bytes
		want.Entries += sum.Entries
	}
	e.calls.take()
	got, err := e.perIndex.GetShards(ctx, req)
	require.NoError(t, err)
	require.Equal(t, want, sumShardStats(got.Shards))
	require.Empty(t, got.ChunkGroups)
	require.Equal(t, len(fanoutParts(req.From, req.Through, e.tableRange)), e.checkCallsGoToOwners(t))
}
