package ingester

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/distributor/writefailures"
	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/logproto"
	loki_runtime "github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/validation"
)

const (
	replicaTestTenant = "tenant"
	// ingestersConsumerGroup is the consumer group of the ingesters in the
	// Kafka config the replica is given.
	ingestersConsumerGroup = "ingester-partition-zone-a"
)

func readReplicaTestConfig(t *testing.T) ReadReplicaConfig {
	t.Helper()
	var cfg ReadReplicaConfig
	flagext.DefaultValues(&cfg)
	cfg.InstanceID = "read-replica-zone-c-0"
	cfg.Directory = t.TempDir()
	// Tests sweep by hand, and sweeps move the closed chunks to files
	// themselves, unless a test starts the spill workers.
	cfg.SweepInterval = time.Hour
	cfg.ConcurrentSpills = 0
	require.NoError(t, cfg.Validate())
	return cfg
}

// newTestReadReplica returns a read replica of partition 0 of the cluster
// kafkaCfg points to, which it doesn't start. opts change the ingesters'
// config it's given.
func newTestReadReplica(t *testing.T, cfg ReadReplicaConfig, kafkaCfg kafka.Config, opts ...func(*Config)) *ReadReplica {
	t.Helper()
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	ingesterCfg := *defaultConfig()
	ingesterCfg.MaxChunkIdle = testIdle
	ingesterCfg.MaxChunkAge = testMaxAge
	for _, opt := range opts {
		opt(&ingesterCfg)
	}
	kafkaCfg.ConsumerGroup = ingestersConsumerGroup

	r, err := NewReadReplica(cfg, ingesterCfg, kafkaCfg, defaultPeriodConfigs, limits, loki_runtime.DefaultTenantConfigs(), writefailures.Cfg{}, constants.Loki, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	return r
}

// produce writes the entries of a stream of the test tenant as a record of
// partition 0 with timestamp ts. It doesn't use the writer client, which times
// records out from their timestamp.
func produce(t *testing.T, kafkaCfg kafka.Config, ts time.Time, lbs string, entries ...logproto.Entry) {
	t.Helper()
	producer, err := kgo.NewClient(
		kgo.SeedBrokers(kafkaCfg.WriterConfig.Address),
		kgo.DefaultProduceTopic(kafkaCfg.Topic),
		kgo.RecordPartitioner(kgo.ManualPartitioner()),
	)
	require.NoError(t, err)
	defer producer.Close()
	records, err := kafka.Encode(0, replicaTestTenant, logproto.Stream{Labels: lbs, Entries: entries}, 10<<20)
	require.NoError(t, err)
	for _, r := range records {
		r.Timestamp = ts
	}
	require.NoError(t, producer.ProduceSync(context.Background(), records...).FirstErr())
}

func startReadReplica(t *testing.T, r *ReadReplica) {
	t.Helper()
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), r))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r)) })
}

// queryLines returns the lines the replica serves for selector, oldest first.
func queryLines(t *testing.T, r *ReadReplica, selector string) []string {
	t.Helper()
	server := &mockQuerierServer{ctx: user.InjectOrgID(context.Background(), replicaTestTenant)}
	require.NoError(t, r.Query(&logproto.QueryRequest{
		Selector:  selector,
		Start:     time.Unix(0, 0),
		End:       time.Now().Add(time.Hour),
		Direction: logproto.FORWARD,
		Limit:     1000,
	}, server))
	var lines []string
	for _, resp := range server.resps {
		for _, s := range resp.Streams {
			for _, e := range s.Entries {
				lines = append(lines, e.Line)
			}
		}
	}
	return lines
}

func TestReadReplica_ServesWhatItConsumes(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	now := time.Now()
	cfg := readReplicaTestConfig(t)

	// A record from before the retain period and its margin isn't consumed.
	produce(t, kafkaCfg, now.Add(-cfg.RetainPeriod-readReplicaStartMargin-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-4 * time.Hour), Line: "too old"})
	produce(t, kafkaCfg, now.Add(-time.Hour), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Hour), Line: "an hour ago"})
	produce(t, kafkaCfg, now.Add(-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "a minute ago"})
	produce(t, kafkaCfg, now.Add(-time.Minute), `{app="b"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "another stream"})

	r := newTestReadReplica(t, cfg, kafkaCfg)
	startReadReplica(t, r)

	require.Eventually(t, func() bool {
		return len(queryLines(t, r, `{app=~"a|b"}`)) == 3
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{"an hour ago", "a minute ago"}, queryLines(t, r, `{app="a"}`))

	ctx := user.InjectOrgID(context.Background(), replicaTestTenant)
	t.Run("labels", func(t *testing.T) {
		start, end := now.Add(-2*time.Hour), now.Add(time.Hour)
		resp, err := r.Label(ctx, &logproto.LabelRequest{Name: "app", Values: true, Start: &start, End: &end})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"a", "b"}, resp.Values)
	})
	t.Run("series", func(t *testing.T) {
		resp, err := r.Series(ctx, &logproto.SeriesRequest{Start: now.Add(-2 * time.Hour), End: now.Add(time.Hour), Groups: []string{`{app="b"}`}})
		require.NoError(t, err)
		require.Len(t, resp.Series, 1)
	})
	t.Run("no chunk IDs, and no error", func(t *testing.T) {
		resp, err := r.GetChunkIDs(ctx, &logproto.GetChunkIDsRequest{Matchers: `{app="a"}`})
		require.NoError(t, err)
		require.Empty(t, resp.ChunkIDs)
	})
	t.Run("tailers count", func(t *testing.T) {
		resp, err := r.TailersCount(ctx, &logproto.TailersCountRequest{})
		require.NoError(t, err)
		require.Zero(t, resp.Count)
	})
	t.Run("stream rates", func(t *testing.T) {
		_, err := r.GetStreamRates(ctx, &logproto.StreamRatesRequest{})
		require.NoError(t, err)
	})
}

// The replica commits to its own consumer group, never to the ingesters' one,
// and doesn't resume from its commits.
func TestReadReplica_OwnConsumerGroup(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	now := time.Now()
	cfg := readReplicaTestConfig(t)
	cfg.ConsumerGroup = "read-replica-zone-c"
	// Offset 0 is before the retain period, so the replica starts at offset 1.
	produce(t, kafkaCfg, now.Add(-cfg.RetainPeriod-readReplicaStartMargin-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-4 * time.Hour), Line: "too old"})
	produce(t, kafkaCfg, now.Add(-time.Hour), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Hour), Line: "an hour ago"})
	produce(t, kafkaCfg, now.Add(-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "a minute ago"})

	kafkaClient, err := client.NewReaderClient("test", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	t.Cleanup(kafkaClient.Close)
	adm := kadm.NewClient(kafkaClient)
	committed := func(group string) (int64, bool) {
		fetched, err := adm.FetchOffsets(context.Background(), group)
		if errors.Is(err, kerr.GroupIDNotFound) {
			return 0, false
		}
		require.NoError(t, err)
		o, ok := fetched.Lookup(kafkaCfg.Topic, 0)
		return o.At, ok
	}
	// The group is past the end, which the replica ignores.
	toCommit := kadm.Offsets{}
	toCommit.AddOffset(kafkaCfg.Topic, 0, 5, -1)
	_, err = adm.CommitOffsets(context.Background(), cfg.ConsumerGroup, toCommit)
	require.NoError(t, err)

	r := newTestReadReplica(t, cfg, kafkaCfg)
	startReadReplica(t, r)
	require.Eventually(t, func() bool {
		return len(queryLines(t, r, `{app="a"}`)) == 2
	}, 10*time.Second, 50*time.Millisecond, "the replica consumes the retain period again")

	require.Eventually(t, func() bool {
		offset, ok := committed(cfg.ConsumerGroup)
		return ok && offset == 2
	}, 10*time.Second, 50*time.Millisecond, "the replica commits what it consumed to its own group")
	_, ok := committed(ingestersConsumerGroup)
	require.False(t, ok, "the ingesters' consumer group is untouched")
}

// A sweep evicts what's past the retain period, and removes the streams it
// empties.
func TestReadReplica_Sweep(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	now := time.Now()
	produce(t, kafkaCfg, now.Add(-3*time.Hour), `{app="old"}`, logproto.Entry{Timestamp: now.Add(-3 * time.Hour), Line: "old"})
	produce(t, kafkaCfg, now.Add(-time.Minute), `{app="new"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "new"})

	r := newTestReadReplica(t, readReplicaTestConfig(t), kafkaCfg)
	startReadReplica(t, r)
	require.Eventually(t, func() bool {
		return len(queryLines(t, r, `{app=~".+"}`)) == 2
	}, 10*time.Second, 50*time.Millisecond)

	// The old chunk is idle, and counts as cut an idle period after its record.
	r.sweep(now)
	require.ElementsMatch(t, []string{"old", "new"}, queryLines(t, r, `{app=~".+"}`))

	r.sweep(now.Add(2*time.Hour + time.Minute))
	require.Equal(t, []string{"new"}, queryLines(t, r, `{app=~".+"}`))
	inst, ok := r.getInstance(replicaTestTenant)
	require.True(t, ok)
	require.Equal(t, 1, inst.streams.Len(), "the emptied stream is removed")
}
