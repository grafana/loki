package chunkbuilder

import (
	"context"
	"fmt"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/backoff"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/ring"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	// PartitionRingName is the name of the chunk-builders' partition ring, in
	// its metrics and logs.
	PartitionRingName = "chunk-builder-partitions"
	// PartitionRingKey is the key of the chunk-builders' partition ring in
	// the KV store. It is not the key of the ingesters' partition ring, so the
	// two rings never mix.
	PartitionRingKey = "chunk-builder-partitions-key"
)

// ownerCheckTimeout bounds the reads of the partition ring that check a
// prepared stop removed the owner.
const ownerCheckTimeout = 10 * time.Second

// ownerCheckBackoff paces the reads of the partition ring that check a
// prepared stop removed the owner.
var ownerCheckBackoff = backoff.Config{MinBackoff: 100 * time.Millisecond, MaxBackoff: time.Second}

// newPartitionLifecycler returns the lifecycler that registers the
// chunk-builder as the owner of partitionID in the partition ring, as the
// partition ingester's, and its KV client. It creates the client from
// cfg.PartitionRing, unless the KV store is a mock.
func newPartitionLifecycler(cfg Config, partitionID int32, reg prometheus.Registerer, logger log.Logger) (*ring.PartitionInstanceLifecycler, kv.Client, error) {
	store := cfg.PartitionRing.KVStore.Mock
	if store == nil {
		var err error
		store, err = kv.NewClient(cfg.PartitionRing.KVStore, ring.GetPartitionRingCodec(), kv.RegistererWithKVName(reg, PartitionRingName+"-lifecycler"), logger)
		if err != nil {
			return nil, nil, fmt.Errorf("creating KV store for the chunk-builder partition ring: %w", err)
		}
	}
	lifecyclerCfg := cfg.PartitionRing.ToLifecyclerConfig(partitionID, cfg.InstanceID)
	if cfg.lifecyclerPollingInterval > 0 {
		lifecyclerCfg.PollingInterval = cfg.lifecyclerPollingInterval
	}
	l, err := ring.NewPartitionInstanceLifecycler(
		lifecyclerCfg,
		PartitionRingName,
		PartitionRingKey,
		store,
		logger,
		prometheus.WrapRegistererWithPrefix("loki_", reg),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the chunk-builder partition ring lifecycler: %w", err)
	}
	return l, store, nil
}

// checkOwnerRemoved returns an error unless the partition ring in store shows
// no owner with ownerID before ctx ends. The lifecycler logs a failure to
// remove its owner on shutdown but stops cleanly, so a prepared stop checks
// the ring itself. It reads the ring again until the owner is gone, since a
// KV store may serve stale reads, as consul does by default, and show the
// owner after the update that removed it.
func checkOwnerRemoved(ctx context.Context, store kv.Client, ownerID string, partitionID int32) error {
	b := backoff.New(ctx, ownerCheckBackoff)
	for {
		err := ownerGone(ctx, store, ownerID, partitionID)
		if err == nil {
			return nil
		}
		b.Wait()
		if !b.Ongoing() {
			return err
		}
	}
}

// ownerGone returns an error unless the partition ring in store has no owner
// with ownerID.
func ownerGone(ctx context.Context, store kv.Client, ownerID string, partitionID int32) error {
	v, err := store.Get(ctx, PartitionRingKey)
	if err != nil {
		return fmt.Errorf("failed to check that the owner %s of partition %d left the partition ring: %w", ownerID, partitionID, err)
	}
	if ring.GetOrCreatePartitionRingDesc(v).HasOwner(ownerID) {
		return fmt.Errorf("the owner %s of partition %d is still in the partition ring", ownerID, partitionID)
	}
	return nil
}

// removeOwner removes the owner with ownerID from the partition ring in
// store, as the lifecycler does when it stops after prepare-shutdown.
func removeOwner(ctx context.Context, store kv.Client, ownerID string) error {
	return store.CAS(ctx, PartitionRingKey, func(in any) (any, bool, error) {
		desc := ring.GetOrCreatePartitionRingDesc(in)
		if !desc.RemoveOwner(ownerID) {
			return nil, false, nil
		}
		return desc, true, nil
	})
}
