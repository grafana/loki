package limits

import (
	"context"
	"errors"
	"testing"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/limits/proto"
)

func TestProducer_Produce(t *testing.T) {
	kafka := mockKafka{}
	p := newProducer(&kafka, "topic", 1, "zone1", log.NewNopLogger(), prometheus.NewRegistry())
	// Record should be produced.
	metadata := &proto.StreamMetadata{
		StreamHash: 0x1,
		TotalSize:  100,
	}
	ctx := context.Background()
	require.NoError(t, p.Produce(ctx, "tenant", metadata))
	expectedMetadataRecord := proto.StreamMetadataRecord{
		Zone:     "zone1",
		Tenant:   "tenant",
		Metadata: metadata,
	}
	b, err := expectedMetadataRecord.Marshal()
	require.NoError(t, err)
	expectedRecords := []*kgo.Record{{
		Topic: "topic",
		Key:   []byte("tenant"),
		Value: b,
	}}
	require.Equal(t, expectedRecords, kafka.produced)
	// Record should fail to be produced.
	kafka.produced = []*kgo.Record{}
	kafka.produceFailer = func(_ *kgo.Record) error {
		return errors.New("failed to produce record")
	}
	require.NoError(t, p.Produce(ctx, "tenant", metadata))
	require.Equal(t, []*kgo.Record{}, kafka.produced)
}

func TestProducer_ProduceRecord(t *testing.T) {
	kafka := mockKafka{}
	p := newProducer(&kafka, "topic", 2, "zone1", log.NewNopLogger(), prometheus.NewRegistry())
	rec := proto.StreamMetadataRecord{
		// Zone is expected to be overwritten with the producer's zone.
		Zone:   "zone2",
		Tenant: "tenant",
		Metadata: &proto.StreamMetadata{
			StreamHash: 0x1,
			TotalSize:  100,
		},
		ShardRateBucket: &proto.ShardRateBucket{
			BucketStart: 100,
			Size_:       200,
			Pushes:      2,
		},
		ShardCount: 3,
	}
	require.NoError(t, p.ProduceRecord(context.Background(), &rec))
	require.Equal(t, "zone1", rec.Zone)
	b, err := rec.Marshal()
	require.NoError(t, err)
	expectedRecords := []*kgo.Record{{
		Topic: "topic",
		Key:   []byte("tenant"),
		Value: b,
		// 0x1 mod 2 partitions.
		Partition: 1,
	}}
	require.Equal(t, expectedRecords, kafka.produced)
}

func TestProducer_Produce_PartitionsByTenant(t *testing.T) {
	kafka := mockKafka{}
	const numPartitions = 16
	p := newProducer(&kafka, "topic", numPartitions, "zone1", log.NewNopLogger(), prometheus.NewRegistry())
	// Streams with different hashes of the same tenant must be produced to
	// the same partition, the one of the tenant.
	for hash := uint64(0); hash < 32; hash++ {
		require.NoError(t, p.Produce(context.Background(), "tenant", &proto.StreamMetadata{StreamHash: hash, TotalSize: 100}))
	}
	require.Len(t, kafka.produced, 32)
	expected := PartitionForTenant("tenant", numPartitions)
	for _, rec := range kafka.produced {
		require.Equal(t, expected, rec.Partition)
	}
}
