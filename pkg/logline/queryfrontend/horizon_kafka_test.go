package queryfrontend

import (
	"flag"
	"strconv"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka"
)

func TestReadProgress(t *testing.T) {
	const (
		topic = "logs"
		group = "logline-index-builder"
	)
	at := func(hour int) time.Time {
		return time.Date(2026, 12, 3, hour, 0, 0, 0, time.UTC)
	}

	t.Run("empty log", func(t *testing.T) {
		client, _, cleanup := progressCluster(t, 1)
		defer cleanup()
		snap := readProgress(t.Context(), client, topic, group, at(12))
		require.NoError(t, snap.err)
		require.Len(t, snap.parts, 1)
		part := snap.parts[0]
		require.Equal(t, part.logStart, part.highWatermark)
		require.False(t, part.hasCommit)
		require.False(t, part.timestampOK)
	})

	t.Run("records and no commit", func(t *testing.T) {
		client, addr, cleanup := progressCluster(t, 1)
		defer cleanup()
		produceRecords(t, addr, topic, 0, at(8))
		snap := readProgress(t.Context(), client, topic, group, at(12))
		require.NoError(t, snap.err)
		require.Len(t, snap.parts, 1)
		part := snap.parts[0]
		require.False(t, part.hasCommit)
		require.Greater(t, part.highWatermark, part.logStart)
		require.False(t, part.timestampOK)
	})

	t.Run("behind uses the commit timestamp", func(t *testing.T) {
		client, addr, cleanup := progressCluster(t, 1)
		defer cleanup()
		produceRecords(t, addr, topic, 0, at(8), at(9), at(10))
		commitOffset(t, client, topic, group, 0, 2, at(9))
		snap := readProgress(t.Context(), client, topic, group, at(12))
		require.NoError(t, snap.err)
		part := snap.parts[0]
		require.True(t, part.hasCommit)
		require.Equal(t, int64(2), part.committed)
		require.Equal(t, int64(3), part.highWatermark)
		require.True(t, part.timestampOK)
		require.True(t, at(9).Equal(part.lastRecordTs), "got %s", part.lastRecordTs)
		// Committing creates the group. Reading it must not join.
		described, err := kadm.NewClient(client).DescribeGroups(t.Context(), group)
		require.NoError(t, err)
		require.Empty(t, described[group].Members)
	})

	t.Run("behind without a timestamp", func(t *testing.T) {
		client, addr, cleanup := progressCluster(t, 1)
		defer cleanup()
		produceRecords(t, addr, topic, 0, at(8), at(9))
		commitOffset(t, client, topic, group, 0, 1, time.Time{})
		snap := readProgress(t.Context(), client, topic, group, at(12))
		require.NoError(t, snap.err)
		part := snap.parts[0]
		require.True(t, part.hasCommit)
		require.Equal(t, int64(1), part.committed)
		require.False(t, part.timestampOK)
	})

	t.Run("member id metadata is not a timestamp", func(t *testing.T) {
		client, addr, cleanup := progressCluster(t, 1)
		defer cleanup()
		produceRecords(t, addr, topic, 0, at(8), at(9))
		commitRaw(t, client, topic, group, 0, 1, "builder-member")
		snap := readProgress(t.Context(), client, topic, group, at(12))
		require.NoError(t, snap.err)
		part := snap.parts[0]
		require.True(t, part.hasCommit)
		require.False(t, part.timestampOK)
	})

	t.Run("caught up keeps the commit timestamp", func(t *testing.T) {
		client, addr, cleanup := progressCluster(t, 1)
		defer cleanup()
		produceRecords(t, addr, topic, 0, at(8), at(9))
		commitOffset(t, client, topic, group, 0, 2, at(9))
		snap := readProgress(t.Context(), client, topic, group, at(12))
		require.NoError(t, snap.err)
		part := snap.parts[0]
		require.True(t, part.hasCommit)
		require.Equal(t, part.highWatermark, part.committed)
		require.True(t, part.timestampOK)
		require.True(t, at(9).Equal(part.lastRecordTs), "got %s", part.lastRecordTs)
	})

	t.Run("one partition behind", func(t *testing.T) {
		client, addr, cleanup := progressCluster(t, 2)
		defer cleanup()
		produceRecords(t, addr, topic, 0, at(8))
		produceRecords(t, addr, topic, 1, at(6), at(7))
		commitOffset(t, client, topic, group, 0, 1, at(8))
		commitOffset(t, client, topic, group, 1, 1, at(6))
		snap := readProgress(t.Context(), client, topic, group, at(12))
		require.NoError(t, snap.err)
		require.Len(t, snap.parts, 2)

		caughtUp := snap.parts[0]
		require.Equal(t, int32(0), caughtUp.partition)
		require.Equal(t, caughtUp.highWatermark, caughtUp.committed)
		require.True(t, at(8).Equal(caughtUp.lastRecordTs), "got %s", caughtUp.lastRecordTs)

		behind := snap.parts[1]
		require.Equal(t, int32(1), behind.partition)
		require.Equal(t, int64(1), behind.committed)
		require.True(t, behind.timestampOK)
		require.True(t, at(6).Equal(behind.lastRecordTs), "got %s", behind.lastRecordTs)
	})
}

func TestNewHorizonKafkaClientLeavesCallerConfig(t *testing.T) {
	var cfg kafka.Config
	cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
	cfg.ReaderConfig.Address = "127.0.0.1:1"
	cfg.AutoCreateTopicEnabled = true

	client, err := newHorizonKafkaClient(cfg, log.NewNopLogger(), prometheus.NewPedanticRegistry())
	require.NoError(t, err)
	client.Close()
	require.True(t, cfg.AutoCreateTopicEnabled)
}

func progressCluster(t *testing.T, partitions int32) (*kgo.Client, string, func()) {
	t.Helper()
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(partitions, "logs"))
	require.NoError(t, err)
	addr := cluster.ListenAddrs()[0]
	var cfg kafka.Config
	cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
	cfg.ReaderConfig.Address = addr
	cfg.ReaderConfig.ClientID = "logline-query-frontend"
	client, err := newHorizonKafkaClient(cfg, log.NewNopLogger(), prometheus.NewPedanticRegistry())
	require.NoError(t, err)
	return client, addr, func() {
		client.Close()
		cluster.Close()
	}
}

func produceRecords(t *testing.T, addr, topic string, partition int32, times ...time.Time) {
	t.Helper()
	producer, err := kgo.NewClient(
		kgo.SeedBrokers(addr),
		kgo.RecordPartitioner(kgo.ManualPartitioner()),
	)
	require.NoError(t, err)
	defer producer.Close()
	records := make([]*kgo.Record, len(times))
	for i, ts := range times {
		records[i] = &kgo.Record{Topic: topic, Partition: partition, Timestamp: ts, Value: []byte("x")}
	}
	require.NoError(t, producer.ProduceSync(t.Context(), records...).FirstErr())
}

func commitOffset(t *testing.T, client *kgo.Client, topic, group string, partition int32, offset int64, recordTime time.Time) {
	t.Helper()
	metadata := ""
	if !recordTime.IsZero() {
		metadata = strconv.FormatInt(recordTime.UnixNano(), 10)
	}
	commitRaw(t, client, topic, group, partition, offset, metadata)
}

func commitRaw(t *testing.T, client *kgo.Client, topic, group string, partition int32, offset int64, metadata string) {
	t.Helper()
	offsets := kadm.Offsets{}
	offsets.Add(kadm.Offset{
		Topic: topic, Partition: partition, At: offset, LeaderEpoch: -1, Metadata: metadata,
	})
	committed, err := kadm.NewClient(client).CommitOffsets(t.Context(), group, offsets)
	require.NoError(t, err)
	require.NoError(t, committed.Error())
}
