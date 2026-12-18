package indexgateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	v2 "github.com/grafana/loki/v3/pkg/iter/v2"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/stores"
	"github.com/grafana/loki/v3/pkg/storage/stores/index"
	tsdb_index "github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/sharding"
	util_test "github.com/grafana/loki/v3/pkg/util"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

type mockLimits struct {
	shardSize        int
	maxCapacity      float64
	maxBytesPerShard int
	precomputeChunks bool
}

func (l mockLimits) IndexGatewayShardSize(_ string) int                   { return l.shardSize }
func (l mockLimits) IndexGatewayMaxCapacity(_ string) float64             { return l.maxCapacity }
func (l mockLimits) TSDBMaxBytesPerShard(_ string) int                    { return l.maxBytesPerShard }
func (l mockLimits) TSDBPrecomputeChunks(_ string) bool                   { return l.precomputeChunks }
func (l mockLimits) MaxQueryLength(context.Context, string) time.Duration { return 0 }
func (l mockLimits) TSDBShardedIndexShardFactor(_ string) int             { return 0 }

func TestVolume(t *testing.T) {
	indexQuerier := newIngesterQuerierMock()
	indexQuerier.On("Volume", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(&logproto.VolumeResponse{Volumes: []logproto.Volume{
		{Name: "bar", Volume: 38},
	}}, nil)

	gateway, err := NewIndexGateway(NewIndexGatewayArgs{
		Limits:       mockLimits{},
		Logger:       util_log.Logger,
		IndexQuerier: indexQuerier,
	})
	require.NoError(t, err)

	ctx := user.InjectOrgID(context.Background(), "test")
	vol, err := gateway.GetVolume(ctx, &logproto.VolumeRequest{Matchers: "{}"})
	require.NoError(t, err)

	require.Equal(t, &logproto.VolumeResponse{Volumes: []logproto.Volume{
		{Name: "bar", Volume: 38},
	}}, vol)
}

func TestGetStats(t *testing.T) {
	hints := &logproto.HintTimeRanges{Ranges: []logproto.HintTimeRange{{Start: time.Unix(1, 0), End: time.Unix(2, 0)}}}
	for _, tc := range []struct {
		desc  string
		hints *logproto.HintTimeRanges
	}{
		{desc: "without hints", hints: nil},
		{desc: "with hints", hints: hints},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			want := &logproto.IndexStatsResponse{Streams: 1, Chunks: 2, Bytes: 3, Entries: 4}
			indexQuerier := newIngesterQuerierMock()
			indexQuerier.On("Stats", "test", model.Time(1000), model.Time(2000), tc.hints, mock.Anything).Return(want, nil)

			gateway, err := NewIndexGateway(NewIndexGatewayArgs{
				Limits:       mockLimits{},
				Logger:       util_log.Logger,
				IndexQuerier: indexQuerier,
			})
			require.NoError(t, err)

			ctx := user.InjectOrgID(context.Background(), "test")
			got, err := gateway.GetStats(ctx, &logproto.IndexStatsRequest{
				From:       1000,
				Through:    2000,
				Matchers:   `{foo="bar"}`,
				HintRanges: tc.hints,
			})
			require.NoError(t, err)
			require.Equal(t, want, got)
			indexQuerier.AssertExpectations(t)
		})
	}
}

type indexQuerierMock struct {
	IndexQuerier
	util_test.ExtendedMock
}

func newIngesterQuerierMock() *indexQuerierMock {
	return &indexQuerierMock{}
}

func (i *indexQuerierMock) Stats(_ context.Context, userID string, from, through model.Time, hints *logproto.HintTimeRanges, matchers ...*labels.Matcher) (*logproto.IndexStatsResponse, error) {
	args := i.Called(userID, from, through, hints, matchers)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*logproto.IndexStatsResponse), args.Error(1)
}

func (i *indexQuerierMock) Volume(_ context.Context, userID string, from, through model.Time, _ int32, _ []string, _ string, matchers ...*labels.Matcher) (*logproto.VolumeResponse, error) {
	args := i.Called(userID, from, through, matchers)

	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*logproto.VolumeResponse), args.Error(1)
}

func (i *indexQuerierMock) OpenChunkCursors(context.Context, string, model.Time, model.Time, ...*labels.Matcher) ([]sharding.ChunkCursor, error) {
	return nil, nil
}

func (i *indexQuerierMock) HasChunkSizingInfo(from, through model.Time) bool {
	args := i.Called(from, through)
	return args.Bool(0)
}

func (i *indexQuerierMock) GetShards(
	_ context.Context,
	userID string,
	from, through model.Time,
	targetBytesPerShard uint64,
	_ chunk.Predicate,
) (*logproto.ShardsResponse, error) {
	args := i.Called(userID, from, through, targetBytesPerShard)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*logproto.ShardsResponse), args.Error(1)
}

func (i *indexQuerierMock) GetChunkRefsWithSizingInfo(
	_ context.Context,
	userID string,
	from, through model.Time,
	_ chunk.Predicate,
) ([]logproto.ChunkRefWithSizingInfo, error) {
	args := i.Called(userID, from, through)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).([]logproto.ChunkRefWithSizingInfo), args.Error(1)
}

// Tests for various cases of the `refWithSizingInfo.Cmp` function
func TestRefWithSizingInfo(t *testing.T) {
	for _, tc := range []struct {
		desc string
		a    refWithSizingInfo
		b    tsdb_index.ChunkMeta
		exp  v2.Ord
	}{
		{
			desc: "less by from",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					From: 1,
				},
			},
			b: tsdb_index.ChunkMeta{
				MinTime: 2,
			},
			exp: v2.Less,
		},
		{
			desc: "eq by from",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					From: 1,
				},
			},
			b: tsdb_index.ChunkMeta{
				MinTime: 1,
			},
			exp: v2.Eq,
		},
		{
			desc: "gt by from",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					From: 2,
				},
			},
			b: tsdb_index.ChunkMeta{
				MinTime: 1,
			},
			exp: v2.Greater,
		},
		{
			desc: "less by through",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					Through: 1,
				},
			},
			b: tsdb_index.ChunkMeta{
				MaxTime: 2,
			},
			exp: v2.Less,
		},
		{
			desc: "eq by through",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					Through: 2,
				},
			},
			b: tsdb_index.ChunkMeta{
				MaxTime: 2,
			},
			exp: v2.Eq,
		},
		{
			desc: "gt by through",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					Through: 2,
				},
			},
			b: tsdb_index.ChunkMeta{
				MaxTime: 1,
			},
			exp: v2.Greater,
		},
		{
			desc: "less by checksum",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					Checksum: 1,
				},
			},
			b: tsdb_index.ChunkMeta{
				Checksum: 2,
			},
			exp: v2.Less,
		},
		{
			desc: "eq by checksum",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					Checksum: 2,
				},
			},
			b: tsdb_index.ChunkMeta{
				Checksum: 2,
			},
			exp: v2.Eq,
		},
		{
			desc: "gt by checksum",
			a: refWithSizingInfo{
				ref: &logproto.ChunkRef{
					Checksum: 2,
				},
			},
			b: tsdb_index.ChunkMeta{
				Checksum: 1,
			},
			exp: v2.Greater,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			require.Equal(t, tc.exp, tc.a.Cmp(tc.b))
		})
	}
}

// TODO(owen-d): more testing for specific cases
func TestAccumulateChunksToShards(t *testing.T) {
	// only check eq by checksum for convenience -- we're not testing the comparison function here
	mkRef := func(fp model.Fingerprint, checksum uint32) logproto.ChunkRef {
		return logproto.ChunkRef{
			Fingerprint: uint64(fp),
			Checksum:    checksum,
		}
	}

	sized := func(ref logproto.ChunkRef, kb, entries uint32) logproto.ChunkRefWithSizingInfo {
		return logproto.ChunkRefWithSizingInfo{
			ChunkRef: ref,
			KB:       kb,
			Entries:  entries,
		}

	}

	filtered := []logproto.ChunkRefWithSizingInfo{
		// shard 0
		sized(mkRef(1, 0), 100, 1),
		sized(mkRef(1, 1), 100, 1),
		sized(mkRef(1, 2), 100, 1),

		// shard 1
		sized(mkRef(2, 10), 100, 1),
		sized(mkRef(2, 20), 100, 1),
		sized(mkRef(2, 30), 100, 1),

		// shard 2 split across multiple series
		sized(mkRef(3, 10), 50, 1),
		sized(mkRef(4, 10), 30, 1),
		sized(mkRef(4, 20), 30, 1),

		// last shard contains leftovers + skip a few fps in between
		sized(mkRef(7, 10), 25, 1),
	}

	shards, err := accumulateChunksToShards(&logproto.ShardsRequest{
		TargetBytesPerShard: 100 << 10,
	}, filtered)
	require.NoError(t, err)

	grps := chunkGroupsForShards(shards, filtered)

	expectedChks := [][]logproto.ChunkRefWithSizingInfo{
		filtered[0:3],
		filtered[3:6],
		filtered[6:9],
		filtered[9:10],
	}
	exp := []logproto.Shard{
		{
			Bounds: logproto.FPBounds{Min: 0, Max: 1},
			Stats: &logproto.IndexStatsResponse{
				Streams: 1,
				Chunks:  3,
				Entries: 3,
				Bytes:   300 << 10,
			},
		},
		{
			Bounds: logproto.FPBounds{Min: 2, Max: 2},
			Stats: &logproto.IndexStatsResponse{
				Streams: 1,
				Chunks:  3,
				Entries: 3,
				Bytes:   300 << 10,
			},
		},
		{
			Bounds: logproto.FPBounds{Min: 3, Max: 6},
			Stats: &logproto.IndexStatsResponse{
				Streams: 2,
				Chunks:  3,
				Entries: 3,
				Bytes:   110 << 10,
			},
		},
		{
			Bounds: logproto.FPBounds{Min: 7, Max: math.MaxUint64},
			Stats: &logproto.IndexStatsResponse{
				Streams: 1,
				Chunks:  1,
				Entries: 1,
				Bytes:   25 << 10,
			},
		},
	}

	require.NoError(t, err)

	for i := range shards {
		require.Equal(t, exp[i], shards[i], "invalid shard at index %d", i)
		for j := range grps[i].Refs {
			require.Equal(t, &expectedChks[i][j].ChunkRef, grps[i].Refs[j], "invalid chunk in grp %d at index %d", i, j)
		}
	}
	require.Equal(t, len(exp), len(shards))

}

type mockGetShardsServer struct {
	ctx  context.Context
	sent []*logproto.ShardsResponse
}

var _ logproto.IndexGateway_GetShardsServer = (*mockGetShardsServer)(nil)

func (s *mockGetShardsServer) Send(response *logproto.ShardsResponse) error {
	s.sent = append(s.sent, response)
	return nil
}

func (s *mockGetShardsServer) Context() context.Context { return s.ctx }

func (s *mockGetShardsServer) SetHeader(_ metadata.MD) error  { panic("unused") }
func (s *mockGetShardsServer) SendHeader(_ metadata.MD) error { panic("unused") }
func (s *mockGetShardsServer) SetTrailer(_ metadata.MD)       { panic("unused") }
func (s *mockGetShardsServer) SendMsg(_ any) error            { panic("unused") }
func (s *mockGetShardsServer) RecvMsg(_ any) error            { panic("unused") }

// sendShards runs a shard request against a gateway backed by indexQuerier and returns the
// single response it streamed back.
func sendShards(t *testing.T, indexQuerier IndexQuerier, tenant string, precomputeChunks bool, req *logproto.ShardsRequest) *logproto.ShardsResponse {
	t.Helper()

	gateway, err := NewIndexGateway(NewIndexGatewayArgs{
		Limits:       mockLimits{precomputeChunks: precomputeChunks},
		Logger:       util_log.Logger,
		IndexQuerier: indexQuerier,
	})
	require.NoError(t, err)

	server := &mockGetShardsServer{ctx: user.InjectOrgID(context.Background(), tenant)}
	require.NoError(t, gateway.GetShards(req, server))
	require.Len(t, server.sent, 1)

	return server.sent[0]
}

func TestGetShards(t *testing.T) {
	const (
		tenant = "fake"
		query  = `{service_name=~".+"}`

		// Every chunk in the fixtures below carries the same number of entries; only
		// the byte size varies, since that is what drives sharding.
		chunkEntries = 10

		// Shard sizes are accumulated from per-chunk KB, so express the target the same
		// way and derive the chunk sizes from it.
		targetKB            = 100
		targetBytesPerShard = targetKB << 10

		smallChunkKB = 4
	)

	var (
		from    = model.Time(1000)
		through = model.Time(2000)

		// Fingerprints of the streams used by the multi-shard fixture
		fpA = model.Fingerprint(1)
		fpB = fpA + 1
		fpC = fpB + 1
	)

	mkRef := func(fp model.Fingerprint, checksum, kb uint32) logproto.ChunkRefWithSizingInfo {
		return logproto.ChunkRefWithSizingInfo{
			ChunkRef: logproto.ChunkRef{
				Fingerprint: uint64(fp),
				UserID:      tenant,
				From:        from,
				Through:     through,
				Checksum:    checksum,
			},
			KB:      kb,
			Entries: chunkEntries,
		}
	}

	// When the index matches nothing, the gateway still has to answer with a shard so the
	// querier has something to execute against.
	noStreamRefs := []logproto.ChunkRefWithSizingInfo{}

	noStreamShards := []logproto.Shard{
		{
			Bounds: logproto.FPBounds{Min: 0, Max: math.MaxUint64},
			Stats:  &logproto.IndexStatsResponse{},
		},
	}

	// A single small stream, which fits in one shard covering the whole keyspace.
	oneStreamChunk := mkRef(fpA, 1, smallChunkKB)
	oneStreamRefs := []logproto.ChunkRefWithSizingInfo{oneStreamChunk}

	oneStreamShards := []logproto.Shard{
		{
			Bounds: logproto.FPBounds{Min: 0, Max: math.MaxUint64},
			Stats: &logproto.IndexStatsResponse{
				Streams: 1,
				Chunks:  1,
				Bytes:   smallChunkKB << 10,
				Entries: chunkEntries,
			},
		},
	}

	oneStreamGroups := []logproto.ChunkRefGroup{
		{Refs: []*logproto.ChunkRef{&oneStreamChunk.ChunkRef}},
	}

	// Three streams, each exactly the size of a whole shard, so none of them can share
	// one. The refs must be ordered by fingerprint, as the index returns them.
	streamAChunk1 := mkRef(fpA, 1, targetKB/2)
	streamAChunk2 := mkRef(fpA, 2, targetKB/2)
	streamBChunk := mkRef(fpB, 1, targetKB)
	streamCChunk := mkRef(fpC, 1, targetKB)
	manyStreamRefs := []logproto.ChunkRefWithSizingInfo{streamAChunk1, streamAChunk2, streamBChunk, streamCChunk}

	manyStreamShards := []logproto.Shard{
		{
			// Starts at the beginning of the keyspace and stops just short of the next stream.
			Bounds: logproto.FPBounds{Min: 0, Max: fpB - 1},
			Stats: &logproto.IndexStatsResponse{
				Streams: 1,
				Chunks:  2,
				Bytes:   targetBytesPerShard,
				Entries: 2 * chunkEntries,
			},
		},
		{
			Bounds: logproto.FPBounds{Min: fpB, Max: fpC - 1},
			Stats: &logproto.IndexStatsResponse{
				Streams: 1,
				Chunks:  1,
				Bytes:   targetBytesPerShard,
				Entries: chunkEntries,
			},
		},
		{
			// The last shard always extends to the end of the keyspace.
			Bounds: logproto.FPBounds{Min: fpC, Max: math.MaxUint64},
			Stats: &logproto.IndexStatsResponse{
				Streams: 1,
				Chunks:  1,
				Bytes:   targetBytesPerShard,
				Entries: chunkEntries,
			},
		},
	}

	// One group per shard, holding that shard's chunks.
	manyStreamGroups := []logproto.ChunkRefGroup{
		{Refs: []*logproto.ChunkRef{&streamAChunk1.ChunkRef, &streamAChunk2.ChunkRef}},
		{Refs: []*logproto.ChunkRef{&streamBChunk.ChunkRef}},
		{Refs: []*logproto.ChunkRef{&streamCChunk.ChunkRef}},
	}

	for _, tc := range []struct {
		desc             string
		refs             []logproto.ChunkRefWithSizingInfo
		precomputeChunks bool
		expectedShards   []logproto.Shard
		expectedGroups   []logproto.ChunkRefGroup
	}{
		{
			desc:             "no chunks yields a single empty shard covering the whole keyspace",
			refs:             noStreamRefs,
			precomputeChunks: true,
			expectedShards:   noStreamShards,
			expectedGroups:   nil,
		},
		{
			desc:             "single shard, chunk refs are discarded when precomputing is disabled",
			refs:             oneStreamRefs,
			precomputeChunks: false,
			expectedShards:   oneStreamShards,
			expectedGroups:   nil,
		},
		{
			desc:             "single shard, chunk refs are returned alongside the shards when precomputing is enabled",
			refs:             oneStreamRefs,
			precomputeChunks: true,
			expectedShards:   oneStreamShards,
			expectedGroups:   oneStreamGroups,
		},
		{
			desc:             "multiple shards, chunk refs are discarded when precomputing is disabled",
			refs:             manyStreamRefs,
			precomputeChunks: false,
			expectedShards:   manyStreamShards,
			expectedGroups:   nil,
		},
		{
			desc:             "multiple shards, chunk refs are grouped per shard when precomputing is enabled",
			refs:             manyStreamRefs,
			precomputeChunks: true,
			expectedShards:   manyStreamShards,
			expectedGroups:   manyStreamGroups,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			indexQuerier := newIngesterQuerierMock()
			indexQuerier.On("HasChunkSizingInfo", from, through).Return(true)
			indexQuerier.On("GetChunkRefsWithSizingInfo", tenant, from, through).Return(tc.refs, nil)

			resp := sendShards(t, indexQuerier, tenant, tc.precomputeChunks, &logproto.ShardsRequest{
				From:                from,
				Through:             through,
				Query:               query,
				TargetBytesPerShard: targetBytesPerShard,
			})

			require.Equal(t, tc.expectedShards, resp.Shards)
			require.Equal(t, tc.expectedGroups, resp.ChunkGroups)

			// Every stream lands in exactly one shard, so the index-level stream count
			// must add up to the per-shard counts.
			var expectedStreams int64
			for _, shard := range tc.expectedShards {
				expectedStreams += int64(shard.Stats.Streams)
			}

			require.Equal(t, int64(len(tc.refs)), resp.Statistics.Index.TotalChunks)
			require.Equal(t, expectedStreams, resp.Statistics.Index.TotalStreams)
			require.Positive(t, resp.Statistics.Index.ShardsDuration)

			indexQuerier.AssertExpectations(t)
		})
	}
}

func TestGetShardsStreamSizing(t *testing.T) {
	const (
		tenant = "fake"
		query  = `{service_name=~".+"}`
	)
	from, through := model.Time(1000), model.Time(2000)

	mkRef := func(fp uint64, checksum, kb, entries uint32) logproto.ChunkRefWithSizingInfo {
		return logproto.ChunkRefWithSizingInfo{
			ChunkRef: logproto.ChunkRef{Fingerprint: fp, UserID: tenant, From: from, Through: through, Checksum: checksum},
			KB:       kb,
			Entries:  entries,
		}
	}
	refs := []logproto.ChunkRefWithSizingInfo{mkRef(1, 1, 10, 1), mkRef(1, 2, 20, 2), mkRef(2, 3, 30, 3)}
	manyStreams := make([]logproto.ChunkRefWithSizingInfo, 2*sizingStreamsPerResponse+1)
	for i := range manyStreams {
		manyStreams[i] = mkRef(uint64(i), 1, 1, 1)
	}
	manyChunks := make([]logproto.ChunkRefWithSizingInfo, 2*sizingChunksPerResponse+1)
	for i := range manyChunks {
		manyChunks[i] = mkRef(1, uint32(i), 1, 1)
	}

	for _, tc := range []struct {
		desc             string
		refs             []logproto.ChunkRefWithSizingInfo
		precomputeChunks bool
		expected         *logproto.ShardsSizing
		responses        int
		streams, chunks  int
	}{
		{
			desc:      "without precomputing, per-stream totals",
			refs:      refs,
			expected:  &logproto.ShardsSizing{Streams: []logproto.StreamSizing{{Fingerprint: 1, Chunks: 2, Entries: 3, Bytes: 30 << 10}, {Fingerprint: 2, Chunks: 1, Entries: 3, Bytes: 30 << 10}}},
			responses: 1,
			streams:   2,
		},
		{
			desc:             "with precomputing, the chunks",
			refs:             refs,
			precomputeChunks: true,
			expected: &logproto.ShardsSizing{HasAllChunkRefs: true, Chunks: []logproto.ChunkSizing{
				{Ref: refs[0].ChunkRef, Kb: 10, Entries: 1},
				{Ref: refs[1].ChunkRef, Kb: 20, Entries: 2},
				{Ref: refs[2].ChunkRef, Kb: 30, Entries: 3},
			}},
			responses: 1,
			chunks:    3,
		},
		{
			desc:      "no refs still answers with sizing",
			expected:  &logproto.ShardsSizing{},
			responses: 1,
		},
		{
			desc:      "stream totals span multiple responses",
			refs:      manyStreams,
			responses: 3,
			streams:   len(manyStreams),
		},
		{
			desc:             "chunk refs span multiple responses",
			refs:             manyChunks,
			precomputeChunks: true,
			responses:        3,
			chunks:           len(manyChunks),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			indexQuerier := newIngesterQuerierMock()
			indexQuerier.On("HasChunkSizingInfo", from, through).Return(true)
			indexQuerier.On("GetChunkRefsWithSizingInfo", tenant, from, through).Return(tc.refs, nil)

			gateway, err := NewIndexGateway(NewIndexGatewayArgs{
				Limits:       mockLimits{precomputeChunks: tc.precomputeChunks},
				Logger:       util_log.Logger,
				IndexQuerier: indexQuerier,
			})
			require.NoError(t, err)
			server := &mockGetShardsServer{ctx: user.InjectOrgID(context.Background(), tenant)}
			require.NoError(t, gateway.GetShards(&logproto.ShardsRequest{From: from, Through: through, Query: query, TargetBytesPerShard: 100 << 10, StreamSizing: true}, server))

			require.Len(t, server.sent, tc.responses)
			require.NotNil(t, server.sent[0].Sizing)
			require.Positive(t, server.sent[0].Statistics.Index.ShardsDuration)
			merged := &logproto.ShardsResponse{}
			for _, resp := range server.sent {
				require.Empty(t, resp.Shards)
				require.Empty(t, resp.ChunkGroups)
				merged.Merge(resp)
			}
			if tc.expected != nil {
				require.Equal(t, tc.expected, merged.Sizing)
			}
			require.Equal(t, tc.precomputeChunks, merged.Sizing.HasAllChunkRefs)
			require.Len(t, merged.Sizing.Streams, tc.streams)
			require.Len(t, merged.Sizing.Chunks, tc.chunks)
		})
	}
}

func TestPerIndex_GetShardsAtMidnightWithoutPrecompute(t *testing.T) {
	const tenant = "tenant"
	midnight := dayStart(20001)
	req := &logproto.ShardsRequest{
		From: midnight - 1000, Through: midnight, Query: `{app="test"}`, TargetBytesPerShard: 1000 << 10,
	}
	ref := func(fp uint64, from, through model.Time, kb uint32) logproto.ChunkRefWithSizingInfo {
		return logproto.ChunkRefWithSizingInfo{
			ChunkRef: logproto.ChunkRef{Fingerprint: fp, UserID: tenant, From: from, Through: through},
			KB:       kb,
			Entries:  uint32(fp),
		}
	}
	crossing := ref(2, midnight-100, midnight, 300)
	first := []logproto.ChunkRefWithSizingInfo{ref(1, midnight-200, midnight-100, 700), crossing}
	second := []logproto.ChunkRefWithSizingInfo{crossing, ref(3, midnight, midnight+100, 300)}

	// The crossing chunk contributes once to the first shard.
	want := &logproto.ShardsResponse{
		Shards: []logproto.Shard{
			{
				Bounds: logproto.FPBounds{Min: 0, Max: 2},
				Stats:  &logproto.IndexStatsResponse{Streams: 2, Chunks: 2, Entries: 3, Bytes: 1000 << 10},
			},
			{
				Bounds: logproto.FPBounds{Min: 3, Max: math.MaxUint64},
				Stats:  &logproto.IndexStatsResponse{Streams: 1, Chunks: 1, Entries: 3, Bytes: 300 << 10},
			},
		},
		Statistics: stats.Result{Index: stats.Index{TotalChunks: 3, PostFilterChunks: 3, TotalStreams: 3}},
	}

	ctx := user.InjectOrgID(t.Context(), tenant)
	f := newFanoutFixture(t, nil)
	responses := make(map[model.Time]*logproto.ShardsResponse)
	for _, part := range []struct {
		from, through model.Time
		refs          []logproto.ChunkRefWithSizingInfo
	}{
		{req.From, midnight - 1, first},
		{midnight, req.Through, second},
	} {
		limits := mockLimits{}
		source := &orderedIndexReader{cursor: &TestChunkCursor{Refs: part.refs}}
		store := stores.NewCompositeStore(limits)
		store.AddStore(0, nil, index.NewMonitoredReaderWriter(source, nil), nil, nil)
		gateway, err := NewIndexGateway(NewIndexGatewayArgs{
			Limits: limits, Logger: util_log.Logger, IndexQuerier: store, UseChunkCursors: true,
		})
		require.NoError(t, err)
		server := &mockGetShardsServer{ctx: ctx}
		partReq := *req
		partReq.From, partReq.Through, partReq.StreamSizing = part.from, part.through, true
		require.NoError(t, gateway.GetShards(&partReq, server))
		require.Len(t, server.sent, 1)
		require.True(t, source.cursor.Closed)
		require.Zero(t, source.legacyCalls)
		responses[part.from] = server.sent[0]
	}
	f.gateways.shards = func(part *logproto.ShardsRequest) *logproto.ShardsResponse {
		return responses[part.From]
	}
	got, err := f.client.GetShards(ctx, req)
	require.NoError(t, err)
	require.Positive(t, got.Statistics.Index.ShardsDuration)
	got.Statistics.Index.ShardsDuration = 0
	require.Equal(t, want, got)

	direct, err := planShardsFromCursors(ctx, req, false, []sharding.ChunkCursor{
		&TestChunkCursor{Refs: first}, &TestChunkCursor{Refs: second},
	})
	require.NoError(t, err)
	require.Equal(t, want, direct)
}

// When the index has no chunk sizing info the gateway can't compute shards itself, so it
// delegates to the index querier and forwards that response untouched.
func TestGetShardsWithoutChunkSizingInfo(t *testing.T) {
	const (
		tenant              = "fake"
		query               = `{service_name=~".+"}`
		targetBytesPerShard = 100 << 10
	)

	var (
		from    = model.Time(1000)
		through = model.Time(2000)
	)

	// The response the index querier computed on the gateway's behalf. Its contents are
	// arbitrary, all the test cares about is
	// that they come back unchanged.
	// It is built by a constructor so the querier's copy and the expected copy are
	// distinct objects.
	fallbackResponse := func() *logproto.ShardsResponse {
		return &logproto.ShardsResponse{
			Shards: []logproto.Shard{
				{
					Bounds: logproto.FPBounds{Min: 0, Max: math.MaxUint64},
					Stats:  &logproto.IndexStatsResponse{Streams: 1, Chunks: 2},
				},
			},
			ChunkGroups: []logproto.ChunkRefGroup{
				{Refs: []*logproto.ChunkRef{{Checksum: 1}}},
			},
			Statistics: stats.Result{
				Index: stats.Index{TotalChunks: 2, TotalStreams: 1},
			},
		}
	}

	indexQuerier := newIngesterQuerierMock()
	indexQuerier.On("HasChunkSizingInfo", from, through).Return(false)
	indexQuerier.On("GetShards", tenant, from, through, uint64(targetBytesPerShard)).Return(fallbackResponse(), nil)

	resp := sendShards(t, indexQuerier, tenant, false, &logproto.ShardsRequest{
		From:                from,
		Through:             through,
		Query:               query,
		TargetBytesPerShard: targetBytesPerShard,
	})

	require.Equal(t, fallbackResponse(), resp)

	// The gateway must delegate instead of resolving chunk refs itself.
	indexQuerier.AssertNotCalled(t, "GetChunkRefsWithSizingInfo", mock.Anything, mock.Anything, mock.Anything)
	indexQuerier.AssertExpectations(t)
}

// BenchmarkBuildShardsResponse benchmarks building the shards response for a tenant
// without TSDBPrecomputeChunks enabled, i.e. one where the per-shard chunk groups are
// not returned.
func BenchmarkBuildShardsResponse(b *testing.B) {
	req := &logproto.ShardsRequest{
		TargetBytesPerShard: 600 << 20,
	}

	for _, tc := range []struct {
		series, chunksPerSeries int
	}{
		{series: 10_000, chunksPerSeries: 100},
		{series: 100_000, chunksPerSeries: 10},
		{series: 1_000_000, chunksPerSeries: 1},
	} {
		refs := buildChunkRefs(tc.series, tc.chunksPerSeries)

		b.Run(fmt.Sprintf("series=%d/chunks_per_series=%d", tc.series, tc.chunksPerSeries), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := buildShardsResponse(req, refs, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func buildChunkRefs(series, chunksPerSeries int) []logproto.ChunkRefWithSizingInfo {
	refs := make([]logproto.ChunkRefWithSizingInfo, 0, series*chunksPerSeries)
	for i := range series {
		// leave gaps in the fingerprint space so shard bounds don't line up exactly
		fp := uint64(i) * 3
		for j := range chunksPerSeries {
			refs = append(refs, logproto.ChunkRefWithSizingInfo{
				ChunkRef: logproto.ChunkRef{
					Fingerprint: fp,
					UserID:      "fake",
					From:        model.Time(j * int(time.Hour/time.Millisecond)),
					Through:     model.Time((j + 1) * int(time.Hour/time.Millisecond)),
					Checksum:    uint32(i*chunksPerSeries + j),
				},
				KB:      uint32(1024 + (i+j)%1024),
				Entries: uint32(10_000 + (i+j)%1_000),
			})
		}
	}
	return refs
}

func TestGetShardsIndexErrorDoesNotSendPartialResponse(t *testing.T) {
	sentinel := errors.New("index read failed")
	q := newIngesterQuerierMock()
	q.On("HasChunkSizingInfo", model.Time(1), model.Time(2)).Return(true)
	q.On("GetChunkRefsWithSizingInfo", "fake", model.Time(1), model.Time(2)).Return(nil, sentinel).Once()
	gateway, err := NewIndexGateway(NewIndexGatewayArgs{
		Limits:       mockLimits{},
		Logger:       util_log.Logger,
		IndexQuerier: q,
	})
	require.NoError(t, err)
	server := &mockGetShardsServer{ctx: user.InjectOrgID(context.Background(), "fake")}
	err = gateway.GetShards(&logproto.ShardsRequest{From: 1, Through: 2, Query: `{app="test"}`}, server)
	require.ErrorIs(t, err, sentinel)
	require.Empty(t, server.sent)
	q.AssertExpectations(t)
}

// Expose the planners to external tests, which can import the TSDB package.
var (
	BuildShardsResponseForTest   = buildShardsResponse
	PlanShardsFromCursorsForTest = planShardsFromCursors
)

// TestChunkCursor provides an in-memory cursor for the planner and gateway tests.
type TestChunkCursor struct {
	Refs    []logproto.ChunkRefWithSizingInfo
	next    int
	Closed  bool
	ReadErr error
}

func (c *TestChunkCursor) Next() bool {
	if c.next == len(c.Refs) {
		return false
	}
	c.next++
	return true
}
func (c *TestChunkCursor) At() logproto.ChunkRefWithSizingInfo { return c.Refs[c.next-1] }
func (c *TestChunkCursor) Err() error                          { return c.ReadErr }
func (c *TestChunkCursor) Close() error {
	c.Closed = true
	return nil
}

type orderedIndexReader struct {
	index.ReaderWriter
	cursor      *TestChunkCursor
	openErr     error
	legacyRefs  []logproto.ChunkRefWithSizingInfo
	legacyCalls int
}

func (q *orderedIndexReader) HasChunkSizingInfo(_, _ model.Time) bool { return true }

func (q *orderedIndexReader) OpenChunkCursors(context.Context, string, model.Time, model.Time, ...*labels.Matcher) ([]sharding.ChunkCursor, error) {
	if q.openErr != nil {
		return nil, q.openErr
	}
	return []sharding.ChunkCursor{q.cursor}, nil
}

func (q *orderedIndexReader) GetChunkRefsWithSizingInfo(context.Context, string, model.Time, model.Time, chunk.Predicate) ([]logproto.ChunkRefWithSizingInfo, error) {
	q.legacyCalls++
	return q.legacyRefs, nil
}

func TestGatewayShardPlanning(t *testing.T) {
	req := &logproto.ShardsRequest{From: 1, Through: 100, Query: `{app="synthetic"} |= "test"`, TargetBytesPerShard: 10 << 20}
	predicate, err := ExtractShardRequestMatchersAndAST(req.Query)
	require.NoError(t, err)
	one := logproto.ChunkRefWithSizingInfo{ChunkRef: logproto.ChunkRef{UserID: "synthetic", Fingerprint: 1, From: 10, Through: 20}, KB: 1}
	two := logproto.ChunkRefWithSizingInfo{ChunkRef: logproto.ChunkRef{UserID: "synthetic", Fingerprint: 1, From: 30, Through: 40}, KB: 3}
	legacyRefs := []logproto.ChunkRefWithSizingInfo{one, two}
	readFailure := errors.New("index read failed")
	for _, tc := range []struct {
		name     string
		refs     []logproto.ChunkRefWithSizingInfo
		openErr  error
		writable bool
		readErr  error
		wantErr  error
	}{
		{name: "ordered", refs: legacyRefs},
		{name: "writable store", writable: true},
		{name: "open error", openErr: readFailure, wantErr: readFailure},
		{name: "read error", readErr: readFailure, wantErr: readFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cursor := &TestChunkCursor{Refs: tc.refs, ReadErr: tc.readErr}
			source := &orderedIndexReader{cursor: cursor, openErr: tc.openErr, legacyRefs: legacyRefs}
			limits := mockLimits{precomputeChunks: true}
			store := stores.NewCompositeStore(limits)
			store.AddStore(0, nil, index.NewMonitoredReaderWriter(source, nil), nil, nil)
			gateway, err := NewIndexGateway(NewIndexGatewayArgs{
				Limits:          limits,
				Logger:          util_log.Logger,
				IndexQuerier:    store,
				UseChunkCursors: !tc.writable,
			})
			require.NoError(t, err)

			resp, ordered, err := gateway.planShardsFromStore(t.Context(), "synthetic", req, predicate)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, resp)
			} else {
				require.NoError(t, err)
				require.Equal(t, !tc.writable, ordered)
				require.Equal(t, []logproto.ChunkRefGroup{{Refs: []*logproto.ChunkRef{&one.ChunkRef, &two.ChunkRef}}}, resp.ChunkGroups)
			}
			require.Equal(t, !tc.writable && tc.openErr == nil, cursor.Closed)
			if tc.writable {
				require.Equal(t, 1, source.legacyCalls, "writable stores cannot use the cursor path")
			} else {
				require.Zero(t, source.legacyCalls, "read only stores should use the cursor path")
			}
		})
	}
}
