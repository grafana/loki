package queryrange

import (
	"math"
	"time"

	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/util/validation"
)

// splitIntervalPolicy holds the parts of time splitting that depend on where a query reads its
// data from.
type splitIntervalPolicy interface {
	// rangeQueryInterval returns the interval that cuts the time range of a metric range request.
	// The interval can depend on the step.
	//
	// The step is the time between two evaluations of the request. The maxRange is the longest
	// range vector of the request. A maxRange of 0 sets no lower bound on the interval. The
	// interval then does not depend on the step.
	//
	// The function returns 0 when the tenants turn splitting off. Otherwise, the interval is at least
	// maxRange.
	rangeQueryInterval(tenantIDs []string, step, maxRange time.Duration) time.Duration

	// instantQueryInterval returns the interval that cuts the range vector of an instant request.
	// It returns 0 when the tenants turn splitting off.
	instantQueryInterval(tenantIDs []string) time.Duration
}

var _ splitIntervalPolicy = chunkSplitIntervalPolicy{}

// chunkSplitIntervalPolicy is the policy of queries that read chunks.
type chunkSplitIntervalPolicy struct {
	limits Limits
}

func newChunkSplitIntervalPolicy(limits Limits) chunkSplitIntervalPolicy {
	return chunkSplitIntervalPolicy{limits: limits}
}

func (p chunkSplitIntervalPolicy) rangeQueryInterval(tenantIDs []string, _, maxRange time.Duration) time.Duration {
	interval := validation.SmallestPositiveNonZeroDurationPerTenant(tenantIDs, p.limits.QuerySplitDuration)
	if interval == 0 {
		return 0
	}

	// A range vector longer than the interval widens the interval to the range vector. Smaller
	// splits would read the same data again and again.
	return max(interval, maxRange)
}

func (p chunkSplitIntervalPolicy) instantQueryInterval(tenantIDs []string) time.Duration {
	return validation.SmallestPositiveNonZeroDurationPerTenant(tenantIDs, p.limits.InstantMetricQuerySplitDuration)
}

// dataObjSplitIntervalPolicy is the policy of queries that read data objects.
type dataObjSplitIntervalPolicy struct {
	cfg    Config
	limits Limits
}

func newDataObjSplitIntervalPolicy(cfg Config, limits Limits) *dataObjSplitIntervalPolicy {
	return &dataObjSplitIntervalPolicy{cfg: cfg, limits: limits}
}

// shouldUse predicts whether a piece of the query that expr describes will prefer data objects, over
// the request range from start to end.
func (p *dataObjSplitIntervalPolicy) shouldUse(tenantIDs []string, expr syntax.Expr, start, end time.Time) bool {
	return dataObjAnyPrefers(p.cfg, p.limits, tenantIDs, expr, start, end)
}

func (p *dataObjSplitIntervalPolicy) rangeQueryInterval(tenantIDs []string, step, maxRange time.Duration) time.Duration {
	splitInterval := validation.SmallestPositiveNonZeroDurationPerTenant(tenantIDs, p.limits.QuerySplitDuration)
	if splitInterval == 0 {
		return 0
	}

	splitInterval = max(splitInterval, maxRange)

	// A range vector shorter than the step leaves a gap between two steps. A split of several steps
	// also reads the data in the gap. So avoid aligning the split interval if that would make a
	// split read the gaps too.
	//
	// A maxRange of 0 gives no range vector length, so the policy cannot see gaps and always
	// aligns.
	leavesGaps := 0 < maxRange && maxRange < step
	if leavesGaps && splitInterval <= step {
		return splitInterval
	}

	return p.alignInterval(splitInterval)
}

func (p *dataObjSplitIntervalPolicy) instantQueryInterval(tenantIDs []string) time.Duration {
	interval := validation.SmallestPositiveNonZeroDurationPerTenant(tenantIDs, p.limits.InstantMetricQuerySplitDuration)
	if interval == 0 {
		return 0
	}
	return p.alignInterval(interval)
}

// alignInterval rounds the interval up to a multiple of the minimum split interval. An interval
// below the minimum becomes the minimum. An interval stays as it is when the rounded value does
// not fit in a time.Duration.
//
// The minimum must be greater than 0. Config.Validate rejects other values.
func (p *dataObjSplitIntervalPolicy) alignInterval(interval time.Duration) time.Duration {
	minInterval := p.cfg.DataObjMinSplitInterval
	base := max(interval, minInterval)
	// Subtract before the division. Adding minInterval-1 first overflows for an interval near the
	// largest time.Duration. It also overflows for a minimum above half of it.
	multiples := (base-1)/minInterval + 1
	if multiples > math.MaxInt64/minInterval {
		return base
	}
	return multiples * minInterval
}
