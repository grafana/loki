package queryrange

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
)

func TestChunkSplitIntervalPolicy_rangeQueryInterval(t *testing.T) {
	limits := fakeLimits{splitDuration: map[string]time.Duration{"1": time.Hour, "2": 30 * time.Minute, "3": 0}}
	policy := newChunkSplitIntervalPolicy(limits)
	// The chunk policy ignores the step, so any value gives the same result.
	const anyStep = time.Minute

	t.Run("returns the query split duration of the tenant", func(t *testing.T) {
		got := policy.rangeQueryInterval([]string{"1"}, anyStep, time.Minute)

		require.Equal(t, time.Hour, got)
	})

	t.Run("returns the smallest positive query split duration of the tenants", func(t *testing.T) {
		got := policy.rangeQueryInterval([]string{"1", "2", "3"}, anyStep, time.Minute)

		require.Equal(t, 30*time.Minute, got)
	})

	t.Run("returns 0 when the tenant turns splitting off", func(t *testing.T) {
		got := policy.rangeQueryInterval([]string{"3"}, anyStep, time.Minute)

		require.Zero(t, got)
	})

	t.Run("widens the interval to a longer range vector", func(t *testing.T) {
		got := policy.rangeQueryInterval([]string{"1"}, anyStep, 3*time.Hour)

		require.Equal(t, 3*time.Hour, got)
	})

	t.Run("returns the query split duration without a range vector", func(t *testing.T) {
		require.Equal(t, time.Hour, policy.rangeQueryInterval([]string{"1"}, anyStep, 0))
	})

	t.Run("widens the interval to the range vector even when the step is longer than the range vector", func(t *testing.T) {
		got := policy.rangeQueryInterval([]string{"1"}, 24*time.Hour, 3*time.Hour)

		require.Equal(t, 3*time.Hour, got)
	})
}

func TestChunkSplitIntervalPolicy_instantQueryInterval(t *testing.T) {
	limits := fakeLimits{instantMetricSplitDuration: map[string]time.Duration{"1": time.Hour, "2": 30 * time.Minute, "3": 0}}
	policy := newChunkSplitIntervalPolicy(limits)

	t.Run("returns the instant split duration of the tenant", func(t *testing.T) {
		require.Equal(t, time.Hour, policy.instantQueryInterval([]string{"1"}))
	})

	t.Run("returns the smallest positive instant split duration of the tenants", func(t *testing.T) {
		require.Equal(t, 30*time.Minute, policy.instantQueryInterval([]string{"1", "2", "3"}))
	})

	t.Run("returns 0 when the tenant turns instant splitting off", func(t *testing.T) {
		require.Zero(t, policy.instantQueryInterval([]string{"3"}))
	})
}

func TestDataObjSplitIntervalPolicy_alignInterval(t *testing.T) {
	policy := newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: metastore.MetastoreWindowSize}, fakeLimits{})

	t.Run("raises an interval below the minimum to the minimum", func(t *testing.T) {
		require.Equal(t, 12*time.Hour, policy.alignInterval(time.Hour))
		require.Equal(t, 12*time.Hour, policy.alignInterval(time.Nanosecond))
		require.Equal(t, 12*time.Hour, policy.alignInterval(0))
	})

	t.Run("keeps an interval that is already a multiple of the minimum", func(t *testing.T) {
		require.Equal(t, 12*time.Hour, policy.alignInterval(12*time.Hour))
		require.Equal(t, 24*time.Hour, policy.alignInterval(24*time.Hour))
		require.Equal(t, 72*time.Hour, policy.alignInterval(72*time.Hour))
	})

	t.Run("rounds an interval above the minimum up to a multiple of the minimum", func(t *testing.T) {
		require.Equal(t, 24*time.Hour, policy.alignInterval(18*time.Hour))
		require.Equal(t, 24*time.Hour, policy.alignInterval(12*time.Hour+time.Nanosecond))
		require.Equal(t, 36*time.Hour, policy.alignInterval(30*time.Hour))
	})

	t.Run("raises 1h to 6h and rounds 7h up to 12h and 13h up to 18h for a minimum of 6h", func(t *testing.T) {
		policy := newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: 6 * time.Hour}, fakeLimits{})

		require.Equal(t, 6*time.Hour, policy.alignInterval(time.Hour))
		require.Equal(t, 12*time.Hour, policy.alignInterval(7*time.Hour))
		require.Equal(t, 18*time.Hour, policy.alignInterval(13*time.Hour))
	})

	t.Run("raises 12h to 24h and rounds 25h up to 48h for a minimum of 24h", func(t *testing.T) {
		policy := newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: 24 * time.Hour}, fakeLimits{})

		require.Equal(t, 24*time.Hour, policy.alignInterval(12*time.Hour))
		require.Equal(t, 48*time.Hour, policy.alignInterval(25*time.Hour))
	})

	t.Run("raises 1h to 5h and rounds 11h up to 15h for a minimum of 5h that does not divide 12h", func(t *testing.T) {
		policy := newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: 5 * time.Hour}, fakeLimits{})

		require.Equal(t, 5*time.Hour, policy.alignInterval(time.Hour))
		require.Equal(t, 15*time.Hour, policy.alignInterval(11*time.Hour))
	})

	t.Run("returns the minimum without overflowing when the minimum is the largest duration", func(t *testing.T) {
		policy := newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: math.MaxInt64}, fakeLimits{})

		require.Equal(t, time.Duration(math.MaxInt64), policy.alignInterval(time.Hour))
	})

	t.Run("rounds an interval up to a multiple of a very large minimum when the multiple fits in a duration", func(t *testing.T) {
		policy := newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: 1 << 61}, fakeLimits{})

		require.Equal(t, time.Duration(3<<61), policy.alignInterval(1<<62+1))
	})

	t.Run("returns the interval unchanged when the next multiple of a very large minimum does not fit in a duration", func(t *testing.T) {
		const twoHundredYears = 200 * 365 * 24 * time.Hour
		policy := newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: 1 << 62}, fakeLimits{})

		require.Equal(t, twoHundredYears, policy.alignInterval(twoHundredYears))
	})

	t.Run("returns the interval unchanged when the interval is the largest duration", func(t *testing.T) {
		require.Equal(t, time.Duration(math.MaxInt64), policy.alignInterval(math.MaxInt64))
	})
}

func TestDataObjSplitIntervalPolicy_rangeQueryInterval(t *testing.T) {
	const stepWithoutGaps = time.Minute
	cfg := Config{DataObjMinSplitInterval: metastore.MetastoreWindowSize}
	tenants := []string{"1"}

	t.Run("returns 0 when the tenant turns splitting off", func(t *testing.T) {
		limits := newSplitTestLimits("1")
		limits.splitDuration["1"] = 0

		got := newDataObjSplitIntervalPolicy(cfg, limits).rangeQueryInterval(tenants, stepWithoutGaps, time.Minute)

		require.Zero(t, got)
	})

	t.Run("raises an interval below the minimum to the minimum", func(t *testing.T) {
		got := newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).rangeQueryInterval(tenants, stepWithoutGaps, time.Minute)

		require.Equal(t, 12*time.Hour, got)
	})

	t.Run("raises the interval to the minimum without a range vector", func(t *testing.T) {
		require.Equal(t, 12*time.Hour, newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).rangeQueryInterval(tenants, stepWithoutGaps, 0))
	})

	t.Run("rounds an interval above the minimum up to a multiple of the minimum", func(t *testing.T) {
		limits := newSplitTestLimits("1")
		limits.splitDuration["1"] = 18 * time.Hour

		got := newDataObjSplitIntervalPolicy(cfg, limits).rangeQueryInterval(tenants, stepWithoutGaps, time.Minute)

		require.Equal(t, 24*time.Hour, got)
	})

	t.Run("widens to the range vector first and then rounds up to a multiple of the minimum", func(t *testing.T) {
		got := newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).rangeQueryInterval(tenants, stepWithoutGaps, 30*time.Hour)

		require.Equal(t, 36*time.Hour, got)
	})

	t.Run("rounds up the smallest positive interval of the tenants", func(t *testing.T) {
		limits := newSplitTestLimits("1", "2", "3")
		limits.splitDuration["1"] = 30 * time.Hour
		limits.splitDuration["2"] = 6 * time.Hour
		limits.splitDuration["3"] = 0

		got := newDataObjSplitIntervalPolicy(cfg, limits).rangeQueryInterval([]string{"1", "2", "3"}, stepWithoutGaps, time.Minute)

		require.Equal(t, 12*time.Hour, got)
	})

	t.Run("raises an interval to a configured minimum below 12 hours", func(t *testing.T) {
		got := newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: 6 * time.Hour}, newSplitTestLimits("1")).rangeQueryInterval(tenants, stepWithoutGaps, time.Minute)

		require.Equal(t, 6*time.Hour, got)
	})

	t.Run("returns the split duration unchanged when the step equals it and the range vector is shorter than the step", func(t *testing.T) {
		got := newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).rangeQueryInterval(tenants, time.Hour, 5*time.Minute)

		require.Equal(t, time.Hour, got)
	})

	t.Run("returns the range vector length unchanged when it is longer than the split duration and shorter than the step", func(t *testing.T) {
		got := newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).rangeQueryInterval(tenants, 3*time.Hour, 2*time.Hour)

		require.Equal(t, 2*time.Hour, got)
	})

	t.Run("raises the interval to the minimum when the step is shorter than the split duration", func(t *testing.T) {
		got := newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).rangeQueryInterval(tenants, 30*time.Minute, 5*time.Minute)

		require.Equal(t, 12*time.Hour, got)
	})

	t.Run("raises the interval to the minimum when the range vector is as long as the step", func(t *testing.T) {
		got := newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).rangeQueryInterval(tenants, 2*time.Hour, 2*time.Hour)

		require.Equal(t, 12*time.Hour, got)
	})

	t.Run("raises the interval to the minimum without a range vector, whatever the step", func(t *testing.T) {
		got := newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).rangeQueryInterval(tenants, 24*time.Hour, 0)

		require.Equal(t, 12*time.Hour, got)
	})
}

func TestDataObjSplitIntervalPolicy_instantQueryInterval(t *testing.T) {
	cfg := Config{DataObjMinSplitInterval: metastore.MetastoreWindowSize}
	tenants := []string{"1"}

	t.Run("returns 0 when the tenant turns instant splitting off", func(t *testing.T) {
		limits := newSplitTestLimits("1")
		limits.instantMetricSplitDuration["1"] = 0

		require.Zero(t, newDataObjSplitIntervalPolicy(cfg, limits).instantQueryInterval(tenants))
	})

	t.Run("raises an interval below the minimum to the minimum", func(t *testing.T) {
		require.Equal(t, 12*time.Hour, newDataObjSplitIntervalPolicy(cfg, newSplitTestLimits("1")).instantQueryInterval(tenants))
	})

	t.Run("rounds an interval above the minimum up to a multiple of the minimum", func(t *testing.T) {
		limits := newSplitTestLimits("1")
		limits.instantMetricSplitDuration["1"] = 18 * time.Hour

		require.Equal(t, 24*time.Hour, newDataObjSplitIntervalPolicy(cfg, limits).instantQueryInterval(tenants))
	})

	t.Run("rounds up the smallest positive interval of the tenants", func(t *testing.T) {
		limits := newSplitTestLimits("1", "2", "3")
		limits.instantMetricSplitDuration["1"] = 30 * time.Hour
		limits.instantMetricSplitDuration["2"] = 6 * time.Hour
		limits.instantMetricSplitDuration["3"] = 0

		require.Equal(t, 12*time.Hour, newDataObjSplitIntervalPolicy(cfg, limits).instantQueryInterval([]string{"1", "2", "3"}))
	})

	t.Run("raises an interval to a configured minimum below 12 hours", func(t *testing.T) {
		require.Equal(t, 6*time.Hour, newDataObjSplitIntervalPolicy(Config{DataObjMinSplitInterval: 6 * time.Hour}, newSplitTestLimits("1")).instantQueryInterval(tenants))
	})
}

func newSplitTestLimits(tenants ...string) fakeLimits {
	limits := dataObjTenantLimits(tenants...)
	limits.splitDuration = map[string]time.Duration{}
	limits.instantMetricSplitDuration = map[string]time.Duration{}
	for _, tenant := range tenants {
		limits.splitDuration[tenant] = time.Hour
		limits.instantMetricSplitDuration[tenant] = time.Hour
	}
	return limits
}

func newRangeRequest(query string, start, end time.Time) *LokiRequest {
	return &LokiRequest{
		Query:   query,
		Plan:    testutil.MustPlan(query),
		Step:    60000,
		StartTs: start,
		EndTs:   end,
		Path:    "/loki/api/v1/query_range",
	}
}

func newInstantRequest(query string, ts time.Time) *LokiInstantRequest {
	return &LokiInstantRequest{Query: query, Plan: testutil.MustPlan(query), TimeTs: ts, Path: "/loki/api/v1/query"}
}
