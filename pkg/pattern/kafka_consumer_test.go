package pattern

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/logproto"
)

func newKafkaTestIngester(t *testing.T, kafkaCfg kafka.Config) *Ingester {
	t.Helper()
	cfg := defaultIngesterTestConfig(t)
	cfg.KafkaIngestion.Enabled = true
	cfg.KafkaIngestion.KafkaConfig = kafkaCfg
	// The ring must not be used when consuming from Kafka.
	ing, err := New(cfg, &fakeLimits{}, &fakeRingClient{ring: &fakeRing{}}, "test", prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	return ing
}

func TestIngesterKafkaOwner(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "topic")
	ing := newKafkaTestIngester(t, kafkaCfg)
	require.IsType(t, allStreamsOwner{}, ing.owner)

	ing, err := New(defaultIngesterTestConfig(t), &fakeLimits{}, &fakeRingClient{}, "test", prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	require.IsType(t, &ringOwner{}, ing.owner)
	require.Nil(t, ing.kafkaConsumer)
}

func TestConfigValidateKafkaIngestion(t *testing.T) {
	cfg := defaultIngesterTestConfig(t)
	cfg.LifecyclerConfig.RingConfig.ReplicationFactor = 1
	require.NoError(t, cfg.Validate())

	cfg.KafkaIngestion.Enabled = true
	cfg.KafkaIngestion.ConsumerGroup = ""
	require.EqualError(t, cfg.Validate(), "pattern ingester kafka consumer group must be set")

	cfg.KafkaIngestion.ConsumerGroup = "pattern-ingester"
	require.Equal(t, 3*time.Minute, cfg.KafkaIngestion.SessionTimeout)
	require.NoError(t, cfg.Validate())
}

func TestIngesterConsumesFromKafka(t *testing.T) {
	const topic = "topic"
	_, kafkaCfg := testkafka.CreateCluster(t, 1, topic)

	// The ring is never consulted. Any call on it fails the test.
	fakeRing := &fakeRing{}
	fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(ring.ReplicationSet{}, nil).Maybe()

	cfg := defaultIngesterTestConfig(t)
	cfg.KafkaIngestion.Enabled = true
	cfg.KafkaIngestion.KafkaConfig = kafkaCfg
	reg := prometheus.NewRegistry()
	var logs bytes.Buffer
	ing, err := New(cfg, &fakeLimits{}, &fakeRingClient{ring: fakeRing}, "test", reg, log.NewLogfmtLogger(log.NewSyncWriter(&logs)))
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), ing))
	t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), ing) })

	producer, err := kgo.NewClient(kgo.SeedBrokers(kafkaCfg.ReaderConfig.Address), kgo.DefaultProduceTopic(topic))
	require.NoError(t, err)
	t.Cleanup(producer.Close)

	stream := logproto.Stream{
		Labels:  `{service_name="svc"}`,
		Entries: []logproto.Entry{{Timestamp: time.Now(), Line: "ts=1 msg=hello"}},
	}
	records, err := kafka.EncodeInternalWithTopic(topic, 0, "tenant-1", *logproto.FromStream(stream), 1<<20)
	require.NoError(t, err)

	// The consumer starts from the end of the topic, so produce until it has
	// joined the group and consumed a record.
	require.Eventually(t, func() bool {
		require.NoError(t, producer.ProduceSync(context.Background(), records...).FirstErr())
		inst, ok := ing.getInstanceByID("tenant-1")
		return ok && inst.streams.Len() == 1
	}, 10*time.Second, 100*time.Millisecond)

	// A record that cannot be decoded is skipped, and the records after it are
	// still consumed.
	totalBefore := testutil.ToFloat64(ing.metrics.kafkaRecordsTotal)
	require.Zero(t, testutil.ToFloat64(ing.metrics.kafkaRecordsFailed))
	legacyData, err := stream.Marshal()
	require.NoError(t, err)
	badRecords := []*kgo.Record{
		{Key: []byte("tenant-1"), Value: []byte("not a stream")},
		{Key: []byte("tenant-1"), Value: legacyData},
	}
	require.NoError(t, producer.ProduceSync(context.Background(), badRecords...).FirstErr())
	require.NoError(t, producer.ProduceSync(context.Background(), records...).FirstErr())
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(ing.metrics.kafkaRecordsFailed) == 2 &&
			testutil.ToFloat64(ing.metrics.kafkaRecordsTotal) >= totalBefore+3
	}, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), ing))
	for _, record := range badRecords {
		require.Contains(t, logs.String(), fmt.Sprintf("partition=%d offset=%d", record.Partition, record.Offset))
	}
	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP loki_kafka_decode_failures_total Number of Kafka records that failed decoding, by consumer and reason.
# TYPE loki_kafka_decode_failures_total counter
loki_kafka_decode_failures_total{consumer="pattern-ingester",reason="invalid_record"} 1
loki_kafka_decode_failures_total{consumer="pattern-ingester",reason="legacy_format"} 1
`), "loki_kafka_decode_failures_total"))
}
