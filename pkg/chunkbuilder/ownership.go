package chunkbuilder

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"

	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
)

// An ownership checks which streams the partition ring routes to another
// partition, so that the sweep finalizes their open chunks as not_owned, as
// the ingester's recalculateOwnedStreamsSvc with its partition strategy. It
// checks the streams again only when the active partitions change, and only
// once the chunk-builder's partition is in the ring and not PENDING.
//
// A stream is owned if the ring routes it to this partition: the active
// partition for TokenFor(tenant, labels) over the whole ring, which is the
// key that distributors route a stream by. The chunk-builder enforces no
// limits, so the ring is not shuffle-sharded by tenant, and the writer of the
// chunk-builders' topic must route the same way.
type ownership struct {
	partitionID int32
	ring        ring.PartitionRingReader
	builder     *builder
	logger      log.Logger

	// previousActive holds the active partitions at the last check. Only the
	// timer service's goroutine uses it.
	previousActive []int32
}

// newOwnershipService returns the service that checks the ownership of the
// streams of b every interval, for partitionID in r.
func newOwnershipService(partitionID int32, r ring.PartitionRingReader, b *builder, interval time.Duration, logger log.Logger) services.Service {
	o := &ownership{partitionID: partitionID, ring: r, builder: b, logger: logger}
	return services.NewTimerService(interval, nil, func(context.Context) error {
		o.check()
		return nil
	}, nil).WithName("chunk-builder-ownership")
}

// check flags the streams that the ring routes to another partition, if the
// active partitions changed since the last check. It never fails, as the
// ingester's: it logs errors and retries at the next ring change.
func (o *ownership) check() {
	r := o.ring.PartitionRing()
	if r.PartitionsCount() == 0 {
		level.Error(o.logger).Log("msg", "failed to check ring for changes", "err", ring.ErrEmptyRing)
		return
	}
	// Unlike the ingester's check, wait while the partition is missing or
	// PENDING: the ring routes no stream to it then, so every stream would
	// count as not owned and lose its open chunk early, for example while the
	// ring is recreated after every chunk-builder restarted. previousActive
	// stays as it was, so the switch of the partition to ACTIVE is a change.
	if !slices.Contains(r.PartitionIDs(), o.partitionID) || slices.Contains(r.PendingPartitionIDs(), o.partitionID) {
		level.Debug(o.logger).Log("msg", "the partition is missing from the ring or pending, skipping the owned streams check")
		return
	}
	active := r.ActivePartitionIDs()
	changed := !slices.Equal(o.previousActive, active)
	o.previousActive = active
	if !changed {
		level.Debug(o.logger).Log("msg", "ring is not changed, skipping the owned streams check")
		return
	}

	level.Info(o.logger).Log("msg", "detected ring changes, re-evaluating streams ownership", "active_partitions", len(active))
	start := time.Now()
	defer func() {
		o.builder.metrics.ownershipCheckDuration.Observe(time.Since(start).Seconds())
	}()
	for _, t := range o.builder.tenantList() {
		err := o.builder.updateOwnership(t, func(s *stream) (bool, error) {
			partition, err := r.ActivePartitionForKey(lokiring.TokenFor(t.id, s.labels.String()))
			if err != nil {
				return false, fmt.Errorf("failed to find active partition for stream: %w", err)
			}
			return partition == o.partitionID, nil
		})
		if err != nil {
			level.Error(o.logger).Log("msg", "failed to re-evaluate streams ownership", "tenant", t.id, "err", err)
		}
	}
}
