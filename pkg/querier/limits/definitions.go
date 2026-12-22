package limits

import (
	"context"
	"time"

	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/pattern"
)

type TimeRangeLimits interface {
	MaxQueryLookback(context.Context, string) time.Duration
	MaxQueryLength(context.Context, string) time.Duration
}

type Limits interface {
	logql.Limits
	pattern.Limits
	TimeRangeLimits
	QueryTimeout(context.Context, string) time.Duration
	MaxStreamsMatchersPerQuery(context.Context, string) int
	MaxConcurrentTailRequests(context.Context, string) int
	MaxEntriesLimitPerQuery(context.Context, string) int
	RequiredLabels(context.Context, string) []string
	RequiredNumberLabels(context.Context, string) int

	// DataObjReadStart returns the time, inclusive, from which the tenant reads stream-first
	// metric queries from data objects. now is the current time.
	//
	// The result is never before now minus the tenant's retention period, when that period is
	// above 0. The zero time turns data-object reads off for the tenant.
	DataObjReadStart(userID string, now time.Time) time.Time
}
