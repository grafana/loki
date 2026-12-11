package distributor

import (
	"math"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/util/constants"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
)

// shardStreams shards the accepted streams, each with its policy's shard-streams config: time
// sharding first, where it applies, then sharding by the rate the local rate store measures. Every
// accepted stream comes back as at least one stream. Side effects: rate sharding a stream advances
// its shard rotation by the number of shards it produces, and time sharding sorts each scope's
// entries by timestamp in place, even when it then does not time-shard.
func (d *Distributor) shardStreams(tenantID string, now time.Time, accepted []acceptedStream) []KeyedStream {
	logger := util_log.WithUserID(tenantID, d.logger)
	streams := make([]KeyedStream, 0, len(accepted))
	for _, a := range accepted {
		shardStreamsCfg, _ := d.validator.PolicyShardStreams(tenantID, a.policy)

		// Backfill streams implement time sharding on the client side (via the
		// constants.BackfillShardLabel), so Loki's own time sharding is disabled for them to avoid
		// exploding stream cardinality. Rate-based sharding still applies.
		if shardStreamsCfg.TimeShardingEnabled && !a.lbs.Has(constants.BackfillLabel) {
			ignoreRecentFrom := now.Add(-shardStreamsCfg.TimeShardingIgnoreRecent)
			if timeShards, sharded := timeShardNested(a.stream, a.lbs, d.ingesterCfg.MaxChunkAge/2, ignoreRecentFrom); sharded {
				for _, ts := range timeShards {
					streams = d.appendRateShards(logger, streams, ts.stream, ts.lbls, ts.expandedSize, tenantID, a.policy, shardStreamsCfg)
				}
				continue
			}
		}

		streams = d.appendRateShards(logger, streams, a.stream, a.lbs, a.stats.expandedSize, tenantID, a.policy, shardStreamsCfg)
	}
	return streams
}

// appendRateShards appends stream to streams, sharded by its rate if sharding is enabled for it. It
// appends at least one stream.
func (d *Distributor) appendRateShards(logger log.Logger, streams []KeyedStream, stream logproto.InternalStreamAdapter, lbls labels.Labels, pushSize int, tenantID string, policy string, shardStreamsCfg shardstreams.Config) []KeyedStream {
	if !shardStreamsCfg.Enabled {
		return append(streams, unshardedStream(stream, tenantID, policy))
	}
	return append(streams, d.shardStream(logger, stream, lbls, pushSize, tenantID, policy, shardStreamsCfg)...)
}

// shardStream shards (divides) the given stream into N smaller streams, where
// N is the sharding size for the given stream. shardStream returns the smaller
// streams and their associated keys for hashing to ingesters. Entry count and
// packing can leave fewer streams than N, but it always returns at least one:
// a stream that is not sharded is returned whole.
func (d *Distributor) shardStream(logger log.Logger, stream logproto.InternalStreamAdapter, lbls labels.Labels, pushSize int, tenantID string, policy string, shardStreamsCfg shardstreams.Config) []KeyedStream {
	// Shards are chosen from the bytes this distributor has received for the
	// stream in the current hour, not from the rate store. The rate store is
	// kept running, and shardCountFor still exists, but neither is used here.
	shard := d.byteShardTracker.Record(tenantID, stream.Hash, pushSize)
	if shard == 0 {
		return []KeyedStream{unshardedStream(stream, tenantID, policy)}
	}

	d.m.streamShardCount.Inc()
	if shardStreamsCfg.LoggingEnabled {
		level.Info(logger).Log("msg", "sharding request", "stream", stream.Labels, "shard", shard)
	}

	// The whole push goes to a single shard.
	shards := []logproto.InternalStreamAdapter{stream}
	labelShards(shards, lbls, shard+1, shard)
	return []KeyedStream{{
		HashKey:        lokiring.TokenFor(tenantID, shards[0].Labels),
		HashKeyNoShard: stream.Hash,
		Stream:         shards[0],
		Policy:         policy,
	}}
}

// unshardedStream returns stream as a single KeyedStream, keyed by its own labels.
func unshardedStream(stream logproto.InternalStreamAdapter, tenantID string, policy string) KeyedStream {
	return KeyedStream{
		HashKey:        lokiring.TokenFor(tenantID, stream.Labels),
		HashKeyNoShard: stream.Hash,
		Stream:         stream,
		Policy:         policy,
	}
}

// divideEntriesBetweenShards divides stream's entries between totalShards shards, or fewer when the
// stream has fewer entries or packing fills fewer, and advances the stream's shard rotation by the
// number of shards it uses. It always returns at least one stream, so that no stream is lost: a
// stream it cannot divide, because totalShards is not positive or the stream has no entries, is
// returned whole, and the rotation does not advance.
func (d *Distributor) divideEntriesBetweenShards(tenantID string, lbls labels.Labels, totalShards int, shardStreamsCfg shardstreams.Config, stream logproto.InternalStreamAdapter, policy string, pushSize int) []KeyedStream {
	if totalShards <= 0 {
		level.Error(d.logger).Log("msg", "attempt to create shard with zeroed total shards", "org_id", tenantID, "stream", stream.Labels, "entries_len", stream.EntryCount())
		return []KeyedStream{unshardedStream(stream, tenantID, policy)}
	}

	var shards []logproto.InternalStreamAdapter
	packing := d.cfg.PackStreams && shardStreamsCfg.DesiredRate > 0
	if packing {
		shards = packNested(stream, totalShards, pushSize, uint64(shardStreamsCfg.DesiredRate))
	} else {
		shards = shardNested(stream, totalShards)
	}
	if len(shards) == 0 {
		return []KeyedStream{unshardedStream(stream, tenantID, policy)}
	}
	start := d.shardTracker.Reserve(tenantID, stream.Hash, totalShards, len(shards), packing)
	labelShards(shards, lbls, totalShards, start)

	derivedStreams := make([]KeyedStream, 0, len(shards))
	for i := range shards {
		derivedStreams = append(derivedStreams, KeyedStream{
			HashKey:        lokiring.TokenFor(tenantID, shards[i].Labels),
			HashKeyNoShard: stream.Hash,
			Stream:         shards[i],
			Policy:         policy,
		})

		if shardStreamsCfg.LoggingEnabled {
			level.Info(d.logger).Log("msg", "stream derived from sharding", "src-stream", stream.Labels, "derived-stream", shards[i].Labels)
		}
	}

	return derivedStreams
}

// shardCountFor returns the right number of shards to be used by the given stream.
//
// It first checks if the number of shards is present in the shard store. If it isn't it will calculate it
// based on the rate stored in the rate store and will store the new evaluated number of shards.
//
// desiredRate is expected to be given in bytes.
func (d *Distributor) shardCountFor(logger log.Logger, stream logproto.InternalStreamAdapter, pushSize int, tenantID string, streamShardcfg shardstreams.Config) int {
	if streamShardcfg.DesiredRate.Val() <= 0 {
		if streamShardcfg.LoggingEnabled {
			level.Error(logger).Log("msg", "invalid desired rate", "stream", stream.Labels, "desired_rate", streamShardcfg.DesiredRate.String())
		}
		return 1
	}

	rate, pushRate := d.rateStore.RateFor(tenantID, stream.Hash)
	if pushRate == 0 {
		// first push, don't shard until the rate is understood
		return 1
	}

	if pushRate > 1 {
		// High throughput. Let stream sharding do its job and
		// don't attempt to amortize the push size over the
		// real rate
		pushRate = 1
	}

	n, capped := calculateShards(rate, int(float64(pushSize)*pushRate), streamShardcfg.DesiredRate.Val(), streamShardcfg.MaxShardCount)
	if capped {
		d.m.rateStoreMaxShardsLimited.WithLabelValues(tenantID).Inc()
	}
	return n
}

func calculateShards(rate int64, pushSize, desiredRate, maxShardCount int) (n int, capped bool) {
	shards := float64(rate+int64(pushSize)) / float64(desiredRate)
	if shards <= 1 {
		return 1, false
	}
	n = int(math.Ceil(shards))
	if maxShardCount > 0 && n > maxShardCount {
		n = maxShardCount
		capped = true
	}
	n = max(n, 1) // minimum number of shards is 1
	return
}
