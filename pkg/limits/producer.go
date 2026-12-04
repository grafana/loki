package limits

import (
	"context"
	"fmt"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/limits/proto"
)

// kafkaProducer allows mocking of certain [kgo.Client] methods in tests.
type kafkaProducer interface {
	Produce(context.Context, *kgo.Record, func(*kgo.Record, error))
}

// producer produces records on the metadata topic. It is how state is
// replicated across zones and recovered following a crash or restart.
type producer struct {
	client kafkaProducer
	// TODO(grobinson): We should remove topic in future, as it should be
	// set in the client.
	topic         string
	numPartitions int
	zone          string
	logger        log.Logger

	produced       prometheus.Counter
	producedFailed prometheus.Counter
}

// newProducer returns a new Sender.
func newProducer(client kafkaProducer, topic string, numPartitions int, zone string, logger log.Logger, reg prometheus.Registerer) *producer {
	return &producer{
		client:        client,
		topic:         topic,
		numPartitions: numPartitions,
		zone:          zone,
		logger:        logger,
		produced: promauto.With(reg).NewCounter(
			prometheus.CounterOpts{
				Name: "loki_ingest_limits_records_produced_total",
				Help: "The total number of produced records, including failures.",
			},
		),
		producedFailed: promauto.With(reg).NewCounter(
			prometheus.CounterOpts{
				Name: "loki_ingest_limits_records_produced_failed_total",
				Help: "The total number of failed produced records.",
			},
		),
	}
}

// Produce encodes the metadata in a [proto.StreamMetadataRecord] record
// and pushes it to the metadata topic. It does not wait for the push to
// complete.
//
// The record is produced to the partition of the tenant, so the state of a
// tenant is replicated and recovered from a single partition.
func (p *producer) Produce(ctx context.Context, tenant string, metadata *proto.StreamMetadata) error {
	return p.ProduceRecord(ctx, &proto.StreamMetadataRecord{
		Tenant:   tenant,
		Metadata: metadata,
	})
}

// ProduceRecord pushes a prepared record to the metadata topic. The zone is
// always set by the producer. It does not wait for the push to complete.
func (p *producer) ProduceRecord(ctx context.Context, rec *proto.StreamMetadataRecord) error {
	rec.Zone = p.zone
	b, err := rec.Marshal()
	if err != nil {
		return fmt.Errorf("failed to marshal proto: %w", err)
	}
	// The stream metadata topic expects a fixed number of partitions,
	// the size of which is determined ahead of time. Tenants are sharded over
	// partitions, so all of the streams of a tenant are in one partition.
	partition := PartitionForTenant(rec.Tenant, p.numPartitions)
	r := kgo.Record{
		Key:       []byte(rec.Tenant),
		Value:     b,
		Topic:     p.topic,
		Partition: partition,
	}
	p.produced.Inc()
	p.client.Produce(context.WithoutCancel(ctx), &r, p.handleProduceErr)
	return nil
}

func (p *producer) handleProduceErr(_ *kgo.Record, err error) {
	if err != nil {
		level.Error(p.logger).Log("msg", "failed to produce record", "err", err.Error())
		p.producedFailed.Inc()
	}
}
