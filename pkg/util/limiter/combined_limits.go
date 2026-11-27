package limiter

import (
	"time"

	bloombuilder "github.com/grafana/loki/v3/pkg/bloombuild/builder"
	bloomplanner "github.com/grafana/loki/v3/pkg/bloombuild/planner"
	"github.com/grafana/loki/v3/pkg/bloomgateway"
	"github.com/grafana/loki/v3/pkg/compactor"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/distributor"
	"github.com/grafana/loki/v3/pkg/indexgateway"
	"github.com/grafana/loki/v3/pkg/ingester"
	logline_query_limits "github.com/grafana/loki/v3/pkg/logline/queryfrontend/limits"
	"github.com/grafana/loki/v3/pkg/pattern"
	querier_limits "github.com/grafana/loki/v3/pkg/querier/limits"
	queryrange_limits "github.com/grafana/loki/v3/pkg/querier/queryrange/limits"
	"github.com/grafana/loki/v3/pkg/ruler"
	scheduler_limits "github.com/grafana/loki/v3/pkg/scheduler/limits"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/storage/bucket"
)

type CombinedLimits interface {
	compactor.Limits
	distributor.Limits
	ingester.Limits
	querier_limits.Limits
	queryrange_limits.Limits
	ruler.RulesLimits
	scheduler_limits.Limits
	storage.StoreLimits
	indexgateway.Limits
	bloomgateway.Limits
	bloomplanner.Limits
	bloombuilder.Limits
	pattern.Limits
	bucket.SSEConfigProvider
	logline_query_limits.Limits
	SortSchemaLabels(userID string) []string
	DataObjShardLayout(userID string) streams.ShardLayout
	DataObjBloomDenyList(userID string) []string
	DataObjLateLogsThreshold(userID string) time.Duration
	DataObjBuilderEnabled(userID string) bool
	CompactionEnabled(userID string) bool
	DeletionSweepEnabled(userID string) bool
	DataObjRetentionEnabled(userID string) bool
	MaxLogsRunSizeUncompressedBytes(userID string) uint64
	PolicyLimitsServiceStreamsExpiry(userID, policy string) (time.Duration, bool)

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
