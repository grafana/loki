package limits

import (
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/loghttp/push/otlplabels"
)

type TenantsPushConfig interface {
	LogStreamCreation(userID string) bool
	LogPushRequest(userID string) bool
	LogHashOfLabels(userID string) bool
	LogPushRequestStreams(userID string) bool
	FilterPushRequestStreamsIPs(userID string) []string
	LogServiceNameDiscovery(userID string) bool
	LogDuplicateMetrics(userID string) bool
	LogDuplicateStreamInfo(userID string) bool
	LogOTLPAttributeExpansion(userID string) bool
	LimitedLogPushErrors(userID string) bool
}

type TenantsRetention interface {
	RetentionPeriodFor(userID string, lbs labels.Labels) time.Duration
}

type OTLPLimits interface {
	OTLPConfig(userID string) otlplabels.OTLPConfig
	DiscoverServiceName(userID string) []string
	MaxPushSize(userID string) int
}

// PushLimits is the per tenant configuration that the push request parsers read.
type PushLimits interface {
	OTLPLimits
	TenantsPushConfig
}
