package indexgateway

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/tenant"
	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/astmapper"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/index/seriesvolume"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

// tablePart is the part of a request that reads one index table.
type tablePart struct {
	Table         string
	From, Through model.Time
}

// splitByTable splits [from, through] into one part per index table of
// tableRange that the index gateway reads to answer it, clipped to the table.
// As through is inclusive, a through exactly at midnight yields a part
// [through, through] for the table starting at that midnight.
func splitByTable(from, through model.Time, tableRange config.TableRange) []tablePart {
	var parts []tablePart
	for _, table := range (config.TableRanges{tableRange}).IndexTablesFor(from, through) {
		parts = append(parts, tablePart{
			Table:   table.Name,
			From:    max(from, table.Start),
			Through: min(through, table.End),
		})
	}
	return parts
}

// perIndex reports whether the client routes to table owners for its schema period.
func (i *ClientConfig) perIndex() bool {
	p := i.TableRange.PeriodConfig
	return i.Mode == RingMode && i.PerIndexOwnership && p != nil && p.IndexTables.ShardedPathPrefix != ""
}

func (s *GatewayClient) shardFactor(tenantID string) int {
	return s.limits.TSDBShardedIndexShardFactor(tenantID)
}

type requestPart struct {
	tablePart
	Shard    index.ShardAnnotation
	Matchers string
}

func parseFanOutMatchers(rawMatchers string, validate bool) ([]*labels.Matcher, *logql.Shard, error) {
	matchers, err := syntax.ParseMatchers(rawMatchers, validate)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range matchers {
		if m.Name != astmapper.ShardLabel || m.Type != labels.MatchEqual {
			continue
		}
		shard, _, err := logql.ParseShard(m.Value)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid %s matcher: %w", m.Name, err)
		}
		if shard.Bounded != nil {
			if bounds := shard.Bounded.Bounds; bounds.Min > bounds.Max {
				return nil, nil, fmt.Errorf("invalid %s matcher: minimum fingerprint %d exceeds maximum %d", m.Name, bounds.Min, bounds.Max)
			}
		} else {
			// LogQL accepts legacy shards that TSDB cannot route.
			if _, err := index.ParseShardString(m.Value); err != nil {
				return nil, nil, fmt.Errorf("invalid %s matcher: %w", m.Name, err)
			}
		}
		return matchers, &shard, nil
	}
	return matchers, nil, nil
}

func (s *GatewayClient) shardsFor(tenantID string, filter *logql.Shard) []index.ShardAnnotation {
	k := s.shardFactor(tenantID)
	if filter == nil {
		return IndexShards(k)
	}
	from, through := filter.GetFromThrough()
	return ShardsOverlapping(k, from, through)
}

func (s *GatewayClient) indexOwnerAddrs(tenantID, table string, shard index.ShardAnnotation) ([]string, error) {
	rs, err := s.ownership.Owners(tenantID, table, shard, IndexOwnersRead)
	if err != nil {
		return nil, errors.Wrapf(err, "index gateway get owners of table %s shard %s", table, shard)
	}
	addrs := dedupe(rs.GetAddresses())
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no index gateway instances own table %s shard %s for tenant %s", table, shard, tenantID)
	}
	return addrs, nil
}

// doOnIndexOwners requires the caller to reserve an RPC slot.
func (s *GatewayClient) doOnIndexOwners(
	tenantID, table string,
	shard index.ShardAnnotation,
	maxRetries int,
	callback func(client logproto.IndexGatewayClient) error,
) error {
	addrs, err := s.indexOwnerAddrs(tenantID, table, shard)
	if err != nil {
		level.Error(s.logger).Log("msg", "failed to find index gateway owners", "tenant", tenantID, "table", table, "shard", shard, "err", err)
		return err
	}
	return s.tryAddrs(tenantID, addrs, maxRetries, callback)
}

type fanOutRequest struct {
	op               string
	from, through    model.Time
	rawMatchers      string
	validateMatchers bool
	narrowByShard    bool
}

// fanOut returns results in table and shard order. A false second result tells
// the caller to use per-tenant routing.
func fanOut[T any](
	ctx context.Context,
	s *GatewayClient,
	req fanOutRequest,
	call func(ctx context.Context, client logproto.IndexGatewayClient, part requestPart) (T, error),
) ([]T, bool, error) {
	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return nil, true, errors.Wrap(err, "index gateway client get tenant ID")
	}
	op, from, through := req.op, req.from, req.through

	tables := splitByTable(from, through, s.cfg.TableRange)
	if len(tables) == 0 {
		return nil, false, nil
	}
	parsedMatchers, filter, err := parseFanOutMatchers(req.rawMatchers, req.validateMatchers)
	if err != nil {
		return nil, true, err
	}
	shards := s.shardsFor(tenantID, filter)
	if len(shards) == 0 {
		return nil, true, errors.New("request fingerprint range overlaps no index shards")
	}

	partCount := len(tables) * len(shards)
	s.fanoutMetrics.requestTables.WithLabelValues(op).Observe(float64(len(tables)))
	s.fanoutMetrics.requestParts.WithLabelValues(op).Observe(float64(partCount))
	if n := len(tables); n > 1 && tables[n-1].From == through && tables[n-1].Through == through {
		s.fanoutMetrics.boundaryParts.WithLabelValues(op).Inc()
	}

	want := min(partCount, s.cfg.PerIndexMaxConcurrentParts)
	slots, err := s.inFlight.reserve(ctx, want)
	if err != nil {
		return nil, true, mapInFlightGateError(err)
	}
	defer s.inFlight.release(slots)
	if slots < want {
		s.fanoutMetrics.concurrencyLimitedRequests.Inc()
		defer s.fanoutMetrics.concurrencyLimitedRequests.Dec()
	}

	if partCount == 1 {
		// Preserve the original range if table lookup clipped it.
		tables[0].From, tables[0].Through = from, through
	}
	matchersByShard := make([]string, len(shards))
	for i, shard := range shards {
		if req.narrowByShard && shard.Of > 1 {
			matchersByShard[i] = narrowMatchers(parsedMatchers, filter, shard)
		} else {
			matchersByShard[i] = req.rawMatchers
		}
	}
	parts := make([]requestPart, 0, partCount)
	for _, table := range tables {
		for i, shard := range shards {
			parts = append(parts, requestPart{tablePart: table, Shard: shard, Matchers: matchersByShard[i]})
		}
	}

	results := make([]T, partCount)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(slots)
	for i, p := range parts {
		g.Go(func() error {
			// Don't start parts once another one has failed.
			if err := gctx.Err(); err != nil {
				return err
			}
			return s.doOnIndexOwners(tenantID, p.Table, p.Shard, s.cfg.MaxRetries, func(client logproto.IndexGatewayClient) error {
				r, err := call(gctx, client, p)
				if err != nil {
					return err
				}
				// Only keep the result of a successful attempt.
				results[i] = r
				return nil
			})
		})
	}
	if err := g.Wait(); err != nil {
		return nil, true, err
	}
	return results, true, nil
}

// narrowMatchers avoids double-counting when gateways hold overlapping indexes.
func narrowMatchers(matchers []*labels.Matcher, filter *logql.Shard, shard index.ShardAnnotation) string {
	narrowed := shard.String()
	if filter != nil {
		if filter.PowerOfTwo != nil {
			// Overlapping power-of-two shards are nested.
			if filter.PowerOfTwo.Of > shard.Of {
				narrowed = filter.PowerOfTwo.String()
			}
		} else {
			shardMin, shardMax := shard.GetFromThrough()
			if shardMax != math.MaxUint64 {
				shardMax-- // Convert to an inclusive upper bound.
			}
			bounds := filter.Bounded.Bounds
			if bounds.Min > shardMin || bounds.Max < shardMax {
				bounded := logql.NewBoundedShard(logproto.Shard{Bounds: logproto.FPBounds{
					Min: max(bounds.Min, shardMin),
					Max: min(bounds.Max, shardMax),
				}})
				narrowed = bounded.String()
			}
		}
	}

	kept := make([]*labels.Matcher, 0, len(matchers)+1)
	for _, m := range matchers {
		if m.Name == astmapper.ShardLabel {
			continue
		}
		kept = append(kept, m)
	}
	kept = append(kept, labels.MustNewMatcher(labels.MatchEqual, astmapper.ShardLabel, narrowed))
	return syntax.MatchersString(kept)
}

// mergeChunkRefResponses concatenates the chunk refs of resps, dropping
// duplicates: a chunk that spans midnight is indexed in both tables. Stats are
// summed, with TotalChunks and PostFilterChunks corrected for the dropped
// duplicates. TotalStreams stays summed, so it counts a stream once per table
// it was found in.
func mergeChunkRefResponses(resps []*logproto.GetChunkRefResponse) *logproto.GetChunkRefResponse {
	if len(resps) == 1 {
		return resps[0]
	}

	var total int
	for _, r := range resps {
		total += len(r.Refs)
	}

	out := &logproto.GetChunkRefResponse{Refs: make([]*logproto.ChunkRef, 0, total)}
	const tablePeriod = model.Time(config.ObjectStorageIndexRequiredPeriod / time.Millisecond)
	tableNumber := func(t model.Time) model.Time {
		n := t / tablePeriod
		if t%tablePeriod < 0 {
			n-- // Round down for timestamps before the Unix epoch.
		}
		return n
	}

	seen := make(map[logproto.ChunkRef]struct{})
	var duplicates int64
	for _, r := range resps {
		out.Stats.Merge(r.Stats)
		for _, ref := range r.Refs {
			// TSDB deduplicates within each table. Only refs that cross an
			// inclusive table boundary can also appear in another response.
			if tableNumber(ref.From) != tableNumber(ref.Through) {
				if _, ok := seen[*ref]; ok {
					duplicates++
					continue
				}
				seen[*ref] = struct{}{}
			}
			out.Refs = append(out.Refs, ref)
		}
	}
	out.Stats.TotalChunks -= duplicates
	out.Stats.PostFilterChunks = int64(len(out.Refs))
	return out
}

// mergeSeriesResponses returns the union of the series of resps.
func mergeSeriesResponses(resps []*logproto.GetSeriesResponse) *logproto.GetSeriesResponse {
	if len(resps) == 1 {
		return resps[0]
	}

	out := &logproto.GetSeriesResponse{}
	seen := make(map[uint64][]labels.Labels)
	for _, r := range resps {
		for _, s := range r.Series {
			ls := logproto.FromLabelAdaptersToLabels(s.Labels)
			h := labels.StableHash(ls)
			if slices.ContainsFunc(seen[h], func(other labels.Labels) bool { return labels.Equal(ls, other) }) {
				continue
			}
			seen[h] = append(seen[h], ls)
			out.Series = append(out.Series, s)
		}
	}
	return out
}

// mergeLabelResponses returns the sorted union of the values of resps.
func mergeLabelResponses(resps []*logproto.LabelResponse) *logproto.LabelResponse {
	// MergeLabelResponses never returns an error.
	merged, _ := logproto.MergeLabelResponses(resps)
	return merged
}

// mergeStatsResponses sums the stats of resps. A stream found in more than
// one table is counted once per table.
//
// It can also count slightly less than one request over the whole range when
// through is exactly at midnight. TSDB weighs each chunk by the share of its
// time range inside the query, and the part for the table starting at through
// is a single millisecond, so chunks that start there count for nothing. One
// request counts them, with next to no bytes or entries.
func mergeStatsResponses(resps []*logproto.IndexStatsResponse) *logproto.IndexStatsResponse {
	if len(resps) == 1 {
		return resps[0]
	}

	out := &logproto.IndexStatsResponse{}
	for _, r := range resps {
		if r == nil {
			continue
		}
		out.Streams += r.Streams
		out.Chunks += r.Chunks
		out.Bytes += r.Bytes
		out.Entries += r.Entries
	}
	return out
}

// mergeVolumeResponses sums the volumes of resps per name and keeps the top
// limit. Each part is already limited to its own top limit, so a name that is
// never in the top of any one table is missing. As with stats, a part that
// is a single millisecond at midnight counts nothing for the chunks starting
// there.
func mergeVolumeResponses(resps []*logproto.VolumeResponse, limit int32) *logproto.VolumeResponse {
	if len(resps) == 1 {
		return resps[0]
	}
	return seriesvolume.Merge(resps, limit)
}
