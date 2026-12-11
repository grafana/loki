package distributor

import (
	"flag"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"

	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/ingester"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/util/constants"
	loki_flagext "github.com/grafana/loki/v3/pkg/util/flagext"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
	"github.com/grafana/loki/v3/pkg/validation"
)

const streamSharderTestTenant = "tenant"

// newTestShardingDistributor returns a Distributor with what sharding needs: rateStore, a
// shard tracker, and one-hour time shards. Every policy of every tenant shards with shardCfg.
func newTestShardingDistributor(t testing.TB, rateStore RateStore, shardCfg shardstreams.Config) *Distributor {
	t.Helper()
	limits := &validation.Limits{}
	flagext.DefaultValues(limits)
	limits.ShardStreams = shardCfg
	overrides, err := validation.NewOverrides(*limits, nil)
	require.NoError(t, err)
	validator, err := NewValidator(overrides, nil)
	require.NoError(t, err)
	return &Distributor{
		validator:        validator,
		rateStore:        rateStore,
		shardTracker:     NewShardTracker(),
		byteShardTracker: NewByteShardTracker(nil),
		logger:           log.NewNopLogger(),
		m:                newMetrics(prometheus.NewPedanticRegistry()),
		ingesterCfg:      ingester.Config{MaxChunkAge: 2 * time.Hour},
	}
}

// shardTestStream shards stream, pushed by streamSharderTestTenant under "policy", with shardStreams.
func shardTestStream(d *Distributor, now time.Time, stream logproto.InternalStreamAdapter, lbls labels.Labels, pushSize int) []KeyedStream {
	return d.shardStreams(streamSharderTestTenant, now, []acceptedStream{{
		stream: stream,
		lbs:    lbls,
		policy: "policy",
		stats:  streamStats{expandedSize: pushSize},
	}})
}

func newTestShardedStream(lbls labels.Labels, timestamps ...time.Time) logproto.InternalStreamAdapter {
	entries := make([]logproto.Entry, 0, len(timestamps))
	for _, ts := range timestamps {
		entries = append(entries, logproto.Entry{Timestamp: ts, Line: "line"})
	}
	return *logproto.FromStream(logproto.Stream{Labels: lbls.String(), Hash: labels.StableHash(lbls), Entries: entries})
}

func streamLabels(t *testing.T, streams []KeyedStream) []string {
	t.Helper()
	got := make([]string, 0, len(streams))
	for _, s := range streams {
		got = append(got, s.Stream.Labels)
	}
	return got
}

func TestStreamSharder_ShardByRate(t *testing.T) {
	now := time.Now()
	lbls := labels.FromStrings("app", "a")
	rateShards := make([]string, 0, 4)
	for _, shard := range []string{"0", "1", "2", "3"} {
		rateShards = append(rateShards, labels.FromStrings("app", "a", constants.StreamShardLabel, shard).String())
	}
	sharding := shardstreams.Config{Enabled: true, DesiredRate: loki_flagext.ByteSize(100)}

	// With a push rate of 1 and no recorded rate, a 400 byte push at a desired rate of 100 bytes
	// asks for 4 shards, one per entry.
	tests := []struct {
		name        string
		pushRate    float64
		cfg         shardstreams.Config
		wantStreams []string
	}{
		{
			name:        "sharding disabled leaves the stream whole",
			pushRate:    1,
			cfg:         shardstreams.Config{DesiredRate: loki_flagext.ByteSize(100)},
			wantStreams: []string{lbls.String()},
		},
		{
			name:        "a first push is not sharded",
			pushRate:    0,
			cfg:         sharding,
			wantStreams: []string{lbls.String()},
		},
		{
			name:        "a stream over its desired rate is sharded",
			pushRate:    1,
			cfg:         sharding,
			wantStreams: rateShards,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestShardingDistributor(t, &fakeRateStore{pushRate: tc.pushRate}, tc.cfg)
			stream := newTestShardedStream(lbls, now, now, now, now)

			streams := shardTestStream(d, now, stream, lbls, 400)

			require.ElementsMatch(t, tc.wantStreams, streamLabels(t, streams))
			for _, ks := range streams {
				require.Equal(t, "policy", ks.Policy)
				require.Equal(t, stream.Hash, ks.HashKeyNoShard)
			}

			// Sharding into more than one stream advances the stream's shard rotation.
			wantLastShard := 0
			if len(streams) > 1 {
				wantLastShard = len(streams)
			}
			require.Equal(t, wantLastShard, shardCounter(d.shardTracker, streamSharderTestTenant, stream.Hash))
		})
	}
}

func TestStreamSharder_TimeSharding(t *testing.T) {
	now := time.Now()
	lbls := labels.FromStrings("app", "a")
	// Time shards are one hour wide, so these entries fall into two of them.
	old := now.Add(-5 * time.Hour).Truncate(time.Hour)
	timeShardingCfg := shardstreams.Config{
		Enabled:                  true,
		TimeShardingEnabled:      true,
		TimeShardingIgnoreRecent: 40 * time.Minute,
		DesiredRate:              loki_flagext.ByteSize(100),
	}

	t.Run("old entries are time-sharded", func(t *testing.T) {
		d := newTestShardingDistributor(t, &fakeRateStore{}, timeShardingCfg)
		streams := shardTestStream(d, now, newTestShardedStream(lbls, old, old.Add(90*time.Minute)), lbls, 8)

		require.Len(t, streams, 2)
		for _, ks := range streams {
			shardLbls, err := syntax.ParseLabels(ks.Stream.Labels)
			require.NoError(t, err)
			require.True(t, shardLbls.Has(constants.TimeShardLabel), ks.Stream.Labels)
		}
	})

	t.Run("backfill streams are not time-sharded", func(t *testing.T) {
		backfill := labels.FromStrings("app", "a", constants.BackfillLabel, "true")
		d := newTestShardingDistributor(t, &fakeRateStore{}, timeShardingCfg)
		streams := shardTestStream(d, now, newTestShardedStream(backfill, old, old.Add(90*time.Minute)), backfill, 8)

		require.Equal(t, []string{backfill.String()}, streamLabels(t, streams))
	})

	t.Run("recent entries are sorted in place but not time-sharded", func(t *testing.T) {
		d := newTestShardingDistributor(t, &fakeRateStore{}, timeShardingCfg)
		stream := newTestShardedStream(lbls, now, now.Add(-time.Second))
		streams := shardTestStream(d, now, stream, lbls, 8)

		require.Equal(t, []string{lbls.String()}, streamLabels(t, streams))
		var got []time.Time
		stream.EachGroup(func(_, _ []logproto.LabelAdapter, entries []logproto.Entry) {
			for _, e := range entries {
				got = append(got, e.Timestamp)
			}
		})
		require.Equal(t, []time.Time{now.Add(-time.Second), now}, got)
	})
}

func TestStreamSharder_Packing(t *testing.T) {
	grouped := buildGroupedStream(2, 2, 5)
	require.Equal(t, 736, expandedShardSize(grouped))
	entries := make([]logproto.Entry, 200)
	for i := range entries {
		entries[i] = buildEntry(strings.Repeat("x", 100))
	}
	infrequent := *logproto.FromStream(logproto.Stream{Labels: shardLabels.String(), Entries: entries})

	cases := []struct {
		name                                          string
		enabled                                       bool
		input                                         logproto.InternalStreamAdapter
		target                                        int
		pushRate                                      float64
		streamRate                                    int64
		recommendedShards, wantShards, wantShardBytes int
	}{
		{
			name:  "packing disabled",
			input: grouped, target: 300, pushRate: 1, streamRate: 1200,
			recommendedShards: 4, wantShards: 4,
		},
		{
			name: "pack into fewer shards", enabled: true,
			input: grouped, target: 300, pushRate: 1, streamRate: 1200,
			recommendedShards: 4, wantShards: 3,
		},
		{
			name: "pack into one shard", enabled: true,
			input: grouped, target: 1000, pushRate: 1, streamRate: 4000,
			recommendedShards: 4, wantShards: 1,
		},
		{
			// The rate estimate permits two shards; each must take 10KB of the 20KB push.
			name: "infrequent push respects recommended shard count", enabled: true,
			input: infrequent, target: 1000, pushRate: 0.1,
			recommendedShards: 2, wantShards: 2, wantShardBytes: 10000,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := shardstreams.Config{Enabled: true, DesiredRate: loki_flagext.ByteSize(tc.target), MaxShardCount: 4}
			d := newTestShardingDistributor(t, &fakeRateStore{rate: tc.streamRate, pushRate: tc.pushRate}, cfg)
			d.cfg.PackStreams = tc.enabled
			sharded := shardTestStream(d, time.Now(), tc.input, shardLabels, expandedShardSize(tc.input))
			require.Len(t, sharded, tc.wantShards)
			require.Equal(t, tc.wantShards, shardCounter(d.shardTracker, streamSharderTestTenant, tc.input.Hash))
			var streams []logproto.InternalStreamAdapter
			for _, ks := range sharded {
				require.Equal(t, "policy", ks.Policy)
				require.Equal(t, tc.input.Hash, ks.HashKeyNoShard)
				require.Equal(t, lokiring.TokenFor(streamSharderTestTenant, ks.Stream.Labels), ks.HashKey)
				lbls, err := syntax.ParseLabels(ks.Stream.Labels)
				require.NoError(t, err)
				require.Equal(t, labels.StableHash(lbls), ks.Stream.Hash)
				number, err := strconv.Atoi(lbls.Get(constants.StreamShardLabel))
				require.NoError(t, err)
				require.GreaterOrEqual(t, number, 0)
				require.Less(t, number, tc.recommendedShards)
				if tc.wantShardBytes > 0 {
					require.Equal(t, tc.wantShardBytes, expandedShardSize(ks.Stream))
				}
				streams = append(streams, ks.Stream)
			}
			requireShardsCarryTheStream(t, tc.input, streams)
		})
	}
}

func TestStreamSharder_PackingAfterTimeSharding(t *testing.T) {
	now := time.Now()
	cfg := shardstreams.Config{Enabled: true, TimeShardingEnabled: true, TimeShardingIgnoreRecent: 40 * time.Minute, DesiredRate: 4000}
	d := newTestShardingDistributor(t, &fakeRateStore{pushRate: 1}, cfg)
	d.cfg.PackStreams = true
	input := newTestShardedStream(shardLabels)
	for _, ts := range []time.Time{now.Add(-3 * time.Hour), now} {
		for range 6 {
			input.ResourceLogs[0].ScopeLogs[0].Entries = append(input.ResourceLogs[0].ScopeLogs[0].Entries, logproto.Entry{Timestamp: ts, Line: strings.Repeat("x", 1000)})
		}
	}
	streams := shardTestStream(d, now, input, shardLabels, 12000)
	// Each time bucket has 6000 bytes and uses two rate shards, independent of the full push size.
	require.Len(t, streams, 4)
	byTime := map[string]int{}
	for _, ks := range streams {
		lbls, err := syntax.ParseLabels(ks.Stream.Labels)
		require.NoError(t, err)
		byTime[lbls.Get(constants.TimeShardLabel)] += ks.Stream.EntryCount()
		require.Contains(t, []int{2, 4}, ks.Stream.EntryCount())
		require.Equal(t, ks.Stream.EntryCount()*1000, expandedShardSize(ks.Stream))
	}
	require.Len(t, byTime, 2)
	for _, count := range byTime {
		require.Equal(t, 6, count)
	}
}

func TestConfig_PackStreams(t *testing.T) {
	var cfg Config
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlags(fs)
	require.False(t, cfg.PackStreams)
	require.NoError(t, fs.Parse([]string{"-distributor.pack-streams"}))
	require.True(t, cfg.PackStreams)
	require.NoError(t, cfg.Validate())

	cfg.PackStreams = false
	decoder := yaml.NewDecoder(strings.NewReader("pack_streams: true"))
	decoder.KnownFields(true)
	require.NoError(t, decoder.Decode(&cfg))
	require.True(t, cfg.PackStreams)

	var shardCfg shardstreams.Config
	decoder = yaml.NewDecoder(strings.NewReader("pack_streams: true"))
	decoder.KnownFields(true)
	require.ErrorContains(t, decoder.Decode(&shardCfg), "field pack_streams not found")
}

func TestStreamSharder_PackingRotation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		entries     int
		target      loki_flagext.ByteSize
		wantEntries []int
	}{
		{name: "zero target with fewer entries than shards", entries: 2, wantEntries: []int{1, 1}},
		{name: "zero target uses all recommended shards", entries: 20, wantEntries: []int{5, 5, 5, 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestShardingDistributor(t, &fakeRateStore{pushRate: 1}, shardstreams.Config{})
			d.cfg.PackStreams = true
			input := buildGroupedStream(1, 1, tc.entries)
			// Packed pushes sharing this stripe have already advanced the counter.
			d.shardTracker.Reserve(streamSharderTestTenant, input.Hash+defaultStripeSize, 10, 7, true)

			// Without a desired rate there is nothing to pack to, so the zero-target streams are
			// dealt out as if packing were off.
			cfg := shardstreams.Config{DesiredRate: tc.target}
			streams := d.divideEntriesBetweenShards(streamSharderTestTenant, shardLabels, 4, cfg, input, "policy", expandedShardSize(input))
			require.Len(t, streams, len(tc.wantEntries))
			var outputs []logproto.InternalStreamAdapter
			for i, stream := range streams {
				require.Equal(t, tc.wantEntries[i], stream.Stream.EntryCount())
				lbls, err := syntax.ParseLabels(stream.Stream.Labels)
				require.NoError(t, err)
				require.Equal(t, strconv.Itoa((7+i)%4), lbls.Get(constants.StreamShardLabel))
				outputs = append(outputs, stream.Stream)
			}
			requireShardsCarryTheStream(t, input, outputs)
			require.Equal(t, 7+len(tc.wantEntries), shardCounter(d.shardTracker, streamSharderTestTenant, input.Hash))
		})
	}
}

// A stream divideEntriesBetweenShards cannot divide is returned whole rather than dropped, and its
// shard rotation does not advance.
func TestStreamSharder_DivideKeepsStreamsItCannotDivide(t *testing.T) {
	for _, tc := range []struct {
		name        string
		entries     int
		totalShards int
		packed      bool
		target      loki_flagext.ByteSize
	}{
		{name: "empty stream", totalShards: 4},
		{name: "empty packed stream", totalShards: 4, packed: true, target: 100},
		{name: "zero total shards", entries: 3, totalShards: 0},
		{name: "negative total shards", entries: 3, totalShards: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestShardingDistributor(t, &fakeRateStore{pushRate: 1}, shardstreams.Config{})
			d.cfg.PackStreams = tc.packed
			input := buildGroupedStream(1, 1, tc.entries)

			cfg := shardstreams.Config{DesiredRate: tc.target}
			streams := d.divideEntriesBetweenShards(streamSharderTestTenant, shardLabels, tc.totalShards, cfg, input, "policy", expandedShardSize(input))

			require.Equal(t, []KeyedStream{{
				HashKey:        lokiring.TokenFor(streamSharderTestTenant, input.Labels),
				HashKeyNoShard: input.Hash,
				Stream:         input,
				Policy:         "policy",
			}}, streams)
			require.Zero(t, shardCounter(d.shardTracker, streamSharderTestTenant, input.Hash))
		})
	}
}

func TestStreamSharder_ConcurrentReservations(t *testing.T) {
	const pushes, entries = 100, 3
	for _, packed := range []bool{false, true} {
		t.Run(fmt.Sprintf("packed=%t", packed), func(t *testing.T) {
			d := newTestShardingDistributor(t, &fakeRateStore{pushRate: 1}, shardstreams.Config{})
			d.cfg.PackStreams = packed
			d.shardTracker.seed = 1
			stream := *logproto.FromStream(logproto.Stream{
				Labels: shardLabels.String(), Hash: labels.StableHash(shardLabels),
				Entries: []logproto.Entry{buildEntry("a"), buildEntry("b"), buildEntry("c")},
			})
			cfg := shardstreams.Config{DesiredRate: 1}
			outputs := make(chan []KeyedStream, pushes)
			var wg sync.WaitGroup
			for range pushes {
				wg.Go(func() {
					outputs <- d.divideEntriesBetweenShards(streamSharderTestTenant, shardLabels, pushes*entries, cfg, stream, "", entries)
				})
			}
			wg.Wait()
			close(outputs)
			seen := make(map[string]bool)
			for out := range outputs {
				require.Len(t, out, entries)
				for _, shard := range out {
					require.Equal(t, 1, shard.Stream.EntryCount())
					require.False(t, seen[shard.Stream.Labels], "concurrent reservations reused %s", shard.Stream.Labels)
					seen[shard.Stream.Labels] = true
				}
			}
			require.Len(t, seen, pushes*entries)
			require.Equal(t, pushes*entries, shardCounter(d.shardTracker, streamSharderTestTenant, stream.Hash))
		})
	}
}
