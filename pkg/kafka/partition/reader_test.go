package partition

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/validation"
)

type mockConsumer struct {
	mock.Mock
	recordsChan chan []Record
	wg          sync.WaitGroup
}

func newMockConsumer() *mockConsumer {
	return &mockConsumer{
		recordsChan: make(chan []Record, 100),
	}
}

func (m *mockConsumer) Start(ctx context.Context, recordsChan <-chan []Record) func() {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case records, ok := <-recordsChan:
				if !ok {
					return
				}
				m.recordsChan <- records
			}
		}
	}()
	return m.wg.Wait
}

func (m *mockConsumer) Flush(ctx context.Context) error {
	args := m.Called(ctx)
	return args.Error(0)
}

func readersFromKafkaCfg(
	t *testing.T,
	kafkaCfg kafka.Config,
	consumerFactory ConsumerFactory,
	partition int32,
) (Reader, *ReaderService) {
	partitionReader, err := NewReaderService(
		kafkaCfg,
		partition,
		"test-consumer-group",
		consumerFactory,
		log.NewNopLogger(),
		nil,
		nil, // stateProvider is optional in tests
	)
	require.NoError(t, err)

	// Get the underlying reader from the service
	return partitionReader.reader, partitionReader
}

func TestPartitionReader_BasicFunctionality(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "test")
	consumer := newMockConsumer()

	consumerFactory := func(_ Committer, _ log.Logger) (Consumer, error) {
		return consumer, nil
	}

	_, partitionReader := readersFromKafkaCfg(
		t,
		kafkaCfg,
		consumerFactory,
		0,
	)

	producer, err := client.NewWriterClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)

	err = services.StartAndAwaitRunning(context.Background(), partitionReader)
	require.NoError(t, err)

	stream := logproto.Stream{
		Labels:  labels.FromStrings("foo", "bar").String(),
		Entries: []logproto.Entry{{Timestamp: time.Now(), Line: "test"}},
	}

	records, err := kafka.Encode(0, "test-tenant", stream, 10<<20)
	require.NoError(t, err)
	require.Len(t, records, 1)

	require.NoError(t, producer.ProduceSync(context.Background(), records...).FirstErr())
	require.NoError(t, producer.ProduceSync(context.Background(), records...).FirstErr())

	// Collect the processed records. The reader may deliver the two produced
	// records as a single batch or as separate batches depending on fetch
	// timing, so accumulate across batches and assert on the total.
	var received []Record
	require.Eventually(t, func() bool {
		for {
			select {
			case batch := <-consumer.recordsChan:
				received = append(received, batch...)
			default:
				return len(received) == 2
			}
		}
	}, 10*time.Second, 100*time.Millisecond)

	// Verify the records
	for _, rec := range received {
		assert.Equal(t, "test-tenant", rec.TenantID)
		assert.Equal(t, records[0].Value, rec.Content)
	}

	err = services.StopAndAwaitTerminated(context.Background(), partitionReader)
	require.NoError(t, err)
}

func TestPartitionReader_ProcessCatchUpAtStartup(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "test-topic")
	var consumerStarting *mockConsumer

	consumerFactory := func(_ Committer, _ log.Logger) (Consumer, error) {
		// Return two consumers to ensure we are processing requests during service `start()` and not during `run()`.
		if consumerStarting == nil {
			consumerStarting = newMockConsumer()
			return consumerStarting, nil
		}
		return newMockConsumer(), nil
	}

	_, partitionReader := readersFromKafkaCfg(
		t,
		kafkaCfg,
		consumerFactory,
		0,
	)

	producer, err := client.NewWriterClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)

	stream := logproto.Stream{
		Labels:  labels.FromStrings("foo", "bar").String(),
		Entries: []logproto.Entry{{Timestamp: time.Now(), Line: "test"}},
	}

	records, err := kafka.Encode(0, "test-tenant", stream, 10<<20)
	require.NoError(t, err)
	require.Len(t, records, 1)

	producer.ProduceSync(context.Background(), records...)
	producer.ProduceSync(context.Background(), records...)

	// Enable the catch up logic so starting the reader will read any existing records.
	kafkaCfg.MaxConsumerLagAtStartup = time.Second * 2

	err = services.StartAndAwaitRunning(context.Background(), partitionReader)
	require.NoError(t, err)

	// This message should not be processed by the startingConsumer
	producer.ProduceSync(context.Background(), records...)

	// Wait for records to be processed
	require.Eventually(t, func() bool {
		return len(consumerStarting.recordsChan) == 1 // All pending messages will be received in one batch
	}, 10*time.Second, 10*time.Millisecond)

	receivedRecords := <-consumerStarting.recordsChan
	require.Len(t, receivedRecords, 2)
	assert.Equal(t, "test-tenant", receivedRecords[0].TenantID)
	assert.Equal(t, records[0].Value, receivedRecords[0].Content)
	assert.Equal(t, "test-tenant", receivedRecords[1].TenantID)
	assert.Equal(t, records[0].Value, receivedRecords[1].Content)

	assert.Equal(t, 0, len(consumerStarting.recordsChan))

	err = services.StopAndAwaitTerminated(context.Background(), partitionReader)
	require.NoError(t, err)
}

func TestPartitionReader_ProcessCommits(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "test-topic")
	consumer := newMockConsumer()

	consumerFactory := func(_ Committer, _ log.Logger) (Consumer, error) {
		return consumer, nil
	}

	partitionID := int32(0)
	partitionReader, readerSvc := readersFromKafkaCfg(
		t,
		kafkaCfg,
		consumerFactory,
		partitionID,
	)

	producer, err := client.NewWriterClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)

	// Init the client: This usually happens in "start" but we want to manage our own lifecycle for this test.
	partitionReader.SetOffsetForConsumption(int64(KafkaStartOffset))

	stream := logproto.Stream{
		Labels:  labels.FromStrings("foo", "bar").String(),
		Entries: []logproto.Entry{{Timestamp: time.Now(), Line: "test"}},
	}

	records, err := kafka.Encode(partitionID, "test-tenant", stream, 10<<20)
	require.NoError(t, err)
	require.Len(t, records, 1)

	ctx, cancel := context.WithDeadlineCause(context.Background(), time.Now().Add(10*time.Second), fmt.Errorf("test unexpectedly deadlocked"))
	recordsChan := make(chan []Record)
	wait := consumer.Start(ctx, recordsChan)

	targetLag := time.Second

	i := -1
	iterations := 5
	producer.ProduceSync(context.Background(), records...)
	// timeSince acts as a hook for when we check if we've honoured the lag or not. We modify it to respond "no" initially, to force a re-loop, and then "yes" after `iterations`.
	// We also inject a new kafka record each time so there is more to consume.
	timeSince := func(time.Time) time.Duration {
		i++
		if i < iterations {
			producer.ProduceSync(context.Background(), records...)
			return targetLag + 1
		}
		return targetLag - 1
	}

	_, err = readerSvc.fetchUntilLagSatisfied(ctx, targetLag, log.NewNopLogger(), recordsChan, timeSince)
	assert.NoError(t, err)

	// Wait to process all the records
	cancel()
	wait()

	close(recordsChan)
	close(consumer.recordsChan)
	recordsCount := 0
	for receivedRecords := range consumer.recordsChan {
		recordsCount += len(receivedRecords)
	}
	// We expect to have processed all the records, including initial + one per iteration.
	assert.Equal(t, iterations+1, recordsCount)
}

func TestPartitionReader_StartsAtNextOffset(t *testing.T) {
	kaf, kafkaCfg := testkafka.CreateCluster(t, 1, "test")
	consumer := newMockConsumer()

	kaf.CurrentNode()
	consumerFactory := func(_ Committer, _ log.Logger) (Consumer, error) {
		return consumer, nil
	}

	// Produce some records
	producer, err := client.NewWriterClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	stream := logproto.Stream{
		Labels: labels.FromStrings("foo", "bar").String(),
	}
	for i := 0; i < 5; i++ {
		stream.Entries = []logproto.Entry{{Timestamp: time.Now(), Line: fmt.Sprintf("test-%d", i)}}
		records, err := kafka.Encode(0, "test-tenant", stream, 10<<20)
		require.NoError(t, err)
		require.Len(t, records, 1)

		producer.ProduceSync(context.Background(), records...)
	}

	// Set our offset part way through the records we just produced
	offset := int64(1)
	kafkaClient, err := client.NewReaderClient("test-tenant", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	admClient := kadm.NewClient(kafkaClient)
	toCommit := kadm.Offsets{}
	toCommit.AddOffset(kafkaCfg.Topic, 0, offset, -1)
	resp, err := admClient.CommitOffsets(context.Background(), "test-consumer-group", toCommit)
	require.NoError(t, err)
	require.NoError(t, resp.Error())

	// Start reading
	_, partitionReader := readersFromKafkaCfg(
		t,
		kafkaCfg,
		consumerFactory,
		0,
	)
	err = services.StartAndAwaitRunning(context.Background(), partitionReader)
	require.NoError(t, err)

	// Wait for records to be processed
	require.Eventually(t, func() bool {
		return len(consumer.recordsChan) == 1 // All pending messages will be received in one batch
	}, 10*time.Second, 10*time.Millisecond)

	// Check we only received records from the last commit onwards, and the last committed offset is not reprocessed.
	receivedRecords := <-consumer.recordsChan
	require.Len(t, receivedRecords, 3) // Offsets are 0 based, so we should read offsets 2,3,4
	for _, record := range receivedRecords {
		assert.NotContainsf(t, record.Content, "test-0", "record %q should not contain test-0", record.Content)
		assert.NotContainsf(t, record.Content, "test-1", "record %q should not contain test-1", record.Content)
	}

	err = services.StopAndAwaitTerminated(context.Background(), partitionReader)
	require.NoError(t, err)
}

func TestPartitionReader_StartsUpIfNoNewRecordsAreAvailable(t *testing.T) {
	kaf, kafkaCfg := testkafka.CreateCluster(t, 1, "test")
	consumer := newMockConsumer()

	kaf.CurrentNode()
	consumerFactory := func(_ Committer, _ log.Logger) (Consumer, error) {
		return consumer, nil
	}

	// Produce some records
	producer, err := client.NewWriterClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	stream := logproto.Stream{
		Labels: labels.FromStrings("foo", "bar").String(),
	}
	for i := 0; i < 5; i++ {
		stream.Entries = []logproto.Entry{{Timestamp: time.Now(), Line: fmt.Sprintf("test-%d", i)}}
		records, err := kafka.Encode(0, "test-tenant", stream, 10<<20)
		require.NoError(t, err)
		require.Len(t, records, 1)

		producer.ProduceSync(context.Background(), records...)
	}

	// Set our offset to the last record produced
	offset := int64(4)
	kafkaClient, err := client.NewReaderClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	admClient := kadm.NewClient(kafkaClient)
	toCommit := kadm.Offsets{}
	toCommit.AddOffset(kafkaCfg.Topic, 0, offset, -1)
	resp, err := admClient.CommitOffsets(context.Background(), "test-consumer-group", toCommit)
	require.NoError(t, err)
	require.NoError(t, resp.Error())

	// Start reading
	_, partitionReader := readersFromKafkaCfg(
		t,
		kafkaCfg,
		consumerFactory,
		0,
	)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = services.StartAndAwaitRunning(ctx, partitionReader)
	require.NoError(t, err)

	// Check we didn't receive any records: This is a sanity check. We shouldn't get this far if we deadlock during startup.
	require.Len(t, consumer.recordsChan, 0)

	err = services.StopAndAwaitTerminated(context.Background(), partitionReader)
	require.NoError(t, err)
}

func TestKafkaReaderWithHeaderExtractor(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "test-topic")

	// Create a reader with the ingestion policy header extractor
	metrics := NewReaderMetrics(prometheus.NewRegistry())
	reader, err := NewKafkaReader(
		kafkaCfg,
		0,
		log.NewNopLogger(),
		metrics,
		prometheus.NewRegistry(),
		WithHeaderToContextExtractor(validation.IngestionPoliciesKafkaHeadersToContext),
	)
	require.NoError(t, err)
	reader.SetOffsetForConsumption(int64(KafkaStartOffset))

	// Produce records with ingestion policy headers
	writerClient, err := client.NewWriterClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)

	producer := client.NewProducer("test-producer", writerClient, 1024*1024, prometheus.NewRegistry())

	t.Run("with policy header", func(t *testing.T) {
		records := []*kgo.Record{
			{
				Value:     []byte("test-value-1"),
				Partition: 0,
				Headers: []kgo.RecordHeader{
					{Key: "x-loki-ingestion-policy", Value: []byte("policy-1")},
				},
			},
			{
				Value:     []byte("test-value-2"),
				Partition: 0,
				Headers: []kgo.RecordHeader{
					{Key: "x-loki-ingestion-policy", Value: []byte("policy-2")},
					{Key: "other-header", Value: []byte("other-value")},
				},
			},
		}

		results := producer.ProduceSync(t.Context(), records)
		require.NoError(t, results.FirstErr())

		// Poll records with the reader
		polledRecords, err := reader.Poll(t.Context(), 10)
		require.NoError(t, err)
		require.Len(t, polledRecords, 2)

		// Verify the first record's context has the policy
		policy1 := validation.ExtractIngestionPolicyContext(polledRecords[0].Ctx)
		require.Equal(t, "policy-1", policy1)

		// Verify the second record's context has the policy
		policy2 := validation.ExtractIngestionPolicyContext(polledRecords[1].Ctx)
		require.Equal(t, "policy-2", policy2)
	})

	t.Run("without policy header", func(t *testing.T) {
		records := []*kgo.Record{
			{
				Value:     []byte("test-value-3"),
				Partition: 0,
				Headers: []kgo.RecordHeader{
					{Key: "other-header", Value: []byte("other-value")},
				},
			},
		}

		results := producer.ProduceSync(t.Context(), records)
		require.NoError(t, results.FirstErr())

		// Poll records with the reader
		polledRecords, err := reader.Poll(t.Context(), 10)
		require.NoError(t, err)
		require.Len(t, polledRecords, 1)

		// Verify no policy was extracted
		policy := validation.ExtractIngestionPolicyContext(polledRecords[0].Ctx)
		require.Empty(t, policy)
	})
}

// TestReaderService_SASLAuthentication verifies the ReaderService can start when
// the Kafka broker requires PLAIN, SCRAM-SHA-256, or SCRAM-SHA-512 authentication.
func TestReaderService_SASLAuthentication(t *testing.T) {
	tests := []struct {
		name           string
		mechanism      string
		kfakeMechanism string
	}{
		{
			name:           "PLAIN mechanism",
			mechanism:      kafka.SASLMechanismPlain,
			kfakeMechanism: "PLAIN",
		},
		{
			name:           "SCRAM-SHA-256 mechanism",
			mechanism:      kafka.SASLMechanismScramSHA256,
			kfakeMechanism: "SCRAM-SHA-256",
		},
		{
			name:           "SCRAM-SHA-512 mechanism",
			mechanism:      kafka.SASLMechanismScramSHA512,
			kfakeMechanism: "SCRAM-SHA-512",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// CreateCluster sets up consumer group support; SASL opts are forwarded
			// to the underlying kfake cluster.
			_, kafkaCfg := testkafka.CreateCluster(
				t, 1, "test-topic",
				kfake.EnableSASL(),
				kfake.Superuser(tt.kfakeMechanism, "user", "password"),
			)
			kafkaCfg.SASLUsername = "user"
			kafkaCfg.SASLPassword = flagext.SecretWithValue("password")
			kafkaCfg.SASLMechanism = tt.mechanism

			consumer := newMockConsumer()
			consumerFactory := func(_ Committer, _ log.Logger) (Consumer, error) {
				return consumer, nil
			}

			// Start the ReaderService; if SASL negotiation fails the service
			// transitions to Failed before reaching Running.
			partitionReader, err := NewReaderService(
				kafkaCfg,
				0,
				"test-consumer",
				consumerFactory,
				log.NewNopLogger(),
				prometheus.NewRegistry(),
				nil,
			)
			require.NoError(t, err)

			require.NoError(t, services.StartAndAwaitRunning(t.Context(), partitionReader))
			t.Cleanup(func() {
				require.NoError(t, services.StopAndAwaitTerminated(context.Background(), partitionReader))
			})
		})
	}
}

// TestPartitionReader_StartOffsetFunc checks that a start offset func overrides the offset after the consumer
// group's last commit, that the reader catches up from it before it's running even when the group's commit is
// already at the end, and that it commits the offset before it only when asked to.
func TestPartitionReader_StartOffsetFunc(t *testing.T) {
	for _, commitBefore := range []bool{true, false} {
		t.Run(fmt.Sprintf("commit before=%t", commitBefore), func(t *testing.T) {
			testPartitionReaderStartOffsetFunc(t, commitBefore)
		})
	}
}

func testPartitionReaderStartOffsetFunc(t *testing.T, commitBefore bool) {
	const group = "test-consumer-group"
	errPick := errors.New("no start offset")

	for _, tc := range []struct {
		name          string
		commit        int64 // the group's last commit before starting, -1 for none
		start         int64
		ok            bool
		err           error
		wantCommitted int64 // passed to the func
		wantOffsets   []int64
		wantCommit    int64 // the group's commit once running, -1 for none
	}{
		{name: "the default when the func declines", commit: 4, wantCommitted: 4, wantCommit: 4},
		{name: "an offset before the group's commit", commit: 4, start: 2, ok: true, wantCommitted: 4, wantOffsets: []int64{2, 3, 4}, wantCommit: 1},
		{name: "offset 0 commits nothing", commit: 4, start: 0, ok: true, wantCommitted: 4, wantOffsets: []int64{0, 1, 2, 3, 4}, wantCommit: 4},
		{name: "an offset after the group's commit", commit: 0, start: 3, ok: true, wantCommitted: 0, wantOffsets: []int64{3, 4}, wantCommit: 2},
		{name: "no commit", commit: -1, start: 3, ok: true, wantCommitted: -1, wantOffsets: []int64{3, 4}, wantCommit: 2},
		{name: "the end", commit: 1, start: 5, ok: true, wantCommitted: 1, wantCommit: 4},
		{name: "an error fails the start", commit: 4, err: errPick, wantCommitted: 4, wantCommit: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, kafkaCfg := testkafka.CreateCluster(t, 1, "test")
			consumer := newMockConsumer()
			consumerFactory := func(_ Committer, _ log.Logger) (Consumer, error) {
				return consumer, nil
			}

			producer, err := client.NewWriterClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
			require.NoError(t, err)
			t.Cleanup(producer.Close)
			for i := range 5 {
				records, err := kafka.Encode(0, "test-tenant", logproto.Stream{
					Labels:  labels.FromStrings("foo", "bar").String(),
					Entries: []logproto.Entry{{Timestamp: time.Now(), Line: fmt.Sprintf("test-%d", i)}},
				}, 10<<20)
				require.NoError(t, err)
				require.NoError(t, producer.ProduceSync(context.Background(), records...).FirstErr())
			}

			kafkaClient, err := client.NewReaderClient("test-client", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
			require.NoError(t, err)
			t.Cleanup(kafkaClient.Close)
			adm := kadm.NewClient(kafkaClient)
			if tc.commit >= 0 {
				toCommit := kadm.Offsets{}
				toCommit.AddOffset(kafkaCfg.Topic, 0, tc.commit, -1)
				resp, err := adm.CommitOffsets(context.Background(), group, toCommit)
				require.NoError(t, err)
				require.NoError(t, resp.Error())
			}
			committed := func() int64 {
				fetched, err := adm.FetchOffsets(context.Background(), group)
				if errors.Is(err, kerr.GroupIDNotFound) {
					// Nothing ever committed for the group.
					return -1
				}
				require.NoError(t, err)
				o, ok := fetched.Lookup(kafkaCfg.Topic, 0)
				if !ok {
					return -1
				}
				return o.At
			}

			_, partitionReader := readersFromKafkaCfg(t, kafkaCfg, consumerFactory, 0)
			var gotCommitted []int64
			partitionReader.SetStartOffsetFunc(func(_ context.Context, lastCommitted int64) (int64, bool, error) {
				gotCommitted = append(gotCommitted, lastCommitted)
				return tc.start, tc.ok, tc.err
			}, commitBefore)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = services.StartAndAwaitRunning(ctx, partitionReader)
			require.Equal(t, []int64{tc.wantCommitted}, gotCommitted)
			if tc.err != nil {
				require.ErrorIs(t, err, errPick)
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), partitionReader)) })

			// The reader caught up before it was running.
			var offsets []int64
			for len(consumer.recordsChan) > 0 {
				for _, r := range <-consumer.recordsChan {
					offsets = append(offsets, r.Offset)
				}
			}
			require.Equal(t, tc.wantOffsets, offsets)
			// The mock consumer commits nothing: the reader committed the offset before the start one, if
			// asked to, and left the group's commit alone otherwise.
			wantCommit := tc.wantCommit
			if !commitBefore {
				wantCommit = tc.commit
			}
			require.Equal(t, wantCommit, committed())
		})
	}
}
