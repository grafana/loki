package distributor

import (
	"fmt"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/ring"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/kafka"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
	"github.com/grafana/loki/v3/pkg/validation"
)

func TestConfig_ValidateKafkaPartitionRing(t *testing.T) {
	tests := map[string]struct {
		partitionRing string
		kafka         bool
		ingester      bool
		expectedErr   string
	}{
		"the ingesters' ring with ingester writes": {
			partitionRing: KafkaPartitionRingIngester,
			ingester:      true,
		},
		"the ingesters' ring with Kafka and ingester writes": {
			partitionRing: KafkaPartitionRingIngester,
			kafka:         true,
			ingester:      true,
		},
		"the chunk-builders' ring with Kafka writes only": {
			partitionRing: KafkaPartitionRingChunkBuilder,
			kafka:         true,
		},
		"the chunk-builders' ring without Kafka writes": {
			partitionRing: KafkaPartitionRingChunkBuilder,
			ingester:      true,
			expectedErr:   "-distributor.kafka-partition-ring=chunk-builder needs Kafka writes enabled",
		},
		"the chunk-builders' ring with ingester writes": {
			partitionRing: KafkaPartitionRingChunkBuilder,
			kafka:         true,
			ingester:      true,
			expectedErr:   "-distributor.kafka-partition-ring=chunk-builder needs ingester writes disabled",
		},
		"an unknown ring": {
			partitionRing: "pattern-ingester",
			kafka:         true,
			expectedErr:   `invalid -distributor.kafka-partition-ring "pattern-ingester", supported values: ingester, chunk-builder`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var cfg Config
			flagext.DefaultValues(&cfg)
			require.Equal(t, KafkaPartitionRingIngester, cfg.KafkaPartitionRing, "the default keeps today's behaviour")

			cfg.KafkaPartitionRing = tc.partitionRing
			cfg.KafkaEnabled = tc.kafka
			cfg.IngesterEnabled = tc.ingester
			err := cfg.Validate()
			if tc.expectedErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.expectedErr)
		})
	}
}

// TestDistributorPushToKafka_PartitionRing checks that the distributor writes
// only to active partitions, and that with the chunk-builders' ring it routes
// every stream over all of them, as the chunk-builders' ownership checks do,
// whatever the tenant's shard size.
func TestDistributorPushToKafka_PartitionRing(t *testing.T) {
	// Three active partitions, one pending and one inactive.
	desc := ring.NewPartitionRingDesc()
	now := time.Now()
	for id, state := range map[int32]ring.PartitionState{
		0: ring.PartitionActive,
		1: ring.PartitionActive,
		2: ring.PartitionActive,
		3: ring.PartitionPending,
		4: ring.PartitionInactive,
	} {
		desc.AddPartition(id, state, now)
		desc.AddOrUpdateOwner(fmt.Sprintf("owner-%d", id), ring.OwnerActive, id, now)
	}
	partitionRing, err := ring.NewPartitionRing(*desc)
	require.NoError(t, err)
	activePartitions := partitionRing.ActivePartitionIDs()
	require.Len(t, activePartitions, 3)

	tests := map[string]struct {
		partitionRing string
		shardSize     int
		// expectedPartitions is the number of partitions written to.
		expectedPartitions int
		// routesOverWholeRing is whether every stream goes to the active
		// partition for its token in the whole ring.
		routesOverWholeRing bool
	}{
		"the ingesters' ring shuffle-shards the tenant": {
			partitionRing:      KafkaPartitionRingIngester,
			shardSize:          1,
			expectedPartitions: 1,
		},
		"the ingesters' ring without a shard size": {
			partitionRing:       KafkaPartitionRingIngester,
			expectedPartitions:  3,
			routesOverWholeRing: true,
		},
		"the chunk-builders' ring ignores the tenant's shard size": {
			partitionRing:       KafkaPartitionRingChunkBuilder,
			shardSize:           1,
			expectedPartitions:  3,
			routesOverWholeRing: true,
		},
		"the chunk-builders' ring without a shard size": {
			partitionRing:       KafkaPartitionRingChunkBuilder,
			expectedPartitions:  3,
			routesOverWholeRing: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			limits := &validation.Limits{}
			flagext.DefaultValues(limits)
			limits.IngestionPartitionsTenantShardSize = tc.shardSize

			kafkaWriter := &mockKafkaProducer{}
			distributors, _ := prepareButDontStart(t, 1, 1, limits, nil)
			d := distributors[0]
			d.cfg.KafkaEnabled = true
			d.cfg.IngesterEnabled = false
			d.cfg.KafkaPartitionRing = tc.partitionRing
			d.cfg.KafkaConfig.ProducerMaxRecordSizeBytes = 1000
			d.kafkaWriter = kafkaWriter
			d.partitionRing = mockPartitionRingReader{ring: partitionRing}
			startAndWaitRunningDistributors(t, distributors)

			streams := make([]string, 300)
			for i := range streams {
				streams[i] = fmt.Sprintf(`{foo="%d"}`, i)
			}
			_, err := d.Push(ctx, makeWriteRequestWithLabels(10, 64, streams, false, false, false))
			require.NoError(t, err)

			decoder, err := kafka.NewDecoder()
			require.NoError(t, err)
			kafkaWriter.mu.Lock()
			defer kafkaWriter.mu.Unlock()
			require.NotEmpty(t, kafkaWriter.records)

			written := map[int32]struct{}{}
			for _, record := range kafkaWriter.records {
				require.Contains(t, activePartitions, record.Partition, "only active partitions are written to")
				written[record.Partition] = struct{}{}

				if tc.routesOverWholeRing {
					stream, _, err := decoder.Decode(record.Value)
					require.NoError(t, err)
					expected, err := partitionRing.ActivePartitionForKey(lokiring.TokenFor(string(record.Key), stream.Labels))
					require.NoError(t, err)
					require.Equal(t, expected, record.Partition, "stream %s", stream.Labels)
				}
			}
			require.Len(t, written, tc.expectedPartitions)
		})
	}
}
