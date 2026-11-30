package chunkbuilder

import (
	"fmt"

	"github.com/go-kit/log"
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

// newPartitionLifecycler returns the lifecycler that registers the
// chunk-builder as the owner of partitionID in the partition ring, as the
// partition ingester's. It creates the KV client from cfg.PartitionRing,
// unless the KV store is a mock.
func newPartitionLifecycler(cfg Config, partitionID int32, reg prometheus.Registerer, logger log.Logger) (*ring.PartitionInstanceLifecycler, error) {
	store := cfg.PartitionRing.KVStore.Mock
	if store == nil {
		var err error
		store, err = kv.NewClient(cfg.PartitionRing.KVStore, ring.GetPartitionRingCodec(), kv.RegistererWithKVName(reg, PartitionRingName+"-lifecycler"), logger)
		if err != nil {
			return nil, fmt.Errorf("creating KV store for the chunk-builder partition ring: %w", err)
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
		return nil, fmt.Errorf("creating the chunk-builder partition ring lifecycler: %w", err)
	}
	return l, nil
}
