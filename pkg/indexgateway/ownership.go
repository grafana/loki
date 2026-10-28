package indexgateway

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"path"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/ring"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/storage"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

// IndexOwnersRead skips JOINING owners so existing replicas keep serving during preload.
var IndexOwnersRead = ring.NewOp([]ring.InstanceState{ring.ACTIVE}, func(s ring.InstanceState) bool {
	return s != ring.ACTIVE
})

// PerIndexOwnershipConfig configures index shard ownership and preload.
type PerIndexOwnershipConfig struct {
	Enabled                  bool          `yaml:"enabled" category:"experimental"`
	WaitStabilityMinDuration time.Duration `yaml:"wait_stability_min_duration" category:"experimental"`
	WaitStabilityMaxDuration time.Duration `yaml:"wait_stability_max_duration" category:"experimental"`
	PreloadTimeout           time.Duration `yaml:"preload_timeout" category:"experimental"`
	RingCheckPeriod          time.Duration `yaml:"ring_check_period" category:"experimental"`
}

// RegisterFlagsWithPrefix registers flags.
func (cfg *PerIndexOwnershipConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&cfg.Enabled, prefix+"enabled", false,
		"Experimental. For schema periods with a sharded_path_prefix, give each (tenant, table) index -replication-factor owners in the index gateway ring. Gateways preload the indexes they own after joining the ring and before becoming ACTIVE. Clients route requests for those periods to the table owners. Requires -index-gateway.mode=ring.")
	f.DurationVar(&cfg.WaitStabilityMinDuration, prefix+"wait-stability-min-duration", 0,
		"Experimental. Minimum time the ring must be stable before the index gateway preloads its owned indexes. Set it when many index gateways join at once, such as when the ring is created or scaled up, so that each one preloads what it owns once every new instance has registered its tokens. 0 disables the wait.")
	f.DurationVar(&cfg.WaitStabilityMaxDuration, prefix+"wait-stability-max-duration", 5*time.Minute,
		"Experimental. Maximum time to wait for the ring to be stable before preloading anyway. Only used when -index-gateway.per-index-ownership.wait-stability-min-duration is greater than 0.")
	f.DurationVar(&cfg.PreloadTimeout, prefix+"preload-timeout", 30*time.Minute,
		"Experimental. Maximum time to preload owned indexes before becoming ACTIVE anyway. Indexes not loaded by then are loaded by the periodic query readiness loop. 0 means no timeout.")
	cfg.registerReconcileFlags(prefix, f)
}

// Validate validates the config.
func (cfg *PerIndexOwnershipConfig) Validate(mode Mode) error {
	if !cfg.Enabled {
		return nil
	}
	if mode != RingMode {
		return errors.New("index-gateway.per-index-ownership.enabled requires index-gateway.mode=ring")
	}
	if cfg.WaitStabilityMinDuration < 0 || cfg.WaitStabilityMaxDuration < 0 || cfg.PreloadTimeout < 0 || cfg.RingCheckPeriod < 0 {
		return errors.New("index-gateway.per-index-ownership durations must not be negative")
	}
	if cfg.WaitStabilityMinDuration > 0 && cfg.WaitStabilityMaxDuration < cfg.WaitStabilityMinDuration {
		return errors.New("index-gateway.per-index-ownership.wait-stability-max-duration must be at least wait-stability-min-duration")
	}
	return nil
}

// WholeIndexShard represents an unsplit index.
var WholeIndexShard = index.NewShard(0, 1)

// IndexOwnershipKey returns the ring key for tenant/table/shard.
func IndexOwnershipKey(tenant, table string, shard index.ShardAnnotation) uint32 {
	if shard.Of < 2 {
		shard = WholeIndexShard
	}
	d := xxhash.New()
	_, _ = d.WriteString(tenant)
	_, _ = d.WriteString("/")
	_, _ = d.WriteString(table)
	_, _ = d.WriteString("/")
	_, _ = d.WriteString(shard.String())
	return uint32(d.Sum64())
}

// IndexShards lists the shards for factor k, treating 0 and 1 as unsplit.
func IndexShards(k int) []index.ShardAnnotation {
	if k < 2 {
		return []index.ShardAnnotation{WholeIndexShard}
	}
	shards := make([]index.ShardAnnotation, 0, k)
	for x := range k {
		shards = append(shards, index.NewShard(uint32(x), uint32(k)))
	}
	return shards
}

// rangesOverlap treats MaxUint64 as the inclusive upper bound.
func rangesOverlap(aFrom, aThrough, bFrom, bThrough model.Fingerprint) bool {
	return index.FingerprintRangesOverlap(aFrom, aThrough, bFrom, bThrough)
}

// ShardsOverlapping returns shards intersecting [from, through) in fingerprint order.
func ShardsOverlapping(k int, from, through model.Fingerprint) []index.ShardAnnotation {
	var overlapping []index.ShardAnnotation
	for _, shard := range IndexShards(k) {
		sFrom, sThrough := shard.GetFromThrough()
		if rangesOverlap(sFrom, sThrough, from, through) {
			overlapping = append(overlapping, shard)
		}
	}
	return overlapping
}

// IndexFileFingerprintBounds reads a TSDB shard suffix. Other files span the full range.
func IndexFileFingerprintBounds(name string) (model.Fingerprint, model.Fingerprint) {
	name = strings.TrimSuffix(path.Base(name), ".gz")
	trimmed := strings.TrimSuffix(name, ".tsdb")
	if trimmed == name {
		return 0, model.Fingerprint(math.MaxUint64)
	}
	suffix := trimmed[strings.LastIndex(trimmed, "-")+1:]
	shard, err := index.ParseShardString(suffix)
	if err != nil {
		return 0, model.Fingerprint(math.MaxUint64)
	}
	return shard.GetFromThrough()
}

// IndexOwnership resolves shard owners on the full gateway ring.
type IndexOwnership struct {
	r ring.ReadRing
}

// NewIndexOwnership uses r to resolve shard owners.
func NewIndexOwnership(r ring.ReadRing) *IndexOwnership {
	return &IndexOwnership{r: r}
}

// Owners returns a shard's replica set for op.
func (o *IndexOwnership) Owners(tenant, table string, shard index.ShardAnnotation, op ring.Operation) (ring.ReplicationSet, error) {
	bufDescs, bufHosts, bufZones := ring.MakeBuffersForGet()
	return o.r.Get(IndexOwnershipKey(tenant, table, shard), op, bufDescs, bufHosts, bufZones)
}

// Owns reports whether instanceAddr is among the shard's owners.
func (o *IndexOwnership) Owns(instanceAddr, tenant, table string, shard index.ShardAnnotation, op ring.Operation) (bool, error) {
	rs, err := o.Owners(tenant, table, shard, op)
	if err != nil {
		return false, err
	}
	return rs.Includes(instanceAddr), nil
}

// OwnedShards returns the shards assigned to instanceAddr.
func (o *IndexOwnership) OwnedShards(instanceAddr, tenant, table string, k int, op ring.Operation) ([]index.ShardAnnotation, error) {
	var owned []index.ShardAnnotation
	for _, shard := range IndexShards(k) {
		ok, err := o.Owns(instanceAddr, tenant, table, shard, op)
		if err != nil {
			return nil, err
		}
		if ok {
			owned = append(owned, shard)
		}
	}
	return owned, nil
}

// IndexOwnershipFilter selects indexes to keep on a gateway.
type IndexOwnershipFilter struct {
	ownership    *IndexOwnership
	r            ring.ReadRing
	instanceAddr string
	tables       config.TableRanges
	limits       ShardedIndexLimits
}

// ShardedIndexLimits provides the per-tenant shard factor.
type ShardedIndexLimits interface {
	TSDBShardedIndexShardFactor(userID string) int
}

// NewIndexOwnershipFilter returns a filter for the instance at instanceAddr.
func NewIndexOwnershipFilter(r ring.ReadRing, instanceAddr string, tables config.TableRanges, limits ShardedIndexLimits) *IndexOwnershipFilter {
	return &IndexOwnershipFilter{ownership: NewIndexOwnership(r), r: r, instanceAddr: instanceAddr, tables: tables, limits: limits}
}

func (f *IndexOwnershipFilter) shardFactor(table, tenant string) int {
	n, err := config.ExtractTableNumberFromName(table)
	if err != nil {
		return 1
	}
	if p := f.tables.ConfigForTableNumber(n); p != nil && p.IndexTables.ShardedPathPrefix != "" {
		return f.limits.TSDBShardedIndexShardFactor(tenant)
	}
	return 1
}

// Fail if the gateway dropped out of the ring to avoid treating every shard as unowned.
func (f *IndexOwnershipFilter) instanceStateForSync() (ring.InstanceState, error) {
	set, err := f.r.GetAllHealthy(IndexesSync)
	if err != nil {
		return 0, err
	}
	for _, instance := range set.Instances {
		if instance.Addr == f.instanceAddr {
			return instance.State, nil
		}
	}
	return 0, errGatewayUnhealthy
}

// FilterFiles keeps files that overlap shards this gateway loads or serves.
func (f *IndexOwnershipFilter) FilterFiles(table, tenantID string, files []storage.IndexFile) ([]storage.IndexFile, error) {
	state, err := f.instanceStateForSync()
	if err != nil {
		return nil, err
	}

	k := f.shardFactor(table, tenantID)
	owned, err := f.ownership.OwnedShards(f.instanceAddr, tenantID, table, k, IndexesSync)
	if err != nil {
		return nil, err
	}
	// On cold start there may be no ACTIVE gateways to look up for reads.
	if state == ring.ACTIVE {
		serving, err := f.ownership.OwnedShards(f.instanceAddr, tenantID, table, k, IndexOwnersRead)
		if err != nil {
			return nil, err
		}
		owned = append(owned, serving...)
	}
	if len(owned) == 0 {
		return nil, nil
	}

	kept := make([]storage.IndexFile, 0, len(files))
	for _, file := range files {
		fileFrom, fileThrough := IndexFileFingerprintBounds(file.Name)
		for _, shard := range owned {
			sFrom, sThrough := shard.GetFromThrough()
			if rangesOverlap(fileFrom, fileThrough, sFrom, sThrough) {
				kept = append(kept, file)
				break
			}
		}
	}
	return kept, nil
}

// Phases and statuses of the owned index preload, as observed by
// loki_index_gateway_owned_index_preload_duration_seconds.
const (
	preloadPhaseWaitStability = "wait_stability"
	preloadPhasePreload       = "preload"

	preloadStatusSuccess  = "success"
	preloadStatusTimeout  = "timeout"
	preloadStatusError    = "error"
	preloadStatusCanceled = "canceled"
)

// preload waits for the ring to be stable, if configured, then loads the
// indexes this gateway owns. If the ring does not settle before the preload
// timeout, it logs and returns nil so the gateway still becomes ACTIVE. Any
// other error fails startup.
func (w *IndexOwnershipWatcher) preload(ctx context.Context) error {
	if w.cfg.WaitStabilityMinDuration > 0 {
		level.Info(w.logger).Log("msg", "waiting for the index gateway ring to be stable before preloading", "min_duration", w.cfg.WaitStabilityMinDuration, "max_duration", w.cfg.WaitStabilityMaxDuration)
		start := time.Now()
		err := ring.WaitRingTokensStability(ctx, w.r, IndexesSync, w.cfg.WaitStabilityMinDuration, w.cfg.WaitStabilityMaxDuration)
		switch {
		case err == nil:
			w.preloadDuration.WithLabelValues(preloadPhaseWaitStability, preloadStatusSuccess).Observe(time.Since(start).Seconds())
			level.Info(w.logger).Log("msg", "index gateway ring is stable", "waited", time.Since(start))
		case ctx.Err() != nil:
			w.preloadDuration.WithLabelValues(preloadPhaseWaitStability, preloadStatusCanceled).Observe(time.Since(start).Seconds())
			return ctx.Err()
		default:
			w.preloadDuration.WithLabelValues(preloadPhaseWaitStability, preloadStatusTimeout).Observe(time.Since(start).Seconds())
			level.Warn(w.logger).Log("msg", "index gateway ring is not stable, preloading anyway", "waited", time.Since(start), "err", err)
		}
	}

	preloadCtx := ctx
	if w.cfg.PreloadTimeout > 0 {
		var cancel context.CancelFunc
		preloadCtx, cancel = context.WithTimeout(ctx, w.cfg.PreloadTimeout)
		defer cancel()
	}

	level.Info(w.logger).Log("msg", "preloading owned indexes")
	start := time.Now()
	err := w.store.EnsureQueryReadiness(preloadCtx)
	switch {
	case err == nil:
		w.preloadDuration.WithLabelValues(preloadPhasePreload, preloadStatusSuccess).Observe(time.Since(start).Seconds())
		level.Info(w.logger).Log("msg", "preloaded owned indexes", "duration", time.Since(start))
		return nil
	case ctx.Err() != nil:
		w.preloadDuration.WithLabelValues(preloadPhasePreload, preloadStatusCanceled).Observe(time.Since(start).Seconds())
		return ctx.Err()
	case preloadCtx.Err() != nil:
		w.preloadDuration.WithLabelValues(preloadPhasePreload, preloadStatusTimeout).Observe(time.Since(start).Seconds())
		level.Warn(w.logger).Log("msg", "preloading owned indexes timed out, becoming ACTIVE anyway", "duration", time.Since(start), "timeout", w.cfg.PreloadTimeout, "err", err)
		return nil
	default:
		w.preloadDuration.WithLabelValues(preloadPhasePreload, preloadStatusError).Observe(time.Since(start).Seconds())
		return fmt.Errorf("preload owned indexes: %w", err)
	}
}
