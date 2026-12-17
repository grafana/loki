package chunkbuilder

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/kafkav2"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	chunkclient "github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/testutils"
	"github.com/grafana/loki/v3/pkg/storage/config"

	"github.com/grafana/loki/pkg/push"
)

const testTopic = "replay"

func TestNew(t *testing.T) {
	schemaCfg := testSchemaConfig("2020-10-24:v13")
	clients, indexClients, _ := newInMemoryClients(schemaCfg)
	// newTest returns the chunk-builder of partition 0 with cfg, schemaCfg and
	// the clients.
	newTest := func(kafkaCfg kafka.Config, cfg Config, schemaCfg config.SchemaConfig, clients map[config.DayTime]chunkclient.Client, indexClients map[config.DayTime]chunkclient.ObjectClient) error {
		_, err := New(kafkaCfg, cfg, schemaCfg, clients, indexClients, newFakePartitionRing(nil), prometheus.NewRegistry(), log.NewNopLogger())
		return err
	}

	t.Run("returns an error when the config is not valid", func(t *testing.T) {
		cfg := testConfig(t, 0)
		cfg.Topic = ""

		err := newTest(kafka.Config{}, cfg, schemaCfg, clients, indexClients)
		require.EqualError(t, err, "invalid chunk-builder config: the topic is required")
	})

	t.Run("returns an error when the kafka config is not valid", func(t *testing.T) {
		err := newTest(kafka.Config{}, testConfig(t, 0), schemaCfg, clients, indexClients)
		require.ErrorIs(t, err, kafka.ErrMissingKafkaAddress)
	})

	twoPeriods := testSchemaConfig("2020-10-24:v13", "2024-01-01:v14")
	twoPeriodClients, twoPeriodIndexClients, _ := newInMemoryClients(twoPeriods)

	t.Run("returns an error when a schema period has no chunk client", func(t *testing.T) {
		err := newTest(testKafkaConfig(t, 1), testConfig(t, 0), twoPeriods, clients, twoPeriodIndexClients)
		require.EqualError(t, err, "no chunk client for the schema period from 2024-01-01")
	})

	t.Run("returns an error when a schema period has no index object client", func(t *testing.T) {
		err := newTest(testKafkaConfig(t, 1), testConfig(t, 0), twoPeriods, twoPeriodClients, indexClients)
		require.EqualError(t, err, "no index object client for the schema period from 2024-01-01")
	})

	t.Run("names the shipped files with the partition and a run of its own", func(t *testing.T) {
		nodeName := func() string {
			s, err := New(testKafkaConfig(t, 1), testConfig(t, 0), schemaCfg, clients, indexClients, newFakePartitionRing(nil), prometheus.NewRegistry(), log.NewNopLogger())
			require.NoError(t, err)
			return s.indexer.shipper.nodeName
		}
		first, second := nodeName(), nodeName()
		require.Regexp(t, `^chunk-builder-0-[0-9A-HJKMNP-TV-Z]{26}$`, first)
		require.NotEqual(t, first, second, "two processes never ship files under the same name")
	})
}

func TestConsumerWorkers(t *testing.T) {
	require.Equal(t, 8, consumerWorkers(8))
	require.Equal(t, runtime.GOMAXPROCS(0), consumerWorkers(0), "0 means the number of CPUs, as the flag intends")
	require.Equal(t, runtime.GOMAXPROCS(0), consumerWorkers(-1))
}

func TestService_RunsBesideAPartitionIngester(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 1)
	reg := prometheus.NewRegistry()
	// A partition ingester in the same process registers the metrics of its
	// reader first.
	partition.NewReaderMetrics(reg)

	// So do its partition ring lifecycler and watcher, under another ring
	// name.
	_, err := ring.NewPartitionInstanceLifecycler(
		ring.PartitionInstanceLifecyclerConfig{PartitionID: 0, InstanceID: "ingester-0"},
		"ingester-partitions", "ingester-partitions-key", newTestKV(t), log.NewNopLogger(),
		prometheus.WrapRegistererWithPrefix("loki_", reg),
	)
	require.NoError(t, err)
	ring.NewPartitionRingWatcher("ingester-partitions", "ingester-partitions-key", newTestKV(t), log.NewNopLogger(), prometheus.WrapRegistererWithPrefix("loki_", reg))

	s, err := newTestKafkaService(kafkaCfg, testConfig(t, 0), reg)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))
}

func TestService_ConsumesAndDecodesRecords(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 2)
	// The chunk-builder consumes its own topic, not the topic of the ingesters.
	kafkaCfg.Topic = "ingest"
	kafkaCfg.MaxConsumerWorkers = 4
	producer := newTestProducer(t, kafkaCfg)

	// The chunk-builder consumes partition 1, so it must skip the record in
	// partition 0.
	other := flatRecord(t, 0, "tenant-a", `{app="other"}`, base, "skipped")
	flat := flatRecord(t, 1, "tenant-a", `{app="flat"}`, base, "a flat line")
	nested := nestedRecord(t, 1, "tenant-b", `{app="nested"}`, base, "a nested line")
	garbage := &kgo.Record{Topic: testTopic, Partition: 1, Key: []byte("tenant-a"), Value: []byte("invalid data")}
	noTenant := flatRecord(t, 1, "", `{app="flat"}`, base, "a line without a tenant")
	produce(t, producer, other, flat, nested, garbage, noTenant)

	s, err := newTestKafkaService(kafkaCfg, testConfig(t, 1), prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	t.Cleanup(func() {
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))
	})

	m := s.builder.metrics
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.records) == 4 && testutil.ToFloat64(m.lastOffset) == float64(noTenant.Offset)
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, float64(2), testutil.ToFloat64(m.decodeFailures), "the invalid record and the record without a tenant fail to decode")
	require.Equal(t, float64(len(flat.Value)+len(nested.Value)+len(garbage.Value)+len(noTenant.Value)), testutil.ToFloat64(m.receivedBytes))
	require.GreaterOrEqual(t, testutil.ToFloat64(m.consumptionLag), float64(0))
	require.Equal(t, float64(2), testutil.ToFloat64(m.openEntries), "the flat and the nested entries")

	// TODO(chunk-builders 05): Expect a commit once checkpoints commit offsets.
	committed, err := kafkav2.NewOffsetReader(producer, testTopic).LastCommittedOffset(ctx, DefaultConsumerGroup, 1)
	require.NoError(t, err)
	require.Equal(t, int64(-1), committed, "the chunk-builder must not commit offsets before checkpoints exist")
}

func TestService_FailsToStartWithoutThePartition(t *testing.T) {
	for _, tc := range []struct {
		name      string
		topic     string
		partition int
		err       string
	}{
		{
			name:      "a topic that does not exist, without auto-creation",
			topic:     "does-not-exist",
			partition: 0,
			err:       "the topic does-not-exist does not exist, and topic auto-creation is disabled",
		},
		{
			name:      "a partition beyond the partitions of the topic",
			topic:     testTopic,
			partition: 5,
			err:       "the topic replay has no partition 5, only 2 partitions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			kafkaCfg := testKafkaConfig(t, 2)

			cfg := testConfig(t, tc.partition)
			cfg.Topic = tc.topic
			s, err := newTestKafkaService(kafkaCfg, cfg, prometheus.NewRegistry())
			require.NoError(t, err)

			require.Error(t, services.StartAndAwaitRunning(ctx, s))
			require.EqualError(t, s.FailureCase(), tc.err)

			// Without auto-creation, the chunk-builder must not create the topic.
			topics, err := kadm.NewClient(newTestProducer(t, kafkaCfg)).ListTopics(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{testTopic}, topics.Names())
		})
	}
}

func TestService_CreatesTheTopicWithAutoCreation(t *testing.T) {
	ctx := testContext(t)
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "other", kfake.AllowAutoTopicCreation(), kfake.DefaultNumPartitions(2))
	kafkaCfg.AutoCreateTopicEnabled = true
	kafkaCfg.AutoCreateTopicDefaultPartitions = 2

	s, err := newTestKafkaService(kafkaCfg, testConfig(t, 1), prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	t.Cleanup(func() {
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))
	})

	topics, err := kadm.NewClient(newTestProducer(t, kafkaCfg)).ListTopics(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"other", testTopic, testTopic + ".positions"}, topics.Names(), "the chunk-builder also creates its positions topic")
}

func TestService_ResumesFromTheCommittedOffset(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 1)
	producer := newTestProducer(t, kafkaCfg)

	recs := make([]*kgo.Record, 0, 5)
	for range 5 {
		recs = append(recs, flatRecord(t, 0, "tenant-a", `{app="test"}`, base, "line"))
	}
	produce(t, producer, recs...)

	// The consumer group already holds the records up to offset 2, so the
	// chunk-builder consumes only the records at offsets 3 and 4.
	const group = "test-group"
	require.NoError(t, kafkav2.NewCommitter(kadm.NewClient(producer)).Commit(ctx, testTopic, 0, group, recs[2].Offset))

	cfg := testConfig(t, 0)
	cfg.ConsumerGroup = group
	s, err := newTestKafkaService(kafkaCfg, cfg, prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	t.Cleanup(func() {
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))
	})

	m := s.builder.metrics
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.lastOffset) == float64(recs[4].Offset)
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, float64(2), testutil.ToFloat64(m.records))
}

// The positions producer uses the writer's address, as distributors do, so a
// chunk-builder configured as a partition ingester, with the reader's address
// only, fails to start with an error that names the flag to set.
func TestService_ProducesPositionsThroughTheWriterAddress(t *testing.T) {
	kafkaCfg := testKafkaConfig(t, 1)
	kafkaCfg.WriterConfig.Address = "127.0.0.1:1" // Nothing listens there.
	cfg := testConfig(t, 0)
	cfg.ConsumerGroup = "test-positions-address"
	s, err := newTestKafkaService(kafkaCfg, cfg, prometheus.NewRegistry())
	require.NoError(t, err)
	err = services.StartAndAwaitRunning(testContext(t), s)
	require.ErrorContains(t, err, "-kafka.writer.address 127.0.0.1:1")
}

// With -chunk-builder.start-from-end, every start resumes at the end of the
// partition, whatever was committed, and a start without it resumes from the
// commit and the positions record.
func TestService_StartsAtTheEndOfThePartition(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 1)
	producer := newTestProducer(t, kafkaCfg)
	produce(t, producer,
		flatRecord(t, 0, "tenant-a", `{app="test"}`, base, "before"),
		flatRecord(t, 0, "tenant-a", `{app="test"}`, base, "before"),
	)

	cfg := testConfig(t, 0)
	cfg.ConsumerGroup = "test-start-from-end"
	start := func(fromEnd bool) *Service {
		t.Helper()
		cfg := cfg
		cfg.StartFromEnd = fromEnd
		s, err := newTestKafkaService(kafkaCfg, cfg, prometheus.NewRegistry())
		require.NoError(t, err)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		return s
	}
	// consumeUntil waits until s consumed rec, and returns how many records
	// it consumed.
	consumeUntil := func(s *Service, rec *kgo.Record) float64 {
		t.Helper()
		m := s.builder.metrics
		require.Eventually(t, func() bool {
			return testutil.ToFloat64(m.lastOffset) == float64(rec.Offset)
		}, 10*time.Second, 10*time.Millisecond)
		return testutil.ToFloat64(m.records)
	}

	s := start(true)
	m := s.builder.metrics
	require.Equal(t, 1.0, testutil.ToFloat64(m.restartStarts.WithLabelValues(startFromPartitionEnd)))
	require.Equal(t, 2.0, testutil.ToFloat64(m.startOffset))
	first := flatRecord(t, 0, "tenant-a", `{app="test"}`, base.Add(time.Second), "first")
	produce(t, producer, first)
	require.Equal(t, 1.0, consumeUntil(s, first), "the records before the start are never consumed")
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))

	// The stop committed and recorded the open chunk of "first", but the
	// next start from the end skips the records up to the end anyway.
	produce(t, producer, flatRecord(t, 0, "tenant-a", `{app="test"}`, base.Add(2*time.Second), "skipped"))
	s = start(true)
	m = s.builder.metrics
	require.Equal(t, 1.0, testutil.ToFloat64(m.restartStarts.WithLabelValues(startFromPartitionEnd)))
	require.Equal(t, 4.0, testutil.ToFloat64(m.startOffset))
	second := flatRecord(t, 0, "tenant-a", `{app="test"}`, base.Add(3*time.Second), "second")
	produce(t, producer, second)
	require.Equal(t, 1.0, consumeUntil(s, second))
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))

	// Without it, the start resumes from the last record, whose W is the
	// open chunk of "second".
	s = start(false)
	t.Cleanup(func() {
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))
	})
	m = s.builder.metrics
	require.Equal(t, 1.0, testutil.ToFloat64(m.restartStarts.WithLabelValues(startFromRecord)))
	require.Equal(t, float64(second.Offset), testutil.ToFloat64(m.startOffset))
	require.Equal(t, 1.0, consumeUntil(s, second))
}

func TestService_UploadsChunks(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		ctx := testContext(t)
		kafkaCfg := testKafkaConfig(t, 1)
		producer := newTestProducer(t, kafkaCfg)

		a1 := flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "a1")
		b := nestedRecord(t, 0, "tenant-b", `{app="b"}`, base.Add(time.Minute), "b")
		a2 := flatRecord(t, 0, "tenant-a", `{app="a"}`, base.Add(2*time.Minute), "a2")
		produce(t, producer, a1, b, a2)

		clients, indexClients, objects := newInMemoryClients(schemaCfg)
		cfg := testConfig(t, 0)
		// The sweep soon finds both chunks idle.
		cfg.ChunkIdlePeriod = 100 * time.Millisecond
		cfg.FlushCheckPeriod = 20 * time.Millisecond
		s, err := New(kafkaCfg, cfg, schemaCfg, clients, indexClients, newFakePartitionRing(nil), prometheus.NewRegistry(), log.NewNopLogger())
		require.NoError(t, err)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		t.Cleanup(func() {
			require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))
		})

		// Whether a1 and a2 share a chunk depends on how far apart in wall time
		// they are applied, so wait for every chunk instead of a number of them.
		m := s.builder.metrics
		require.Eventually(t, func() bool {
			return testutil.ToFloat64(m.records) == 3 &&
				testutil.ToFloat64(m.openChunks) == 0 &&
				testutil.ToFloat64(m.unflushedChunks) == 0
		}, 10*time.Second, 10*time.Millisecond)
		uploaded := testutil.ToFloat64(m.chunksUploaded)
		require.GreaterOrEqual(t, uploaded, float64(2), "a chunk per stream at least")
		require.Equal(t, uploaded, testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeIdle)))

		// Read the chunks back from their objects, as queriers will.
		stored, _, err := objects.List(ctx, "", "")
		require.NoError(t, err)
		require.Len(t, stored, int(uploaded))
		got := map[string][]string{}
		for _, obj := range stored {
			tenant, _, _ := strings.Cut(obj.Key, "/")
			ref, err := chunk.ParseExternalKey(tenant, obj.Key)
			require.NoError(t, err)
			require.Equal(t, obj.Key, schemaCfg.ExternalKey(ref.ChunkRef))

			fetched, err := clients[schemaCfg.Configs[0].From].GetChunks(ctx, []chunk.Chunk{ref})
			require.NoError(t, err)
			require.Len(t, fetched, 1)
			require.Equal(t, "logs", fetched[0].Metric.Get(model.MetricNameLabel))
			app := fetched[0].Metric.Get("app")
			got[app] = append(got[app], lines(chunkEntries(t, fetched[0]))...)
		}
		for _, l := range got {
			slices.Sort(l)
		}
		require.Equal(t, map[string][]string{"a": {"a1", "a2"}, "b": {"b"}}, got)
	})
}

func TestService(t *testing.T) {
	t.Run("starts the reader after the partition check", func(t *testing.T) {
		reader := newFakeReader()
		s, _ := newTestService(t, reader, nil)
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		require.Equal(t, services.Running, reader.State())

		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
		require.NoError(t, s.FailureCase())
		require.Equal(t, services.Terminated, reader.State())
	})

	t.Run("fails to start without creating the reader when the partition check fails", func(t *testing.T) {
		errCheck := errors.New("no partition")
		s, created := newTestService(t, newFakeReader(), errCheck)
		ctx := testContext(t)

		require.Error(t, services.StartAndAwaitRunning(ctx, s))
		require.ErrorIs(t, s.FailureCase(), errCheck)
		require.False(t, *created, "a reader that never starts would never close its clients")
	})

	t.Run("fails with the error of the reader", func(t *testing.T) {
		reader := newFakeReader()
		s, _ := newTestService(t, reader, nil)
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))

		errReader := errors.New("reader failed")
		reader.stop <- errReader

		require.Error(t, s.AwaitTerminated(ctx))
		require.ErrorIs(t, s.FailureCase(), errReader)
		require.ErrorContains(t, s.FailureCase(), "service fake-reader failed")
	})

	t.Run("discards the open and unflushed chunks on stop, while an upload is blocked", func(t *testing.T) {
		s, _ := newTestService(t, newFakeReader(), nil)
		w := s.flusher.writer.(*fakeWriter)
		w.blockUntilDone()
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))

		var buf []byte
		s.builder.push("tenant", []push.Entry{entry(base, "a")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)
		s.builder.sweep(testNow.Add(time.Hour))
		s.builder.push("tenant", []push.Entry{entry(base.Add(time.Second), "b")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)
		require.Eventually(t, w.blocked, 10*time.Second, time.Millisecond)

		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
		m := s.builder.metrics
		require.Zero(t, testutil.ToFloat64(m.openChunks))
		require.Zero(t, testutil.ToFloat64(m.unflushedChunks))
		require.Empty(t, w.uploaded())
	})
}

// testConfig returns a valid config for the partition, whose instance ID is
// chunk-builder-<partition>, with a partition ring on an in-memory KV store
// of the test.
func testConfig(t *testing.T, partition int) Config {
	t.Helper()
	var cfg Config
	cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
	cfg.Enabled = true
	cfg.Topic = testTopic
	cfg.InstanceID = fmt.Sprintf("chunk-builder-%d", partition)
	cfg.PartitionRing.KVStore.Mock = newTestKV(t)
	cfg.lifecyclerPollingInterval = 10 * time.Millisecond
	return cfg
}

// newTestKV returns an in-memory KV store for the partition ring, closed at
// the end of the test.
func newTestKV(t *testing.T) kv.Client {
	t.Helper()
	store, closer := consul.NewInMemoryClient(ring.GetPartitionRingCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = closer.Close() })
	return store
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func newTestProducer(t *testing.T, kafkaCfg kafka.Config) *kgo.Client {
	producer, err := kgo.NewClient(
		kgo.SeedBrokers(kafkaCfg.WriterConfig.Address),
		kgo.RecordPartitioner(kgo.ManualPartitioner()),
	)
	require.NoError(t, err)
	t.Cleanup(producer.Close)
	return producer
}

// produce produces recs in order. It sets the offset of each record.
func produce(t *testing.T, producer *kgo.Client, recs ...*kgo.Record) {
	for _, rec := range recs {
		require.NoError(t, producer.ProduceSync(t.Context(), rec).FirstErr())
	}
}

// flatRecord returns a record in the flat encoding that holds one entry at ts.
func flatRecord(t *testing.T, partition int32, tenant, labels string, ts time.Time, line string) *kgo.Record {
	recs, err := kafka.EncodeWithTopic(testTopic, partition, tenant, logproto.Stream{
		Labels:  labels,
		Entries: []push.Entry{{Timestamp: ts, Line: line}},
	}, 1<<20)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	return recs[0]
}

// nestedRecord returns a record in the nested encoding that holds one entry at
// ts.
func nestedRecord(t *testing.T, partition int32, tenant, labels string, ts time.Time, line string) *kgo.Record {
	recs, err := kafka.EncodeInternalWithTopic(testTopic, partition, tenant, logproto.InternalStreamAdapter{
		Labels: labels,
		ResourceLogs: []logproto.ResourceLogs{{
			Attrs: []push.LabelAdapter{{Name: "host", Value: "host-1"}},
			ScopeLogs: []logproto.ScopeLogs{{
				Entries: []push.Entry{{Timestamp: ts, Line: line}},
			}},
		}},
	}, 1<<20)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	return recs[0]
}

// testKafkaConfig returns the config of a new fake cluster with the test topic
// of partitions. Topic auto-creation is off, so a missing topic fails the
// partition check at once.
func testKafkaConfig(t *testing.T, partitions int32) kafka.Config {
	t.Helper()
	_, kafkaCfg := testkafka.CreateCluster(t, partitions, testTopic)
	kafkaCfg.AutoCreateTopicEnabled = false
	return kafkaCfg
}

// newTestKafkaService returns a chunk-builder with a v13 schema that uploads to
// an in-memory object store.
func newTestKafkaService(kafkaCfg kafka.Config, cfg Config, reg prometheus.Registerer) (*Service, error) {
	schemaCfg := testSchemaConfig("2020-10-24:v13")
	clients, indexClients, _ := newInMemoryClients(schemaCfg)
	return New(kafkaCfg, cfg, schemaCfg, clients, indexClients, newFakePartitionRing(nil), reg, log.NewNopLogger())
}

// newInMemoryClients returns a chunk client and an index object client for
// every period of schemaCfg, all on one in-memory object store.
func newInMemoryClients(schemaCfg config.SchemaConfig) (map[config.DayTime]chunkclient.Client, map[config.DayTime]chunkclient.ObjectClient, *testutils.InMemoryObjectClient) {
	objects := testutils.NewInMemoryObjectClient()
	clients := map[config.DayTime]chunkclient.Client{}
	indexClients := map[config.DayTime]chunkclient.ObjectClient{}
	for _, p := range schemaCfg.Configs {
		clients[p.From] = chunkclient.NewClient(objects, nil, schemaCfg)
		indexClients[p.From] = objects
	}
	return clients, indexClients, objects
}

// newTestService returns a Service of partition 0 with a v13 schema whose
// reader is reader, and whose partition check returns checkErr. created
// reports whether the service created the reader.
func newTestService(t *testing.T, reader *fakeReader, checkErr error) (s *Service, created *bool) {
	t.Helper()
	return newTestServiceWithConfig(t, testConfig(t, 0), reader, checkErr)
}

// newTestServiceWithConfig returns newTestService with cfg, for partition 0.
func newTestServiceWithConfig(t *testing.T, cfg Config, reader *fakeReader, checkErr error) (s *Service, created *bool) {
	t.Helper()
	require.NoError(t, cfg.Validate())
	m := newMetrics(prometheus.NewRegistry())
	schemaCfg := testSchemaConfig("2020-10-24:v13")
	_, indexClients, _ := newInMemoryClients(schemaCfg)
	ix, err := newIndexer(cfg, schemaCfg, indexClients, "chunk-builder-0", m, log.NewNopLogger())
	require.NoError(t, err)
	b := newBuilder(cfg, schemaCfg, m, log.NewNopLogger())
	f := newFlusher(cfg, b, &fakeWriter{}, m, log.NewNopLogger())
	b.enqueue = f.enqueue
	b.shipped = ix.shipped.Load
	f.index = ix.head.append
	created = new(bool)
	newReader := func(start int64) (services.Service, error) {
		*created = true
		reader.start = start
		return reader, nil
	}
	offsets := &fakeOffsets{checkErr: checkErr, committedOffset: -1}
	newOffsets := func() (partitionOffsets, error) { return offsets, nil }
	lifecycler, ringKV, err := newPartitionLifecycler(cfg, 0, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	ownership := newOwnershipService(0, newFakePartitionRing(nil), b, cfg.OwnedStreamsCheckInterval, log.NewNopLogger())
	s = newService(newReader, newOffsets, b, f, ix, lifecycler, ownership, newNext(), cfg.FlushCheckPeriod, log.NewNopLogger())
	s.shutdownMarkerPath = cfg.ShutdownMarkerPath
	s.ringKV, s.instanceID, s.partitionID = ringKV, cfg.InstanceID, 0
	s.checkpointDir, s.checkpointInterval = cfg.CheckpointDirectory, cfg.CheckpointInterval
	s.settings = newCheckpointSettings(cfg, schemaCfg)
	// Without the block store, checkpoints hold the blocks, so they outlive
	// the service, as a test that reads them after a stop needs.
	if cfg.BlockStoreEnabled {
		s.setBlockStore(newBlockStore(filepath.Join(cfg.CheckpointDirectory, blockStoreDir), chunkFileSizesFor(cfg), cfg.BlockStoreMaxFiles, m, log.NewNopLogger()))
	}
	t.Cleanup(func() {
		require.True(t, offsets.isClosed(), "the service closes the Kafka client of its offsets")
	})
	return s, created
}

// fakeOffsets checks the partition with checkErr and reports a lag of 0.
type fakeOffsets struct {
	checkErr error
	mtx      sync.Mutex
	closed   bool
	// committedOffset, start and end are the consumer group's committed
	// offset and the bounds of the partition, and commits records each
	// commit. id is the topic ID.
	committedOffset int64
	start, end      int64
	commits         []int64
	commitErr       error
	id              [16]byte
	// commitTopic is the topic ID that the commit names, if
	// commitNamesTopic. A commit names id, as kafkaOffsets' do.
	commitTopic      [16]byte
	commitNamesTopic bool
}

func (o *fakeOffsets) committedTopic(context.Context) ([16]byte, bool, error) {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	return o.commitTopic, o.commitNamesTopic, nil
}

func (o *fakeOffsets) check(context.Context) error               { return o.checkErr }
func (o *fakeOffsets) lag(context.Context, int64) (int64, error) { return 0, nil }

func (o *fakeOffsets) committed(context.Context) (int64, error) {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	return o.committedOffset, nil
}

func (o *fakeOffsets) bounds(context.Context) (int64, int64, error) {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	return o.start, o.end, nil
}

func (o *fakeOffsets) commit(_ context.Context, offset int64) error {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	if o.commitErr != nil {
		return o.commitErr
	}
	o.commits = append(o.commits, offset)
	o.committedOffset = offset
	o.commitTopic, o.commitNamesTopic = o.id, o.id != ([16]byte{})
	return nil
}

func (o *fakeOffsets) describe(context.Context) ([16]byte, int32, error) {
	return o.id, 1, nil
}

func (o *fakeOffsets) close() {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	o.closed = true
}

func (o *fakeOffsets) isClosed() bool {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	return o.closed
}

// A fakeReader runs until it is stopped or receives from stop.
type fakeReader struct {
	*services.BasicService
	stop chan error
	// start is the offset that the service created the reader with.
	start int64
}

func newFakeReader() *fakeReader {
	r := &fakeReader{stop: make(chan error, 1)}
	r.BasicService = services.NewBasicService(nil, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return nil
		case err := <-r.stop:
			return err
		}
	}, nil).WithName("fake-reader")
	return r
}
