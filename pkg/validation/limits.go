package validation

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-kit/log/level"
	dskit_flagext "github.com/grafana/dskit/flagext"
	dskitflagext "github.com/grafana/dskit/flagext"
	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"go.uber.org/atomic"
	"go.yaml.in/yaml/v4"
	"golang.org/x/time/rate"

	"github.com/grafana/loki/v3/pkg/compactor/deletionmode"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/loghttp/push/otlplabels"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	rulerconfig "github.com/grafana/loki/v3/pkg/ruler/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/sharding"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/validation"
)

const (
	// LocalRateLimitStrat represents a ingestion rate limiting strategy that enforces the limit
	// on a per distributor basis.
	//
	// The actual effective rate limit will be N times higher, where N is the number of distributor replicas.
	LocalIngestionRateStrategy = "local"

	// GlobalRateLimitStrat represents a ingestion rate limiting strategy that enforces the rate
	// limiting globally, configuring a per-distributor local rate limiter as "ingestion_rate / N",
	// where N is the number of distributor replicas (it's automatically adjusted if the
	// number of replicas change).
	//
	// The global strategy requires the distributors to form their own ring, which
	// is used to keep track of the current number of healthy distributor replicas.
	GlobalIngestionRateStrategy = "global"

	bytesInMB = 1048576

	defaultPerStreamRateLimit   = 3 << 20 // 3MB
	DefaultTSDBMaxBytesPerShard = sharding.DefaultTSDBMaxBytesPerShard
	// DefaultDataObjMaxBytesPerShard is the default of the -querier.dataobj-max-bytes-per-shard
	// setting, ten times the default of the TSDB setting.
	DefaultDataObjMaxBytesPerShard = 10 * DefaultTSDBMaxBytesPerShard
	defaultPerStreamBurstLimit     = 5 * defaultPerStreamRateLimit

	DefaultPerTenantQueryTimeout = "1m"

	defaultMaxStructuredMetadataSize  = "64kb"
	defaultMaxStructuredMetadataCount = 128
	defaultBloomBuildMaxBlockSize     = "200MB"
	defaultBloomBuildMaxBloomSize     = "128MB"
	defaultBloomTaskTargetChunkSize   = "20GB"

	defaultBlockedIngestionStatusCode = 260 // 260 is a custom status code to indicate blocked ingestion

	// defaultLoglineQueryMinQueryBytesForIndex is the minimum query size, in
	// index-stats bytes, for logline filtering to kick in. Anyone with serious
	// amounts of data might want to raise it.
	defaultLoglineQueryMinQueryBytesForIndex = 10 * 1024 * 1024 * 1024 // 10GiB
)

var (
	DefaultAllowedLevelFields = []string{
		"level",
		"LEVEL",
		"Level",
		"log.level",
		"severity",
		"SEVERITY",
		"Severity",
		"SeverityText",
		"lvl",
		"LVL",
		"Lvl",
		"severity_text",
		"Severity_Text",
		"SEVERITY_TEXT",
	}
)

// Limits describe all the limits for users; can be used to describe global default
// limits via flags, or per-user limits via yaml config.
// NOTE: we use custom `model.Duration` instead of standard `time.Duration` because,
// to support user-friendly duration format (e.g: "1h30m45s") in JSON value.
type Limits struct {
	// Distributor enforced limits.
	IngestionRateStrategy         string           `yaml:"ingestion_rate_strategy" json:"ingestion_rate_strategy"`
	IngestionRateMB               float64          `yaml:"ingestion_rate_mb" json:"ingestion_rate_mb"`
	IngestionBurstSizeMB          float64          `yaml:"ingestion_burst_size_mb" json:"ingestion_burst_size_mb"`
	MaxLabelNameLength            int              `yaml:"max_label_name_length" json:"max_label_name_length"`
	MaxLabelValueLength           int              `yaml:"max_label_value_length" json:"max_label_value_length"`
	MaxLabelNamesPerSeries        int              `yaml:"max_label_names_per_series" json:"max_label_names_per_series"`
	RejectOldSamples              bool             `yaml:"reject_old_samples" json:"reject_old_samples"`
	RejectOldSamplesMaxAge        model.Duration   `yaml:"reject_old_samples_max_age" json:"reject_old_samples_max_age"`
	CreationGracePeriod           model.Duration   `yaml:"creation_grace_period" json:"creation_grace_period"`
	MaxLineSize                   flagext.ByteSize `yaml:"max_line_size" json:"max_line_size"`
	MaxLineSizeTruncate           bool             `yaml:"max_line_size_truncate" json:"max_line_size_truncate"`
	MaxLineSizeTruncateIdentifier string           `yaml:"max_line_size_truncate_identifier" json:"max_line_size_truncate_identifier"`
	MaxPushSize                   flagext.ByteSize `yaml:"max_push_size" json:"max_push_size"`
	IncrementDuplicateTimestamp   bool             `yaml:"increment_duplicate_timestamp" json:"increment_duplicate_timestamp"`
	SimulatedPushLatency          time.Duration    `yaml:"simulated_push_latency" json:"simulated_push_latency" doc:"description=Simulated latency to add to push requests. Used for testing. Set to 0s to disable."`

	// Metadata field extraction
	DiscoverGenericFields    FieldDetectorConfig `yaml:"discover_generic_fields" json:"discover_generic_fields" doc:"description=Experimental: Detect fields from stream labels, structured metadata, or json/logfmt formatted log line and put them into structured metadata of the log entry."`
	DiscoverServiceName      []string            `yaml:"discover_service_name" json:"discover_service_name"`
	DiscoverLogLevels        bool                `yaml:"discover_log_levels" json:"discover_log_levels"`
	LogLevelFields           []string            `yaml:"log_level_fields" json:"log_level_fields"`
	LogLevelFromJSONMaxDepth int                 `yaml:"log_level_from_json_max_depth" json:"log_level_from_json_max_depth"`

	// Ingester enforced limits.
	UseOwnedStreamCount     bool             `yaml:"use_owned_stream_count" json:"use_owned_stream_count"`
	DelegateStreamLimits    bool             `yaml:"delegate_stream_limits_enabled" json:"delegate_stream_limits_enabled"`
	MaxLocalStreamsPerUser  int              `yaml:"max_streams_per_user" json:"max_streams_per_user"`
	MaxGlobalStreamsPerUser int              `yaml:"max_global_streams_per_user" json:"max_global_streams_per_user"`
	PerStreamRateLimit      flagext.ByteSize `yaml:"per_stream_rate_limit" json:"per_stream_rate_limit"`
	PerStreamRateLimitBurst flagext.ByteSize `yaml:"per_stream_rate_limit_burst" json:"per_stream_rate_limit_burst"`

	// Querier enforced limits.
	MaxQuerySeries              int                `yaml:"max_query_series" json:"max_query_series"`
	MaxQueryIntermediateSeries  int                `yaml:"max_query_intermediate_series" json:"max_query_intermediate_series" category:"experimental"`
	MaxQueryLookback            model.Duration     `yaml:"max_query_lookback" json:"max_query_lookback"`
	MaxQueryLength              model.Duration     `yaml:"max_query_length" json:"max_query_length"`
	MaxQueryRange               model.Duration     `yaml:"max_query_range" json:"max_query_range"`
	MaxQueryParallelism         int                `yaml:"max_query_parallelism" json:"max_query_parallelism"`
	TSDBMaxQueryParallelism     int                `yaml:"tsdb_max_query_parallelism" json:"tsdb_max_query_parallelism"`
	TSDBMaxBytesPerShard        flagext.ByteSize   `yaml:"tsdb_max_bytes_per_shard" json:"tsdb_max_bytes_per_shard"`
	TSDBShardingStrategy        string             `yaml:"tsdb_sharding_strategy" json:"tsdb_sharding_strategy"`
	TSDBPrecomputeChunks        bool               `yaml:"tsdb_precompute_chunks" json:"tsdb_precompute_chunks"`
	CardinalityLimit            int                `yaml:"cardinality_limit" json:"cardinality_limit"`
	MaxStreamsMatchersPerQuery  int                `yaml:"max_streams_matchers_per_query" json:"max_streams_matchers_per_query"`
	MaxConcurrentTailRequests   int                `yaml:"max_concurrent_tail_requests" json:"max_concurrent_tail_requests"`
	MaxEntriesLimitPerQuery     int                `yaml:"max_entries_limit_per_query" json:"max_entries_limit_per_query"`
	MaxCacheFreshness           model.Duration     `yaml:"max_cache_freshness_per_query" json:"max_cache_freshness_per_query"`
	MaxMetadataCacheFreshness   model.Duration     `yaml:"max_metadata_cache_freshness" json:"max_metadata_cache_freshness"`
	MaxStatsCacheFreshness      model.Duration     `yaml:"max_stats_cache_freshness" json:"max_stats_cache_freshness"`
	MaxQueriersPerTenant        uint               `yaml:"max_queriers_per_tenant" json:"max_queriers_per_tenant"`
	MaxQueryCapacity            float64            `yaml:"max_query_capacity" json:"max_query_capacity"`
	QueryReadyIndexNumDays      int                `yaml:"query_ready_index_num_days" json:"query_ready_index_num_days"`
	QueryTimeout                model.Duration     `yaml:"query_timeout" json:"query_timeout"`
	StreamFirstExecutionEnabled bool               `yaml:"stream_first_execution_enabled" json:"stream_first_execution_enabled" category:"experimental"`
	DataObjQueryStartTime       dskit_flagext.Time `yaml:"dataobj_query_start_time" json:"dataobj_query_start_time" category:"experimental"`
	DataObjMaxBytesPerShard     flagext.ByteSize   `yaml:"dataobj_max_bytes_per_shard" json:"dataobj_max_bytes_per_shard" category:"experimental"`

	// Query frontend enforced limits. The default is actually parameterized by the queryrange config.
	QuerySplitDuration               model.Duration   `yaml:"split_queries_by_interval" json:"split_queries_by_interval"`
	MetadataQuerySplitDuration       model.Duration   `yaml:"split_metadata_queries_by_interval" json:"split_metadata_queries_by_interval"`
	RecentMetadataQuerySplitDuration model.Duration   `yaml:"split_recent_metadata_queries_by_interval" json:"split_recent_metadata_queries_by_interval"`
	RecentMetadataQueryWindow        model.Duration   `yaml:"recent_metadata_query_window" json:"recent_metadata_query_window"`
	InstantMetricQuerySplitDuration  model.Duration   `yaml:"split_instant_metric_queries_by_interval" json:"split_instant_metric_queries_by_interval"`
	IngesterQuerySplitDuration       model.Duration   `yaml:"split_ingester_queries_by_interval" json:"split_ingester_queries_by_interval"`
	MinShardingLookback              model.Duration   `yaml:"min_sharding_lookback" json:"min_sharding_lookback"`
	MaxQueryBytesRead                flagext.ByteSize `yaml:"max_query_bytes_read" json:"max_query_bytes_read"`
	MaxQuerierBytesRead              flagext.ByteSize `yaml:"max_querier_bytes_read" json:"max_querier_bytes_read"`
	VolumeEnabled                    bool             `yaml:"volume_enabled" json:"volume_enabled" doc:"description=Enable log-volume endpoints."`
	VolumeMaxSeries                  int              `yaml:"volume_max_series" json:"volume_max_series" doc:"description=The maximum number of aggregated series in a log-volume response"`

	// Ruler defaults and limits.
	RulerMaxRulesPerRuleGroup   int                             `yaml:"ruler_max_rules_per_rule_group" json:"ruler_max_rules_per_rule_group"`
	RulerMaxRuleGroupsPerTenant int                             `yaml:"ruler_max_rule_groups_per_tenant" json:"ruler_max_rule_groups_per_tenant"`
	RulerAlertManagerConfig     *rulerconfig.AlertManagerConfig `yaml:"ruler_alertmanager_config" json:"ruler_alertmanager_config" doc:"hidden"`
	RulerTenantShardSize        int                             `yaml:"ruler_tenant_shard_size" json:"ruler_tenant_shard_size"`

	// TODO(dannyk): add HTTP client overrides (basic auth / tls config, etc)
	// Ruler remote-write limits.

	// this field is the inversion of the general remote_write.enabled because the zero value of a boolean is false,
	// and if it were ruler_remote_write_enabled, it would be impossible to know if the value was explicitly set or default
	RulerRemoteWriteDisabled bool `yaml:"ruler_remote_write_disabled" json:"ruler_remote_write_disabled" doc:"description=Disable recording rules remote-write."`

	RulerRemoteWriteConfig map[string]rulerconfig.RemoteWriteConfig `yaml:"ruler_remote_write_config,omitempty" json:"ruler_remote_write_config,omitempty" doc:"description=Configures global and per-tenant limits for remote write clients. A map with remote client id as key."`

	// TODO(dannyk): possible enhancement is to align this with rule group interval
	RulerRemoteEvaluationTimeout         time.Duration `yaml:"ruler_remote_evaluation_timeout" json:"ruler_remote_evaluation_timeout" doc:"description=Timeout for a remote rule evaluation. Defaults to the value of 'querier.query-timeout'."`
	RulerRemoteEvaluationMaxResponseSize int64         `yaml:"ruler_remote_evaluation_max_response_size" json:"ruler_remote_evaluation_max_response_size" doc:"description=Maximum size (in bytes) of the allowable response size from a remote rule evaluation. Set to 0 to allow any response size (default)."`

	// Global and per tenant deletion mode
	DeletionMode string `yaml:"deletion_mode" json:"deletion_mode"`

	// Global and per tenant retention
	RetentionPeriod model.Duration    `yaml:"retention_period" json:"retention_period"`
	StreamRetention []StreamRetention `yaml:"retention_stream,omitempty" json:"retention_stream,omitempty" doc:"description=Per-stream retention to apply, if the retention is enabled on the compactor side.\nExample:\n retention_stream:\n - selector: '{namespace=\"dev\"}'\n priority: 1\n period: 24h\n- selector: '{container=\"nginx\"}'\n priority: 1\n period: 744h\nSelector is a Prometheus labels matchers that will apply the 'period' retention only if the stream is matching. In case multiple streams are matching, the highest priority will be picked. If no rule is matched the 'retention_period' is used."`

	ShardStreams shardstreams.Config `yaml:"shard_streams" json:"shard_streams" doc:"description=Define streams sharding behavior."`

	BlockedQueries []*validation.BlockedQuery `yaml:"blocked_queries,omitempty" json:"blocked_queries,omitempty"`

	RequiredLabels       []string `yaml:"required_labels,omitempty" json:"required_labels,omitempty" doc:"description=Define a list of required selector labels."`
	RequiredNumberLabels int      `yaml:"minimum_labels_number,omitempty" json:"minimum_labels_number,omitempty" doc:"description=Minimum number of label matchers a query should contain."`

	IndexGatewayShardSize   int     `yaml:"index_gateway_shard_size" json:"index_gateway_shard_size"`
	IndexGatewayMaxCapacity float64 `yaml:"index_gateway_max_capacity" json:"index_gateway_max_capacity"`

	BloomGatewayEnabled bool `yaml:"bloom_gateway_enable_filtering" json:"bloom_gateway_enable_filtering"`

	BloomBuildMaxBuilders       int           `yaml:"bloom_build_max_builders" json:"bloom_build_max_builders"`
	BloomBuildTaskMaxRetries    int           `yaml:"bloom_build_task_max_retries" json:"bloom_build_task_max_retries"`
	BloomBuilderResponseTimeout time.Duration `yaml:"bloom_build_builder_response_timeout" json:"bloom_build_builder_response_timeout"`

	BloomCreationEnabled                             bool             `yaml:"bloom_creation_enabled" json:"bloom_creation_enabled"`
	DataObjCompactionEnabled                         bool             `yaml:"dataobj_compaction_enabled" json:"dataobj_compaction_enabled" category:"experimental"`
	DataObjDeletionSweepEnabled                      bool             `yaml:"dataobj_deletion_sweep_enabled" json:"dataobj_deletion_sweep_enabled" category:"experimental"`
	DataObjRetentionEnabled                          bool             `yaml:"dataobj_retention_enabled" json:"dataobj_retention_enabled" category:"experimental"`
	DataObjCompactionMaxLogsRunSizeUncompressedBytes flagext.ByteSize `yaml:"dataobj_compaction_max_logs_run_size_uncompressed_bytes" json:"dataobj_compaction_max_logs_run_size_uncompressed_bytes" category:"experimental"`
	BloomPlanningStrategy                            string           `yaml:"bloom_planning_strategy" json:"bloom_planning_strategy"`
	BloomSplitSeriesKeyspaceBy                       int              `yaml:"bloom_split_series_keyspace_by" json:"bloom_split_series_keyspace_by"`
	BloomTaskTargetSeriesChunkSize                   flagext.ByteSize `yaml:"bloom_task_target_series_chunk_size" json:"bloom_task_target_series_chunk_size"`
	BloomBlockEncoding                               string           `yaml:"bloom_block_encoding" json:"bloom_block_encoding"`
	BloomPrefetchBlocks                              bool             `yaml:"bloom_prefetch_blocks" json:"bloom_prefetch_blocks"`

	BloomMaxBlockSize flagext.ByteSize `yaml:"bloom_max_block_size" json:"bloom_max_block_size"`
	BloomMaxBloomSize flagext.ByteSize `yaml:"bloom_max_bloom_size" json:"bloom_max_bloom_size"`

	AllowStructuredMetadata           bool                        `yaml:"allow_structured_metadata,omitempty" json:"allow_structured_metadata,omitempty" doc:"description=Allow user to send structured metadata in push payload."`
	MaxStructuredMetadataSize         flagext.ByteSize            `yaml:"max_structured_metadata_size" json:"max_structured_metadata_size" doc:"description=Maximum size accepted for structured metadata per log line."`
	MaxStructuredMetadataEntriesCount int                         `yaml:"max_structured_metadata_entries_count" json:"max_structured_metadata_entries_count" doc:"description=Maximum number of structured metadata entries per log line."`
	OTLPConfig                        *otlplabels.OTLPConfig      `yaml:"otlp_config" json:"otlp_config" doc:"description=OTLP log ingestion configurations"`
	GlobalOTLPConfig                  otlplabels.GlobalOTLPConfig `yaml:"-" json:"-"`

	BlockIngestionPolicyUntil map[string]dskit_flagext.Time `yaml:"block_ingestion_policy_until" json:"block_ingestion_policy_until" category:"experimental" doc:"description=Block ingestion for policy until the configured date. The policy '*' is the global policy, which is applied to all streams not matching a policy and can be overridden by other policies. The time should be in RFC3339 format. The policy is based on the policy_stream_mapping configuration."`
	BlockIngestionUntil       dskit_flagext.Time            `yaml:"block_ingestion_until" json:"block_ingestion_until" category:"experimental"`
	BlockIngestionStatusCode  int                           `yaml:"block_ingestion_status_code" json:"block_ingestion_status_code"`
	EnforcedLabels            []string                      `yaml:"enforced_labels" json:"enforced_labels" category:"experimental"`
	PolicyEnforcedLabels      map[string][]string           `yaml:"policy_enforced_labels" json:"policy_enforced_labels" category:"experimental" doc:"description=Map of policies to enforced labels. The policy '*' is the global policy, which is applied to all streams and can be extended by other policies. Example:\n policy_enforced_labels: \n  policy1: \n    - label1 \n    - label2 \n  policy2: \n    - label3 \n    - label4\n  '*':\n    - label5"`
	PolicyStreamMapping       PolicyStreamMapping           `yaml:"policy_stream_mapping" json:"policy_stream_mapping" category:"experimental" doc:"description=Map of policies to stream selectors with a priority. Experimental.  Example:\n policy_stream_mapping: \n  finance: \n    - selector: '{namespace=\"prod\", container=\"billing\"}' \n      priority: 2 \n  ops: \n    - selector: '{namespace=\"prod\", container=\"ops\"}' \n      priority: 1 \n  staging: \n    - selector: '{namespace=\"staging\"}' \n      priority: 1"`

	// DefaultPolicyStreamMapping contains the default policy stream mappings that are merged with per-tenant mappings.
	// This field is not exposed in YAML/JSON as it's set programmatically.
	DefaultPolicyStreamMapping PolicyStreamMapping `yaml:"-" json:"-"`

	// PolicyOverrideLimits contains per-policy overrides for stream count limits.
	PolicyOverrideLimits map[string]PolicyOverridableLimits `yaml:"policy_override_limits" json:"policy_override_limits" doc:"hidden"`

	IngestionPartitionsTenantShardSize int `yaml:"ingestion_partitions_tenant_shard_size" json:"ingestion_partitions_tenant_shard_size" category:"experimental"`

	ShardAggregations []string `yaml:"shard_aggregations,omitempty" json:"shard_aggregations,omitempty" doc:"description=List of LogQL vector and range aggregations that should be sharded."`

	// Per-tenant logline filtering in the query path. Hidden from the config
	// reference while logline is experimental.
	LoglineQueryMode                  string `yaml:"logline_query_mode" json:"logline_query_mode" doc:"hidden" category:"experimental"`
	LoglineQueryMinQueryBytesForIndex int64  `yaml:"logline_query_min_query_bytes_for_index" json:"logline_query_min_query_bytes_for_index" doc:"hidden" category:"experimental"`
	LoglineQueryGroupPlanning         bool   `yaml:"logline_query_group_planning" json:"logline_query_group_planning" doc:"hidden" category:"experimental"`

	PatternIngesterTokenizableJSONFieldsDefault dskit_flagext.StringSliceCSV `yaml:"pattern_ingester_tokenizable_json_fields_default" json:"pattern_ingester_tokenizable_json_fields_default" doc:"description=Default list of JSON fields to tokenize for pattern detection. It is recommend to append to or delete from the defaults rather than replacing them."`
	PatternIngesterTokenizableJSONFieldsAppend  dskit_flagext.StringSliceCSV `yaml:"pattern_ingester_tokenizable_json_fields_append"  json:"pattern_ingester_tokenizable_json_fields_append"  doc:"description=List of additional JSON fields to tokenize for pattern detection."`
	PatternIngesterTokenizableJSONFieldsDelete  dskit_flagext.StringSliceCSV `yaml:"pattern_ingester_tokenizable_json_fields_delete"  json:"pattern_ingester_tokenizable_json_fields_delete"  doc:"description=List of JSON fields to excluded from the defaults to tokenize for pattern detection."`
	MetricAggregationEnabled                    bool                         `yaml:"metric_aggregation_enabled"                       json:"metric_aggregation_enabled"`
	PatternPersistenceEnabled                   bool                         `yaml:"pattern_persistence_enabled"                      json:"pattern_persistence_enabled"`
	PatternPersistenceGranularity               model.Duration               `yaml:"pattern_persistence_granularity"                  json:"pattern_persistence_granularity"`
	PatternRateThreshold                        float64                      `yaml:"pattern_rate_threshold"                           json:"pattern_rate_threshold"`

	// This config doesn't have a CLI flag registered here because they're registered in
	// their own original config struct.
	S3SSEType                 string `yaml:"s3_sse_type" json:"s3_sse_type" doc:"nocli|description=S3 server-side encryption type. Required to enable server-side encryption overrides for a specific tenant. If not set, the default S3 client settings are used."`
	S3SSEKMSKeyID             string `yaml:"s3_sse_kms_key_id" json:"s3_sse_kms_key_id" doc:"nocli|description=S3 server-side encryption KMS Key ID. Ignored if the SSE type override is not set."`
	S3SSEKMSEncryptionContext string `yaml:"s3_sse_kms_encryption_context" json:"s3_sse_kms_encryption_context" doc:"nocli|description=S3 server-side encryption KMS encryption context. If unset and the key ID override is set, the encryption context will not be provided to S3. Ignored if the SSE type override is not set."`

	// Data-objects sort schema
	SortSchema SortSchema `yaml:"sort_schema,omitempty" json:"sort_schema,omitempty" category:"experimental" doc:"hidden"`

	// DataObjShardFactor is the number of stream shard buckets in new data
	// objects for the tenant. Zero means the default.
	DataObjShardFactor ShardFactor `yaml:"dataobj_shard_factor" json:"dataobj_shard_factor" category:"experimental" doc:"hidden"`

	// DataObjBloomDenyList names the structured metadata columns that get no
	// bloom filter in the data object indexes of the tenant.
	DataObjBloomDenyList dskit_flagext.StringSliceCSV `yaml:"dataobj_bloom_deny_list" json:"dataobj_bloom_deny_list" category:"experimental"`

	// DataObjLateLogsThreshold is the age of a log line, at the time its Kafka
	// record was written, above which the dataobj-builder writes the line to a
	// separate data object. Zero turns the separation off.
	DataObjLateLogsThreshold model.Duration `yaml:"dataobj_late_logs_threshold" json:"dataobj_late_logs_threshold" category:"experimental"`

	// DataObjBuilderEnabled controls whether the dataobj-builder builds data
	// objects for the tenant. If false, the builder drops the records of the
	// tenant and commits their offsets. The default is false.
	DataObjBuilderEnabled bool `yaml:"dataobj_builder_enabled" json:"dataobj_builder_enabled" category:"experimental"`

	// TSDBShardedIndexShardFactor is the number of fingerprint-range files the
	// compactor splits the tenant's sharded TSDB index copy into.
	TSDBShardedIndexShardFactor int `yaml:"tsdb_sharded_index_shard_factor" json:"tsdb_sharded_index_shard_factor" category:"experimental" doc:"hidden"`

	// Config previously located in pkg/runtime/config.go

	LogStreamCreation           bool     `yaml:"log_stream_creation" json:"log_stream_creation"`
	LogPushRequest              bool     `yaml:"log_push_request" json:"log_push_request"`
	LogHashOfLabels             bool     `yaml:"log_hash_of_labels" json:"log_hash_of_labels"`
	LogPushRequestStreams       bool     `yaml:"log_push_request_streams" json:"log_push_request_streams"`
	FilterPushRequestStreamsIPs []string `yaml:"filter_push_request_streams_ips" json:"filter_push_request_streams_ips"`
	LogServiceNameDiscovery     bool     `yaml:"log_service_name_discovery" json:"log_service_name_discovery"`
	LogDuplicateMetrics         bool     `yaml:"log_duplicate_metrics" json:"log_duplicate_metrics"`
	LogDuplicateStreamInfo      bool     `yaml:"log_duplicate_stream_info" json:"log_duplicate_stream_info"`
	LogOTLPAttributeExpansion   bool     `yaml:"log_otlp_attribute_expansion" json:"log_otlp_attribute_expansion"`
	LimitedLogPushErrors        bool     `yaml:"limited_log_push_errors" json:"limited_log_push_errors"`
}

// ShardFactor is the number of shard buckets that data objects divide a
// tenant's streams into. It must be a power of two up to [MaxShardFactor].
// Zero means the default, [streams.DefaultShardBuckets].
type ShardFactor uint32

// MaxShardFactor is the largest [ShardFactor] that [ShardFactor.Validate]
// accepts.
const MaxShardFactor = 256

// Layout returns the shard layout for f. Zero gives
// [streams.DefaultShardLayout]. Layout returns an error if f is not a valid
// [streams.ShardLayout] bucket count.
func (f ShardFactor) Layout() (streams.ShardLayout, error) {
	if f == 0 {
		return streams.DefaultShardLayout(), nil
	}
	return streams.ShardLayoutFromBuckets(uint32(f))
}

// Validate returns an error if f is not zero or a power of two up to
// [MaxShardFactor].
func (f ShardFactor) Validate() error {
	// Layout accepts every power of two up to 65536, the limit of
	// [streams.ShardLayout]. Check the maximum first, so that a larger factor
	// reports MaxShardFactor and not that limit.
	if f > MaxShardFactor {
		return fmt.Errorf("shard factor %d is more than the maximum %d", f, MaxShardFactor)
	}
	_, err := f.Layout()
	return err
}

// String implements flag.Value.
func (f ShardFactor) String() string { return strconv.FormatUint(uint64(f), 10) }

// Set implements flag.Value.
func (f *ShardFactor) Set(v string) error {
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		return fmt.Errorf("parse shard factor %q: %w", v, err)
	}
	*f = ShardFactor(n)
	return nil
}

type FieldDetectorConfig struct {
	Fields map[string][]string `yaml:"fields,omitempty" json:"fields,omitempty"`
}

// SortKeyFqn is a fully-qualified sort key of the form "type:name".
// Currently only the "label" type is supported (e.g. "label:service_name").
type SortKeyFqn string

// Type returns the type component of the SortKeyFqn (e.g. "label").
func (f SortKeyFqn) Type() string {
	typ, _, _ := strings.Cut(string(f), ":")
	return typ
}

// Name returns the name component of the SortKeyFqn (e.g. "service_name").
func (f SortKeyFqn) Name() string {
	_, name, _ := strings.Cut(string(f), ":")
	return name
}

// Validate checks that the SortKeyFqn is well-formed and uses a supported type.
func (f SortKeyFqn) Validate() error {
	typ, name, ok := strings.Cut(string(f), ":")
	if !ok || name == "" {
		return fmt.Errorf("%q is not a valid SortKeyFqn — expected \"label:<name>\"", f)
	}
	if typ != "label" {
		return fmt.Errorf("%q has unsupported type %q — only \"label\" is currently supported", f, typ)
	}
	return nil
}

// SortSchema is an ordered list of SortKeyFqn sort keys for a tenant.
// The timestamp is always implicitly appended as the final sort key.
// An empty schema means "use DefaultSortSchema".
type SortSchema []SortKeyFqn

// DefaultSortSchema is the broad default schema used when no tenant-specific schema is configured.
var DefaultSortSchema = SortSchema{"label:service_name"}

// Validate checks that the sort schema is well-formed.
// An empty schema is valid (callers fall back to DefaultSortSchema).
func (s SortSchema) Validate() error {
	seen := make(map[SortKeyFqn]struct{}, len(s))
	for _, fqn := range s {
		if err := fqn.Validate(); err != nil {
			return fmt.Errorf("sort_schema: %w", err)
		}
		if _, dup := seen[fqn]; dup {
			return fmt.Errorf("sort_schema entry %q is duplicated", fqn)
		}
		seen[fqn] = struct{}{}
	}
	return nil
}

// String implements flag.Value.
func (s SortSchema) String() string {
	parts := make([]string, len(s))
	for i, fqn := range s {
		parts[i] = string(fqn)
	}
	return strings.Join(parts, ",")
}

// Set implements flag.Value. Each call overwrites any previous value.
// Input is a comma-separated list of SortKeyFqn values.
func (s *SortSchema) Set(v string) error {
	*s = nil
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		*s = append(*s, SortKeyFqn(part))
	}
	return nil
}

type StreamRetention struct {
	Period   model.Duration    `yaml:"period" json:"period" doc:"description:Retention period applied to the log lines matching the selector."`
	Priority int               `yaml:"priority" json:"priority" doc:"description:The larger the value, the higher the priority."`
	Selector string            `yaml:"selector" json:"selector" doc:"description:Stream selector expression."`
	Matchers []*labels.Matcher `yaml:"-" json:"-"` // populated during validation.
}

// RegisterFlags adds the flags required to config this to the given FlagSet
func (l *Limits) RegisterFlags(f *flag.FlagSet) {
	f.StringVar(&l.IngestionRateStrategy, "distributor.ingestion-rate-limit-strategy", "global", "Whether the ingestion rate limit should be applied individually to each distributor instance (local), or evenly shared across the cluster (global). The ingestion rate strategy cannot be overridden on a per-tenant basis.\n- local: enforces the limit on a per distributor basis. The actual effective rate limit will be N times higher, where N is the number of distributor replicas.\n- global: enforces the limit globally, configuring a per-distributor local rate limiter as 'ingestion_rate / N', where N is the number of distributor replicas (it's automatically adjusted if the number of replicas change). The global strategy requires the distributors to form their own ring, which is used to keep track of the current number of healthy distributor replicas.")
	f.Float64Var(&l.IngestionRateMB, "distributor.ingestion-rate-limit-mb", 4, "Per-user ingestion rate limit in sample size per second. Sample size includes size of the logs line and the size of structured metadata labels. Units in MB.")
	f.Float64Var(&l.IngestionBurstSizeMB, "distributor.ingestion-burst-size-mb", 6, "Per-user allowed ingestion burst size (in sample size). Units in MB. The burst size refers to the per-distributor local rate limiter even in the case of the 'global' strategy, and should be set at least to the maximum logs size expected in a single push request.")

	_ = l.MaxLineSize.Set("256KB")
	f.Var(&l.MaxLineSize, "distributor.max-line-size", "Maximum line size on ingestion path. Example: 256kb. Any log line exceeding this limit will be discarded unless `distributor.max-line-size-truncate` is set, in which case it is truncated rather than discarded completely. There is no limit when set to 0.")
	f.BoolVar(&l.MaxLineSizeTruncate, "distributor.max-line-size-truncate", false, "Whether to truncate lines that exceed max_line_size.")
	f.StringVar(&l.MaxLineSizeTruncateIdentifier, "distributor.max-line-size-truncate-identifier", "", "Identifier that is added at the end of a truncated log line.")

	_ = l.MaxPushSize.Set("2GB")
	f.Var(&l.MaxPushSize, "distributor.max-push-size", "The maximum size of a Push request.")
	f.IntVar(&l.MaxLabelNameLength, "validation.max-length-label-name", 1024, "Maximum length accepted for label names.")
	f.IntVar(&l.MaxLabelValueLength, "validation.max-length-label-value", 2048, "Maximum length accepted for label value. This setting also applies to the metric name.")
	f.IntVar(&l.MaxLabelNamesPerSeries, "validation.max-label-names-per-series", 15, "Maximum number of label names per series.")
	f.BoolVar(&l.RejectOldSamples, "validation.reject-old-samples", true, "Whether or not old samples will be rejected.")
	f.BoolVar(&l.IncrementDuplicateTimestamp, "validation.increment-duplicate-timestamps", false, "Alter the log line timestamp during ingestion when the timestamp is the same as the previous entry for the same stream. When enabled, if a log line in a push request has the same timestamp as the previous line for the same stream, one nanosecond is added to the log line. This will preserve the received order of log lines with the exact same timestamp when they are queried, by slightly altering their stored timestamp. NOTE: This is imperfect, because Loki accepts out of order writes, and another push request for the same stream could contain duplicate timestamps to existing entries and they will not be incremented.")
	l.DiscoverServiceName = []string{
		"service",
		"app",
		"application",
		"app_name",
		"name",
		"app_kubernetes_io_name",
		"container",
		"container_name",
		"k8s_container_name",
		"component",
		"workload",
		"job",
		"k8s_job_name",
	}
	f.Var((*dskit_flagext.StringSlice)(&l.DiscoverServiceName), "validation.discover-service-name", "If no service_name label exists, Loki maps a single label from the configured list to service_name. If none of the configured labels exist in the stream, label is set to unknown_service. Empty list disables setting the label.")
	f.BoolVar(&l.DiscoverLogLevels, "validation.discover-log-levels", true, fmt.Sprintf("Discover the log level of each entry during ingestion and add it to Structured Metadata as %s, unless it is already present. The level is read from the first stream label or Structured Metadata field whose name is in log_level_fields (default: %s). Otherwise it is derived from the OTLP severity number, or from the log line: a JSON or logfmt field named in log_level_fields, then keywords. Recognized values (case insensitive) are normalized to 'trace', 'debug', 'info', 'warn', 'error', 'critical' or 'fatal'.", constants.LevelLabel, strings.Join(DefaultAllowedLevelFields, ", ")))
	l.LogLevelFields = make([]string, len(DefaultAllowedLevelFields))
	copy(l.LogLevelFields, DefaultAllowedLevelFields)
	f.Var((*dskit_flagext.StringSlice)(&l.LogLevelFields), "validation.log-level-fields", "Field name to use for log levels. If not set, log level would be detected based on pre-defined labels as mentioned above.")
	f.IntVar(&l.LogLevelFromJSONMaxDepth, "validation.log-level-from-json-max-depth", 2, "Maximum depth to search for log level fields in JSON logs. A value of 0 or less means unlimited depth. Default is 2 which searches the first 2 levels of the JSON object.")

	_ = l.RejectOldSamplesMaxAge.Set("7d")
	f.Var(&l.RejectOldSamplesMaxAge, "validation.reject-old-samples.max-age", "Maximum accepted sample age before rejecting.")
	_ = l.CreationGracePeriod.Set("10m")
	f.Var(&l.CreationGracePeriod, "validation.create-grace-period", "Duration which table will be created/deleted before/after it's needed; we won't accept sample from before this time.")
	f.IntVar(&l.MaxEntriesLimitPerQuery, "validation.max-entries-limit", 5000, "Maximum number of log entries that will be returned for a query.")

	f.BoolVar(&l.UseOwnedStreamCount, "ingester.use-owned-stream-count", false, "When true an ingester takes into account only the streams that it owns according to the ring while applying the stream limit.")
	f.BoolVar(&l.DelegateStreamLimits, "limits.delegate-stream-limits-enabled", false, "When enabled, the ingester skips stream count limit checks for the tenant, delegating them entirely to the ingest-limits service. Requires ingest-limits service to be enabled. When this limit is not set, the deprecated ingester-wide setting -ingester.delegate-stream-limits-enabled provides its default.")
	f.IntVar(&l.MaxLocalStreamsPerUser, "ingester.max-streams-per-user", 0, "Maximum number of active streams per user, per ingester. 0 to disable.")
	f.IntVar(&l.MaxGlobalStreamsPerUser, "ingester.max-global-streams-per-user", 5000, "Maximum number of active streams per user, across the cluster. 0 to disable. When the global limit is enabled, each ingester is configured with a dynamic local limit based on the replication factor and the current number of healthy ingesters, and is kept updated whenever the number of ingesters change.")

	_ = l.PerStreamRateLimit.Set(strconv.Itoa(defaultPerStreamRateLimit))
	f.Var(&l.PerStreamRateLimit, "ingester.per-stream-rate-limit", "Maximum byte rate per second per stream, also expressible in human readable forms (1MB, 256KB, etc).")
	_ = l.PerStreamRateLimitBurst.Set(strconv.Itoa(defaultPerStreamBurstLimit))
	f.Var(&l.PerStreamRateLimitBurst, "ingester.per-stream-rate-limit-burst", "Maximum burst bytes per stream, also expressible in human readable forms (1MB, 256KB, etc). This is how far above the rate limit a stream can 'burst' before the stream is limited.")

	_ = l.MaxQueryLength.Set("721h")
	f.Var(&l.MaxQueryLength, "store.max-query-length", "The limit to length of chunk store queries. 0 to disable.")
	f.IntVar(&l.MaxQueryIntermediateSeries, "querier.max-query-intermediate-series", 0, "Experimental: Limit the maximum number of intermediate series that a query may hold while it evaluates a metric query. 0 to disable. Otherwise a query is never limited below -querier.max-query-series.")
	f.IntVar(&l.MaxQuerySeries, "querier.max-query-series", 500, "Limit the maximum of unique series that is returned by a metric query. When the limit is reached an error is returned.")
	_ = l.MaxQueryRange.Set("0s")
	f.Var(&l.MaxQueryRange, "querier.max-query-range", "Limit the length of the [range] inside a range query. Default is 0 or unlimited")
	_ = l.QueryTimeout.Set(DefaultPerTenantQueryTimeout)
	f.Var(&l.QueryTimeout, "querier.query-timeout", "Timeout when querying backends (ingesters or storage) during the execution of a query request. When a specific per-tenant timeout is used, the global timeout is ignored.")
	f.BoolVar(&l.StreamFirstExecutionEnabled, "querier.stream-first-execution-enabled", false, "When enabled, Loki evaluates eligible metric queries in stream-first order, which reads samples one stream at a time instead of in timestamp order. The query-frontend and the querier read this setting.")
	f.Var(&l.DataObjQueryStartTime, "querier.dataobj-query-start-time", "Experimental: Time, inclusive, from which stream-first metric queries read data objects. When the tenant's retention period (retention_period, -store.retention) is above 0, queries do not read data objects older than now minus that period. The query-frontend and the querier read this setting. 0 disables it.")
	_ = l.DataObjMaxBytesPerShard.Set(strconv.FormatInt(DefaultDataObjMaxBytesPerShard, 10))
	f.Var(&l.DataObjMaxBytesPerShard, "querier.dataobj-max-bytes-per-shard", "Experimental: Target maximum number of bytes assigned to a single sharded query that reads data objects. Also expressible in human readable forms (1GB, etc). Note: This is a _target_ and not an absolute limit. The query-frontend reads this setting. The query-frontend uses it only with the power-of-two sharding strategy. The bounded strategy uses -querier.tsdb-max-bytes-per-shard.")

	_ = l.MaxQueryLookback.Set("0s")
	f.Var(&l.MaxQueryLookback, "querier.max-query-lookback", "Limit how far back in time series data and metadata can be queried, up until lookback duration ago. This limit is enforced in the query frontend, the querier and the ruler. If the requested time range is outside the allowed range, the request will not fail, but will be modified to only query data within the allowed time range. The default value of 0 does not set a limit.")
	f.IntVar(&l.MaxQueryParallelism, "querier.max-query-parallelism", 32, "Maximum number of queries that will be scheduled in parallel by the frontend.")
	f.IntVar(&l.TSDBMaxQueryParallelism, "querier.tsdb-max-query-parallelism", 128, "Maximum number of queries will be scheduled in parallel by the frontend for TSDB schemas.")
	_ = l.TSDBMaxBytesPerShard.Set(strconv.Itoa(DefaultTSDBMaxBytesPerShard))
	f.Var(&l.TSDBMaxBytesPerShard, "querier.tsdb-max-bytes-per-shard", "Target maximum number of bytes assigned to a single sharded query that reads chunks. Also expressible in human readable forms (1GB, etc). Note: This is a _target_ and not an absolute limit. The actual limit can be higher, but the query planner will try to build shards up to this limit. The bounded sharding strategy also uses this setting for queries that read data objects.")
	f.StringVar(
		&l.TSDBShardingStrategy,
		"limits.tsdb-sharding-strategy",
		logql.PowerOfTwoVersion.String(),
		fmt.Sprintf(
			"sharding strategy to use in query planning. Suggested to use %s once all nodes can recognize it.",
			logql.BoundedVersion.String(),
		),
	)
	f.BoolVar(&l.TSDBPrecomputeChunks, "querier.tsdb-precompute-chunks", false, "Precompute chunks for TSDB queries. This can improve query performance at the cost of increased memory usage by computing chunks once during planning, reducing index calls.")
	f.IntVar(&l.CardinalityLimit, "store.cardinality-limit", 1e5, "Cardinality limit for index queries.")
	f.IntVar(&l.MaxStreamsMatchersPerQuery, "querier.max-streams-matcher-per-query", 1000, "Maximum number of stream matchers per query.")
	f.IntVar(&l.MaxConcurrentTailRequests, "querier.max-concurrent-tail-requests", 10, "Maximum number of concurrent tail requests.")

	_ = l.MinShardingLookback.Set("0s")
	f.Var(&l.MinShardingLookback, "frontend.min-sharding-lookback", "Limit queries that can be sharded. Queries within the time range of now and now minus this sharding lookback are not sharded. The default value of 0s disables the lookback, causing sharding of all queries at all times.")

	f.Var(&l.MaxQueryBytesRead, "frontend.max-query-bytes-read", "Max number of bytes a query can fetch. Enforced in log and metric queries only when TSDB is used. This limit is not enforced on log queries without filters. The default value of 0 disables this limit.")

	_ = l.MaxQuerierBytesRead.Set("150GB")
	f.Var(&l.MaxQuerierBytesRead, "frontend.max-querier-bytes-read", "Max number of bytes a query can fetch after splitting and sharding. Enforced in log and metric queries only when TSDB is used. This limit is not enforced on log queries without filters. The default value of 0 disables this limit.")

	_ = l.MaxCacheFreshness.Set("10m")
	f.Var(&l.MaxCacheFreshness, "frontend.max-cache-freshness", "Most recent allowed cacheable result per-tenant, to prevent caching very recent results that might still be in flux.")

	_ = l.MaxMetadataCacheFreshness.Set("24h")
	f.Var(&l.MaxMetadataCacheFreshness, "frontend.max-metadata-cache-freshness", "Do not cache metadata request if the end time is within the frontend.max-metadata-cache-freshness window. Set this to 0 to apply no such limits. Defaults to 24h.")

	_ = l.MaxStatsCacheFreshness.Set("10m")
	f.Var(&l.MaxStatsCacheFreshness, "frontend.max-stats-cache-freshness", "Do not cache requests with an end time that falls within Now minus this duration. 0 disables this feature (default).")

	f.UintVar(&l.MaxQueriersPerTenant, "frontend.max-queriers-per-tenant", 0, "Maximum number of queriers that can handle requests for a single tenant. If set to 0 or value higher than number of available queriers, *all* queriers will handle requests for the tenant. Each frontend (or query-scheduler, if used) will select the same set of queriers for the same tenant (given that all queriers are connected to all frontends / query-schedulers). This option only works with queriers connecting to the query-frontend / query-scheduler, not when using downstream URL.")
	f.Float64Var(&l.MaxQueryCapacity, "frontend.max-query-capacity", 0, "How much of the available query capacity (\"querier\" components) can be used by a single tenant. Allowed values are 0.0 to 1.0. For example, setting this to 0.5 would allow a tenant to use half of the available queriers for processing the query workload. If set to 0, query capacity is determined by frontend.max-queriers-per-tenant. When both frontend.max-queriers-per-tenant and frontend.max-query-capacity are configured, smaller value of the resulting querier replica count is considered: min(frontend.max-queriers-per-tenant, ceil(querier_replicas * frontend.max-query-capacity)). *All* queriers will handle requests for the tenant if neither limits are applied. This option only works with queriers connecting to the query-frontend / query-scheduler, not when using downstream URL. Use this feature in a multi-tenant setup where you need to limit query capacity for certain tenants.")
	f.IntVar(&l.QueryReadyIndexNumDays, "store.query-ready-index-num-days", 0, "Number of days of index to be kept always downloaded for queries. Applies only to per user index in boltdb-shipper index store. 0 to disable.")

	f.IntVar(&l.RulerMaxRulesPerRuleGroup, "ruler.max-rules-per-rule-group", 0, "Maximum number of rules per rule group per-tenant. 0 to disable.")
	f.IntVar(&l.RulerMaxRuleGroupsPerTenant, "ruler.max-rule-groups-per-tenant", 0, "Maximum number of rule groups per-tenant. 0 to disable.")
	f.IntVar(&l.RulerTenantShardSize, "ruler.tenant-shard-size", 0, "The default tenant's shard size when shuffle-sharding is enabled in the ruler. When this setting is specified in the per-tenant overrides, a value of 0 disables shuffle sharding for the tenant.")

	_ = l.RetentionPeriod.Set("0s")
	f.Var(&l.RetentionPeriod, "store.retention", "Retention period to apply to stored data, only applies if retention_enabled is true in the compactor config. As of version 2.8.0, a zero value of 0 or 0s disables retention. In previous releases, Loki did not properly honor a zero value to disable retention and a really large value should be used instead.")

	_ = l.QuerySplitDuration.Set("1h")
	f.Var(&l.QuerySplitDuration, "querier.split-queries-by-interval", "Split queries by a time interval and execute in parallel. The value 0 disables splitting by time. This also determines how cache keys are chosen when result caching is enabled.")
	_ = l.InstantMetricQuerySplitDuration.Set("1h")
	f.Var(&l.InstantMetricQuerySplitDuration, "querier.split-instant-metric-queries-by-interval", "Split instant metric queries by a time interval and execute in parallel. The value 0 disables splitting instant metric queries by time. This also determines how cache keys are chosen when instant metric query result caching is enabled.")

	_ = l.MetadataQuerySplitDuration.Set("24h")
	f.Var(&l.MetadataQuerySplitDuration, "querier.split-metadata-queries-by-interval", "Split metadata queries by a time interval and execute in parallel. The value 0 disables splitting metadata queries by time. This also determines how cache keys are chosen when label/series result caching is enabled.")

	_ = l.RecentMetadataQuerySplitDuration.Set("1h")
	f.Var(&l.RecentMetadataQuerySplitDuration, "experimental.querier.split-recent-metadata-queries-by-interval", "Experimental. Split interval to use for the portion of metadata request that falls within `recent_metadata_query_window`. Rest of the request which is outside the window still uses `split_metadata_queries_by_interval`. If set to 0, the entire request defaults to using a split interval of `split_metadata_queries_by_interval.`.")

	f.Var(&l.RecentMetadataQueryWindow, "experimental.querier.recent-metadata-query-window", "Experimental. Metadata query window inside which `split_recent_metadata_queries_by_interval` gets applied, portion of the metadata request that falls in this window is split using `split_recent_metadata_queries_by_interval`. The value 0 disables using a different split interval for recent metadata queries.\n\nThis is added to improve cacheability of recent metadata queries. Query split interval also determines the interval used in cache key. The default split interval of 24h is useful for caching long queries, each cache key holding 1 day's results. But metadata queries are often shorter than 24h, to cache them effectively we need a smaller split interval. `recent_metadata_query_window` along with `split_recent_metadata_queries_by_interval` help configure a shorter split interval for recent metadata queries.")

	_ = l.IngesterQuerySplitDuration.Set("0s")
	f.Var(&l.IngesterQuerySplitDuration, "querier.split-ingester-queries-by-interval", "Interval to use for time-based splitting when a request is within the `query_ingesters_within` window; defaults to `split-queries-by-interval` by setting to 0.")

	f.StringVar(&l.DeletionMode, "compactor.deletion-mode", "filter-and-delete", "Deletion mode. Can be one of 'disabled', 'filter-only', or 'filter-and-delete'. When set to 'filter-only' or 'filter-and-delete', and if retention_enabled is true, then the log entry deletion API endpoints are available.")

	f.IntVar(&l.IndexGatewayShardSize, "index-gateway.shard-size", 0, "The shard size defines how many index gateways should be used by a tenant for querying. If the global shard factor is 0, the global shard factor is set to the deprecated -replication-factor for backwards compatibility reasons.")
	f.Float64Var(&l.IndexGatewayMaxCapacity, "index-gateway.max-capacity", 1.0, "Experimental. Defines a fraction (between 0.0 and 1.0) of the total index gateways available for a each tenant. A value of 0.0 has the same effect as 1.0, meaning all available index gateways. This setting only applies to simple mode.")

	f.BoolVar(&l.BloomGatewayEnabled, "bloom-gateway.enable-filtering", false, "Deprecated: Whether to use the bloom gateway component in the read path to filter chunks.")

	f.StringVar(&l.BloomBlockEncoding, "bloom-build.block-encoding", "none", "Deprecated: Compression algorithm for bloom block pages.")
	f.BoolVar(&l.BloomPrefetchBlocks, "bloom-build.prefetch-blocks", false, "Deprecated: Prefetch blocks on bloom gateways as soon as they are built.")

	_ = l.BloomMaxBlockSize.Set(defaultBloomBuildMaxBlockSize)
	f.Var(&l.BloomMaxBlockSize, "bloom-build.max-block-size",
		fmt.Sprintf(
			"Deprecated: The maximum bloom block size. A value of 0 sets an unlimited size. Default is %s. The actual block size might exceed this limit since blooms will be added to blocks until the block exceeds the maximum block size.",
			defaultBloomBuildMaxBlockSize,
		),
	)

	f.BoolVar(&l.BloomCreationEnabled, "bloom-build.enable", false, "Deprecated: Whether to create blooms for the tenant.")
	f.BoolVar(&l.DataObjCompactionEnabled, "dataobj-compaction.enable", false, "Experimental: Whether dataobj compaction runs for the tenant.")
	f.BoolVar(&l.DataObjDeletionSweepEnabled, "dataobj-compaction.deletion-sweep.enable", false, "Experimental: Whether the dataobj deletion sweep runs for the tenant. A sweep finds the objects of the tenant that no table of contents (ToC) file can reach. An object that two sweeps, at least 23 hours apart, both find unreachable is a deletion candidate. Sweeps delete the candidates, or only log them if -dataobj.compaction.deletion-sweep.dry-run is true. The sweep also needs -dataobj.compaction.deletion-sweep.enabled.")
	f.BoolVar(&l.DataObjRetentionEnabled, "dataobj-compaction.retention.enable", false, "Experimental: Whether the dataobj retention task runs for the tenant. The task deletes the table of contents (ToC) files of the windows that end at or before now minus -store.retention and 24h. It ignores -compactor.retention-enabled and the retention_stream limit. The task does not run if -store.retention is 0. It skips a -store.retention below 24h. The task deletes the ToCs, or only logs a summary of them if -dataobj.compaction.retention.dry-run is true. The task also needs -dataobj.compaction.retention.enabled and -dataobj-compaction.enable.")
	// The default is the lower bound of size level 5. Merges into level 5 and
	// above rewrite much data for little query benefit.
	_ = l.DataObjCompactionMaxLogsRunSizeUncompressedBytes.Set("8TB")
	f.Var(&l.DataObjCompactionMaxLogsRunSizeUncompressedBytes, "dataobj-compaction.max-logs-run-size-uncompressed-bytes", "Experimental: Exclusive upper bound of the uncompressed size of a run that dataobj log compaction writes for the tenant. Log compaction merges runs of a similar size in groups. It merges a group only if the summed size of its runs is below this value, and otherwise keeps the runs as they are. Units are powers of 2, so 1TB is 2^40 bytes. 0 means no maximum.")
	f.StringVar(&l.BloomPlanningStrategy, "bloom-build.planning-strategy", "split_keyspace_by_factor", "Deprecated: Bloom planning strategy to use in bloom creation. Can be one of: 'split_keyspace_by_factor', 'split_by_series_chunks_size'")
	f.IntVar(&l.BloomSplitSeriesKeyspaceBy, "bloom-build.split-keyspace-by", 256, "Deprecated: Only if `bloom-build.planning-strategy` is 'split'. Number of splits to create for the series keyspace when building blooms. The series keyspace is split into this many parts to parallelize bloom creation.")
	_ = l.BloomTaskTargetSeriesChunkSize.Set(defaultBloomTaskTargetChunkSize)
	f.Var(&l.BloomTaskTargetSeriesChunkSize, "bloom-build.split-target-series-chunk-size", fmt.Sprintf("Deprecated: Target chunk size in bytes for bloom tasks. Default is %s.", defaultBloomTaskTargetChunkSize))
	f.IntVar(&l.BloomBuildMaxBuilders, "bloom-build.max-builders", 0, "Deprecated: Maximum number of builders to use when building blooms. 0 allows unlimited builders.")
	f.DurationVar(&l.BloomBuilderResponseTimeout, "bloom-build.builder-response-timeout", 0, "Deprecated: Timeout for a builder to finish a task. If a builder does not respond within this time, it is considered failed and the task will be requeued. 0 disables the timeout.")
	f.IntVar(&l.BloomBuildTaskMaxRetries, "bloom-build.task-max-retries", 3, "Deprecated: Maximum number of retries for a failed task. If a task fails more than this number of times, it is considered failed and will not be retried. A value of 0 disables this limit.")

	_ = l.BloomMaxBloomSize.Set(defaultBloomBuildMaxBloomSize)
	f.Var(&l.BloomMaxBloomSize, "bloom-build.max-bloom-size",
		fmt.Sprintf(
			"Deprecated: The maximum bloom size per log stream. A log stream whose generated bloom filter exceeds this size will be discarded. A value of 0 sets an unlimited size. Default is %s.",
			defaultBloomBuildMaxBloomSize,
		),
	)

	l.ShardStreams.RegisterFlagsWithPrefix("shard-streams", f)
	f.IntVar(&l.VolumeMaxSeries, "limits.volume-max-series", 1000, "The default number of aggregated series or labels that can be returned from a log-volume endpoint")

	f.BoolVar(&l.AllowStructuredMetadata, "validation.allow-structured-metadata", true, "Allow user to send structured metadata (non-indexed labels) in push payload.")
	_ = l.MaxStructuredMetadataSize.Set(defaultMaxStructuredMetadataSize)
	f.Var(&l.MaxStructuredMetadataSize, "limits.max-structured-metadata-size", "Maximum size accepted for structured metadata per entry. Default: 64 kb. Any log line exceeding this limit will be discarded. There is no limit when unset or set to 0.")
	f.IntVar(&l.MaxStructuredMetadataEntriesCount, "limits.max-structured-metadata-entries-count", defaultMaxStructuredMetadataCount, "Maximum number of structured metadata entries per log line. Default: 128. Any log line exceeding this limit will be discarded. There is no limit when unset or set to 0.")
	f.BoolVar(&l.VolumeEnabled, "limits.volume-enabled", true, "Enable log volume endpoint.")

	f.Var(&l.BlockIngestionUntil, "limits.block-ingestion-until", "Block ingestion until the configured date. The time should be in RFC3339 format.")
	f.IntVar(&l.BlockIngestionStatusCode, "limits.block-ingestion-status-code", defaultBlockedIngestionStatusCode, "HTTP status code to return when ingestion is blocked. If 200, the ingestion will be blocked without returning an error to the client. By Default, a custom status code (260) is returned to the client along with an error message.")
	f.Var((*dskit_flagext.StringSlice)(&l.EnforcedLabels), "validation.enforced-labels", "List of labels that must be present in the stream. If any of the labels are missing, the stream will be discarded. This flag configures it globally for all tenants. Experimental.")
	l.PolicyEnforcedLabels = make(map[string][]string)

	f.IntVar(&l.IngestionPartitionsTenantShardSize, "limits.ingestion-partition-tenant-shard-size", 0, "The number of partitions a tenant's data should be sharded to when using kafka ingestion. Tenants are sharded across partitions using shuffle-sharding. 0 disables shuffle sharding and tenant is sharded across all partitions.")

	f.StringVar(&l.LoglineQueryMode, "logline-query.mode", "",
		"Logline filtering mode for the tenant: off, dry_run or live. Empty leaves it to the logline.query settings and the X-Logline-Index request header.")
	f.Int64Var(&l.LoglineQueryMinQueryBytesForIndex, "logline-query.min-query-bytes-for-index", defaultLoglineQueryMinQueryBytesForIndex,
		"Minimum index-stats bytes a query must cover before logline looks up hints for it. 0 disables the check. The default is low, so anyone with serious amounts of data might want to raise it.")
	f.BoolVar(&l.LoglineQueryGroupPlanning, "logline-query.group-planning", false,
		"Gate and look up hints once for each query that Grafana splits by time, using the query group headers that Grafana sends with every split.")

	_ = l.PatternIngesterTokenizableJSONFieldsDefault.Set("log,message,msg,msg_,_msg,content")
	f.Var(&l.PatternIngesterTokenizableJSONFieldsDefault, "limits.pattern-ingester-tokenizable-json-fields", "List of JSON fields that should be tokenized in the pattern ingester.")
	f.Var(&l.PatternIngesterTokenizableJSONFieldsAppend, "limits.pattern-ingester-tokenizable-json-fields-append", "List of JSON fields that should be appended to the default list of tokenizable fields in the pattern ingester.")
	f.Var(&l.PatternIngesterTokenizableJSONFieldsDelete, "limits.pattern-ingester-tokenizable-json-fields-delete", "List of JSON fields that should be deleted from the (default U append) list of tokenizable fields in the pattern ingester.")

	f.BoolVar(
		&l.MetricAggregationEnabled,
		"limits.aggregation-enabled",
		false,
		"Enable metric aggregation. When enabled, pushed streams will be sampled for bytes and line counts. These metrics will be written back into Loki as a special __aggregated_metric__ stream.",
	)
	f.BoolVar(
		&l.PatternPersistenceEnabled,
		"limits.pattern-persistence-enabled",
		false,
		"Enable persistence of patterns detected at ingest. When enabled, patterns for pushed streams will be written back into Loki as a special __pattern__ stream.",
	)
	f.Var(&l.PatternPersistenceGranularity, "limits.pattern-persistence-granularity", "The time granularity for persisting patterns. Controls how many data points are written when patterns are flushed. Set to 0 to use the default from the pattern ingester configuration.")
	f.Float64Var(
		&l.PatternRateThreshold,
		"limits.pattern-rate-threshold",
		1.0,
		"Minimum pattern rate (samples per second) required for a pattern to be persisted. Patterns with lower rates will be filtered out during persistence.",
	)

	f.DurationVar(&l.SimulatedPushLatency, "limits.simulated-push-latency", 0, "Simulated latency to add to push requests. This is used to test the performance of the write path under different latency conditions.")

	l.SortSchema = DefaultSortSchema
	l.DataObjShardFactor = streams.DefaultShardBuckets
	_ = l.DataObjBloomDenyList.Set("observed_timestamp")
	f.Var(&l.DataObjBloomDenyList, "limits.dataobj-bloom-deny-list", "Experimental: Comma-separated names of structured metadata columns that get no bloom filter in the data object index. An empty value denies no column.")
	f.Var(&l.DataObjShardFactor, "limits.dataobj-shard-factor", fmt.Sprintf("Experimental: Number of stream shard buckets in new data objects. Must be a power of two from 1 to %d.", MaxShardFactor))
	_ = l.DataObjLateLogsThreshold.Set("0s")
	f.Var(&l.DataObjLateLogsThreshold, "limits.dataobj-late-logs-threshold", "Experimental: Age of a log line, measured at the time its Kafka record was written, above which the dataobj-builder writes the line to a separate data object. 0 turns the separation off.")
	f.BoolVar(&l.DataObjBuilderEnabled, "limits.dataobj-builder-enabled", false, "Experimental: Whether the dataobj-builder builds data objects for the tenant. If false, the dataobj-builder drops the records of the tenant and commits their offsets. Enabling it again does not rebuild them. Data objects that the builder already wrote stay as they are. A tenant that has no override uses this default.")
	f.IntVar(&l.TSDBShardedIndexShardFactor, "limits.tsdb-sharded-index-shard-factor", 0, "Experimental: Number of fingerprint-range files the compactor splits the tenant's index into in the sharded_path_prefix of a schema period. 0 and 1 write a single file; larger values must be powers of two.")

	f.Var(&l.SortSchema, "limits.sort-schema", "Experimental: Ordered, comma-separated sort keys for data objects, as `label:<name>,...`. Only the label type is currently supported. Defaults to "+DefaultSortSchema.String()+".")

	f.BoolVar(&l.LogStreamCreation, "operation-config.log-stream-creation", false, "Log every new stream created by a push request (very verbose, recommend to enable via runtime config only).")
	f.BoolVar(&l.LogPushRequest, "operation-config.log-push-request", false, "Log every push request (very verbose, recommend to enable via runtime config only).")
	f.BoolVar(&l.LogHashOfLabels, "operation-config.log-hash-of-labels", false, "Log a commutative hash of the labels for all streams in a push request. In some cases this can potentially be used as an identifier of the agent sending the stream. Calculating hashes is epensive so only enable as needed.")
	f.BoolVar(&l.LogPushRequestStreams, "operation-config.log-push-request-streams", false, "Log every stream in a push request (very verbose, recommend to enable via runtime config only).")
	f.Var((*dskit_flagext.StringSlice)(&l.FilterPushRequestStreamsIPs), "operation-config.filter-push-request-streams-ips", "Only show streams that match a provided IP address, LogPushRequestStreams must be enabled. Can be used multiple times to filter by multiple IPs.")
	f.BoolVar(&l.LogServiceNameDiscovery, "operation-config.log-service-name-discovery", false, "Log service name discovery (very verbose, recommend to enable via runtime config only).")
	f.BoolVar(&l.LogDuplicateMetrics, "operation-config.log-duplicate-metrics", false, "Log metrics for duplicate lines received.")
	f.BoolVar(&l.LogDuplicateStreamInfo, "operation-config.log-duplicate-stream-info", false, "Log stream info for duplicate lines received")
	f.BoolVar(&l.LogOTLPAttributeExpansion, "operation-config.log-otlp-attribute-expansion", false, "Log which OTLP resource and scope attributes are expanded into structured metadata, for a rate limited subset of push requests. Only attribute names and sizes are logged, never values.")
	f.BoolVar(&l.LimitedLogPushErrors, "operation-config.limited-log-push-errors", true, "Log push errors with a rate limited logger, will show client push errors without overly spamming logs.")
}

// SetGlobalOTLPConfig set GlobalOTLPConfig which is used while unmarshaling per-tenant otlp config to use the default list of resource attributes picked as index labels.
func (l *Limits) SetGlobalOTLPConfig(cfg otlplabels.GlobalOTLPConfig) {
	l.GlobalOTLPConfig = cfg
	if l.OTLPConfig == nil {
		l.OTLPConfig = &otlplabels.OTLPConfig{}
	}
	l.OTLPConfig.ApplyGlobalOTLPConfig(cfg)
}

// SetDefaultPolicyStreamMapping sets DefaultPolicyStreamMapping which is used while unmarshaling per-tenant policy stream mappings to use the default mappings.
func (l *Limits) SetDefaultPolicyStreamMapping(cfg PolicyStreamMapping) error {
	l.DefaultPolicyStreamMapping = cfg
	return l.PolicyStreamMapping.ApplyDefaultPolicyStreamMappings(cfg)
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (l *Limits) UnmarshalYAML(value *yaml.Node) error {
	// We want to set c to the defaults and then overwrite it with the input.
	// To make unmarshal fill the plain data struct rather than calling UnmarshalYAML
	// again, we have to hide it using a type indirection.  See prometheus/config.
	type plain Limits

	defaultLimits := defaultLimits.Load()

	// During startup we wont have a default value so we don't want to overwrite them
	if defaultLimits != nil {
		b, err := yaml.Marshal(defaultLimits)
		if err != nil {
			return errors.Wrap(err, "cloning limits (marshaling)")
		}
		if err := yaml.Unmarshal(b, (*plain)(l)); err != nil {
			return errors.Wrap(err, "cloning limits (unmarshaling)")
		}
		// set the otlp config to nil, which would help to detect later if it was set in the tenant override
		l.OTLPConfig = nil
	}
	if err := value.Decode((*plain)(l)); err != nil {
		return err
	}

	if defaultLimits != nil {
		if l.OTLPConfig == nil {
			// no change in per-tenant OTLP config, copy the existing default config
			l.OTLPConfig = defaultLimits.OTLPConfig
		} else {
			// apply relevant bits from global otlp config
			l.OTLPConfig.ApplyGlobalOTLPConfig(defaultLimits.GlobalOTLPConfig)
		}
		// apply default policy stream mappings
		if err := l.PolicyStreamMapping.ApplyDefaultPolicyStreamMappings(defaultLimits.DefaultPolicyStreamMapping); err != nil {
			return errors.Wrap(err, "applying default policy stream mappings")
		}
	}
	return nil
}

// Validate validates that this limits config is valid.
func (l *Limits) Validate() error {
	switch l.LoglineQueryMode {
	case "", "off", "dry_run", "live":
	default:
		return fmt.Errorf("invalid logline_query_mode %q: must be one of off, dry_run, live, or empty", l.LoglineQueryMode)
	}
	if l.LoglineQueryMinQueryBytesForIndex < 0 {
		return fmt.Errorf("logline_query_min_query_bytes_for_index must be >= 0, got %d", l.LoglineQueryMinQueryBytesForIndex)
	}

	if l.MaxQueryIntermediateSeries < 0 {
		return fmt.Errorf("max_query_intermediate_series must be >= 0, got %d", l.MaxQueryIntermediateSeries)
	}

	if l.StreamRetention != nil {
		for i, rule := range l.StreamRetention {
			matchers, err := syntax.ParseMatchers(rule.Selector, true)
			if err != nil {
				return fmt.Errorf("invalid labels matchers: %w", err)
			}
			if time.Duration(rule.Period) < 24*time.Hour {
				return fmt.Errorf("retention period must be >= 24h was %s", rule.Period)
			}
			// populate matchers during validation
			l.StreamRetention[i].Matchers = matchers
		}
	}

	if l.PolicyStreamMapping != nil {
		if err := l.PolicyStreamMapping.Validate(); err != nil {
			return err
		}
	}

	if err := l.ShardStreams.Validate(); err != nil {
		return err
	}

	for policy, pl := range l.PolicyOverrideLimits {
		if err := pl.Validate(); err != nil {
			return fmt.Errorf("policy_override_limits[%q]: %w", policy, err)
		}
	}

	if _, err := deletionmode.ParseMode(l.DeletionMode); err != nil {
		return err
	}

	if l.MaxQueryCapacity < 0 {
		level.Warn(util_log.Logger).Log("msg", "setting frontend.max-query-capacity to 0 as it is configured to a value less than 0")
		l.MaxQueryCapacity = 0
	}

	if l.MaxQueryCapacity > 1 {
		level.Warn(util_log.Logger).Log("msg", "setting frontend.max-query-capacity to 1 as it is configured to a value greater than 1")
		l.MaxQueryCapacity = 1
	}

	if l.OTLPConfig != nil {
		if err := l.OTLPConfig.Validate(); err != nil {
			return err
		}
	}

	if _, err := logql.ParseShardVersion(l.TSDBShardingStrategy); err != nil {
		return errors.Wrap(err, "invalid tsdb sharding strategy")
	}

	if _, err := compression.ParseCodec(l.BloomBlockEncoding); err != nil {
		return err
	}

	if l.TSDBMaxBytesPerShard <= 0 {
		return errors.New("querier.tsdb-max-bytes-per-shard must be greater than 0")
	}

	if l.DataObjMaxBytesPerShard <= 0 {
		return errors.New("querier.dataobj-max-bytes-per-shard must be greater than 0")
	}

	if err := l.SortSchema.Validate(); err != nil {
		return fmt.Errorf("sort_schema: %w", err)
	}

	if l.DataObjLateLogsThreshold < 0 {
		return errors.New("dataobj_late_logs_threshold must not be negative")
	}
	if err := l.DataObjShardFactor.Validate(); err != nil {
		return fmt.Errorf("dataobj_shard_factor: %w", err)
	}

	if f := l.TSDBShardedIndexShardFactor; f < 0 || f&(f-1) != 0 {
		return fmt.Errorf("tsdb_sharded_index_shard_factor must be 0, 1 or a power of two, got %d", f)
	}

	return nil
}

// When we load YAML from disk, we want the various per-customer limits
// to default to any values specified on the command line, not default
// command line values.  This global contains those values.  I (Tom) cannot
// find a nicer way I'm afraid.
// Atomic because a process running more than one Loki instance, as the
// integration tests do, sets it while another instance is reloading its runtime
// config. Only ever replaced as a whole, never mutated once published.
var defaultLimits atomic.Pointer[Limits]

// SetDefaultLimitsForYAMLUnmarshalling sets global default limits, used when loading
// Limits from YAML files. This is used to ensure per-tenant limits are defaulted to
// those values.
func SetDefaultLimitsForYAMLUnmarshalling(defaults Limits) {
	defaultLimits.Store(&defaults)
}

func DefaultLimits() *Overrides {
	l := Limits{}
	dskitflagext.DefaultValues(&l)
	o, _ := NewOverrides(l, nil)
	return o
}

type TenantLimits interface {
	// TenantLimits is a function that returns limits for given tenant, or
	// nil, if there are no tenant-specific limits.
	TenantLimits(userID string) *Limits
	// AllByUserID gets a mapping of all tenant IDs and limits for that user
	AllByUserID() map[string]*Limits
}

// Overrides periodically fetch a set of per-user overrides, and provides convenience
// functions for fetching the correct value.
type Overrides struct {
	defaultLimits *Limits
	tenantLimits  TenantLimits
}

// NewOverrides makes a new Overrides.
func NewOverrides(defaults Limits, tenantLimits TenantLimits) (*Overrides, error) {
	return &Overrides{
		tenantLimits:  tenantLimits,
		defaultLimits: &defaults,
	}, nil
}

func (o *Overrides) AllByUserID() map[string]*Limits {
	if o.tenantLimits != nil {
		return o.tenantLimits.AllByUserID()
	}
	return nil
}

// IngestionRateStrategy returns whether the ingestion rate limit should be individually applied
// to each distributor instance (local) or evenly shared across the cluster (global).
func (o *Overrides) IngestionRateStrategy() string {
	// The ingestion rate strategy can't be overridden on a per-tenant basis,
	// so here we just pick the value for a not-existing user ID (empty string).
	return o.getOverridesForUser("").IngestionRateStrategy
}

// IngestionRateBytes returns the limit on ingester rate (MBs per second).
func (o *Overrides) IngestionRateBytes(userID string) float64 {
	return o.getOverridesForUser(userID).IngestionRateMB * bytesInMB
}

// IngestionBurstSizeBytes returns the burst size for ingestion rate.
func (o *Overrides) IngestionBurstSizeBytes(userID string) int {
	return int(o.getOverridesForUser(userID).IngestionBurstSizeMB * bytesInMB)
}

// MaxLabelNameLength returns maximum length a label name can be.
func (o *Overrides) MaxLabelNameLength(userID string) int {
	return o.getOverridesForUser(userID).MaxLabelNameLength
}

// MaxLabelValueLength returns maximum length a label value can be. This also is
// the maximum length of a metric name.
func (o *Overrides) MaxLabelValueLength(userID string) int {
	return o.getOverridesForUser(userID).MaxLabelValueLength
}

// MaxLabelNamesPerSeries returns maximum number of label/value pairs timeseries.
func (o *Overrides) MaxLabelNamesPerSeries(userID string) int {
	return o.getOverridesForUser(userID).MaxLabelNamesPerSeries
}

// RejectOldSamples returns true when we should reject samples older than certain
// age.
func (o *Overrides) RejectOldSamples(userID string) bool {
	return o.getOverridesForUser(userID).RejectOldSamples
}

// RejectOldSamplesMaxAge returns the age at which samples should be rejected.
func (o *Overrides) RejectOldSamplesMaxAge(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).RejectOldSamplesMaxAge)
}

// CreationGracePeriod is misnamed, and actually returns how far into the future
// we should accept samples.
func (o *Overrides) CreationGracePeriod(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).CreationGracePeriod)
}

func (o *Overrides) UseOwnedStreamCount(userID string) bool {
	return o.getOverridesForUser(userID).UseOwnedStreamCount
}

// DelegateStreamLimits returns whether the ingester skips its stream count limit checks for
// the user, because the ingest-limits service enforces them instead.
func (o *Overrides) DelegateStreamLimits(userID string) bool {
	return o.getOverridesForUser(userID).DelegateStreamLimits
}

// MaxLocalStreamsPerUser returns the maximum number of streams a user is allowed to store
// in a single ingester.
func (o *Overrides) MaxLocalStreamsPerUser(userID string) int {
	return o.getOverridesForUser(userID).MaxLocalStreamsPerUser
}

// MaxGlobalStreamsPerUser returns the maximum number of streams a user is allowed to store
// across the cluster.
func (o *Overrides) MaxGlobalStreamsPerUser(userID string) int {
	return o.getOverridesForUser(userID).MaxGlobalStreamsPerUser
}

// MaxQueryLength returns the limit of the length (in time) of a query.
func (o *Overrides) MaxQueryLength(_ context.Context, userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).MaxQueryLength)
}

// MaxQuerySeries returns the limit of the series of metric queries.
func (o *Overrides) MaxQuerySeries(userID string) int {
	return o.getOverridesForUser(userID).MaxQuerySeries
}

// MaxQueryIntermediateSeries returns the limit of the intermediate series a query may hold.
func (o *Overrides) MaxQueryIntermediateSeries(userID string) int {
	return o.getOverridesForUser(userID).MaxQueryIntermediateSeries
}

// MaxQueryRange returns the limit for the max [range] value that can be in a range query
func (o *Overrides) MaxQueryRange(_ context.Context, userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).MaxQueryRange)
}

// MaxQueriersPerUser returns the maximum number of queriers that can handle requests for this user.
func (o *Overrides) MaxQueriersPerUser(userID string) uint {
	return o.getOverridesForUser(userID).MaxQueriersPerTenant
}

// MaxQueryCapacity returns how much of the available query capacity can be used by this user..
func (o *Overrides) MaxQueryCapacity(userID string) float64 {
	return o.getOverridesForUser(userID).MaxQueryCapacity
}

// QueryReadyIndexNumDays returns the number of days for which we have to be query ready for a user.
func (o *Overrides) QueryReadyIndexNumDays(userID string) int {
	return o.getOverridesForUser(userID).QueryReadyIndexNumDays
}

// TSDBMaxQueryParallelism returns the limit to the number of sub-queries the
// frontend will process in parallel for TSDB schemas.
func (o *Overrides) TSDBMaxQueryParallelism(_ context.Context, userID string) int {
	return o.getOverridesForUser(userID).TSDBMaxQueryParallelism
}

// TSDBMaxBytesPerShard returns the maximum number of bytes assigned to a specific shard in a tsdb query
func (o *Overrides) TSDBMaxBytesPerShard(userID string) int {
	return o.getOverridesForUser(userID).TSDBMaxBytesPerShard.Val()
}

// TSDBShardingStrategy returns the sharding strategy to use in query planning.
func (o *Overrides) TSDBShardingStrategy(_ context.Context, userID string) string {
	return o.getOverridesForUser(userID).TSDBShardingStrategy
}

func (o *Overrides) TSDBPrecomputeChunks(userID string) bool {
	return o.getOverridesForUser(userID).TSDBPrecomputeChunks
}

// MaxQueryParallelism returns the limit to the number of sub-queries the
// frontend will process in parallel.
func (o *Overrides) MaxQueryParallelism(_ context.Context, userID string) int {
	return o.getOverridesForUser(userID).MaxQueryParallelism
}

// CardinalityLimit whether to enforce the presence of a metric name.
func (o *Overrides) CardinalityLimit(userID string) int {
	return o.getOverridesForUser(userID).CardinalityLimit
}

// MaxStreamsMatchersPerQuery returns the limit to number of streams matchers per query.
func (o *Overrides) MaxStreamsMatchersPerQuery(_ context.Context, userID string) int {
	return o.getOverridesForUser(userID).MaxStreamsMatchersPerQuery
}

// MinShardingLookback returns the tenant specific min sharding lookback (e.g from when we should start sharding).
func (o *Overrides) MinShardingLookback(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).MinShardingLookback)
}

// QuerySplitDuration returns the tenant specific splitby interval applied in the query frontend.
func (o *Overrides) QuerySplitDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).QuerySplitDuration)
}

// InstantMetricQuerySplitDuration returns the tenant specific instant metric queries splitby interval applied in the query frontend.
func (o *Overrides) InstantMetricQuerySplitDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).InstantMetricQuerySplitDuration)
}

// MetadataQuerySplitDuration returns the tenant specific metadata splitby interval applied in the query frontend.
func (o *Overrides) MetadataQuerySplitDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).MetadataQuerySplitDuration)
}

// RecentMetadataQuerySplitDuration returns the tenant specific splitby interval for recent metadata queries.
func (o *Overrides) RecentMetadataQuerySplitDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).RecentMetadataQuerySplitDuration)
}

// RecentMetadataQueryWindow returns the tenant specific time window used to determine recent metadata queries.
func (o *Overrides) RecentMetadataQueryWindow(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).RecentMetadataQueryWindow)
}

// IngesterQuerySplitDuration returns the tenant specific splitby interval applied in the query frontend when querying
// during the `query_ingesters_within` window.
func (o *Overrides) IngesterQuerySplitDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).IngesterQuerySplitDuration)
}

// MaxQueryBytesRead returns the maximum bytes a query can read.
func (o *Overrides) MaxQueryBytesRead(_ context.Context, userID string) int {
	return o.getOverridesForUser(userID).MaxQueryBytesRead.Val()
}

// MaxQuerierBytesRead returns the maximum bytes a sub query can read after splitting and sharding.
func (o *Overrides) MaxQuerierBytesRead(_ context.Context, userID string) int {
	return o.getOverridesForUser(userID).MaxQuerierBytesRead.Val()
}

// MaxConcurrentTailRequests returns the limit to number of concurrent tail requests.
func (o *Overrides) MaxConcurrentTailRequests(_ context.Context, userID string) int {
	return o.getOverridesForUser(userID).MaxConcurrentTailRequests
}

// MaxLineSize returns the maximum size in bytes the distributor should allow.
func (o *Overrides) MaxLineSize(userID string) int {
	return o.getOverridesForUser(userID).MaxLineSize.Val()
}

// MaxLineSizeTruncate returns whether lines longer than max should be truncated.
func (o *Overrides) MaxLineSizeTruncate(userID string) bool {
	return o.getOverridesForUser(userID).MaxLineSizeTruncate
}

// MaxLineSizeTruncateIdentifier returns whether lines longer than max should be truncated.
func (o *Overrides) MaxLineSizeTruncateIdentifier(userID string) string {
	return o.getOverridesForUser(userID).MaxLineSizeTruncateIdentifier
}

// MaxPushSize returns the maximum size of a push request.
func (o *Overrides) MaxPushSize(userID string) int {
	return o.getOverridesForUser(userID).MaxPushSize.Val()
}

// MaxEntriesLimitPerQuery returns the limit to number of entries the querier should return per query.
func (o *Overrides) MaxEntriesLimitPerQuery(_ context.Context, userID string) int {
	return o.getOverridesForUser(userID).MaxEntriesLimitPerQuery
}

func (o *Overrides) QueryTimeout(_ context.Context, userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).QueryTimeout)
}

func (o *Overrides) MaxCacheFreshness(_ context.Context, userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).MaxCacheFreshness)
}

func (o *Overrides) MaxMetadataCacheFreshness(_ context.Context, userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).MaxMetadataCacheFreshness)
}

func (o *Overrides) MaxStatsCacheFreshness(_ context.Context, userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).MaxStatsCacheFreshness)
}

// MaxQueryLookback returns the max lookback period of queries.
func (o *Overrides) MaxQueryLookback(_ context.Context, userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).MaxQueryLookback)
}

// RulerTenantShardSize returns shard size (number of rulers) used by this tenant when using shuffle-sharding strategy.
func (o *Overrides) RulerTenantShardSize(userID string) int {
	return o.getOverridesForUser(userID).RulerTenantShardSize
}

func (o *Overrides) IngestionPartitionsTenantShardSize(userID string) int {
	return o.getOverridesForUser(userID).IngestionPartitionsTenantShardSize
}

// RulerMaxRulesPerRuleGroup returns the maximum number of rules per rule group for a given user.
func (o *Overrides) RulerMaxRulesPerRuleGroup(userID string) int {
	return o.getOverridesForUser(userID).RulerMaxRulesPerRuleGroup
}

// RulerMaxRuleGroupsPerTenant returns the maximum number of rule groups for a given user.
func (o *Overrides) RulerMaxRuleGroupsPerTenant(userID string) int {
	return o.getOverridesForUser(userID).RulerMaxRuleGroupsPerTenant
}

// RulerAlertManagerConfig returns the alertmanager configurations to use for a given user.
func (o *Overrides) RulerAlertManagerConfig(userID string) *rulerconfig.AlertManagerConfig {
	return o.getOverridesForUser(userID).RulerAlertManagerConfig
}

// RulerRemoteWriteDisabled returns whether remote-write is disabled for a given user or not.
func (o *Overrides) RulerRemoteWriteDisabled(userID string) bool {
	return o.getOverridesForUser(userID).RulerRemoteWriteDisabled
}

// RulerRemoteWriteConfig returns the remote-write configurations to use for a given user and a given remote client.
func (o *Overrides) RulerRemoteWriteConfig(userID string, id string) *rulerconfig.RemoteWriteConfig {
	if c, ok := o.getOverridesForUser(userID).RulerRemoteWriteConfig[id]; ok {
		return &c
	}

	return nil
}

// RulerRemoteEvaluationTimeout returns the duration after which to timeout a remote rule evaluation request for a given user.
func (o *Overrides) RulerRemoteEvaluationTimeout(userID string) time.Duration {
	// if not defined, use the base query timeout
	timeout := o.getOverridesForUser(userID).RulerRemoteEvaluationTimeout
	if timeout <= 0 {
		return time.Duration(o.getOverridesForUser(userID).QueryTimeout)
	}

	return timeout
}

// RulerRemoteEvaluationMaxResponseSize returns the maximum allowable response size from a remote rule evaluation for a given user.
func (o *Overrides) RulerRemoteEvaluationMaxResponseSize(userID string) int64 {
	return o.getOverridesForUser(userID).RulerRemoteEvaluationMaxResponseSize
}

// RetentionPeriod returns the retention period for a given user.
func (o *Overrides) RetentionPeriod(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).RetentionPeriod)
}

// StreamRetention returns the retention period for a given user.
func (o *Overrides) StreamRetention(userID string) []StreamRetention {
	return o.getOverridesForUser(userID).StreamRetention
}

func (o *Overrides) DeletionMode(userID string) string {
	return o.getOverridesForUser(userID).DeletionMode
}

func (o *Overrides) ShardStreams(userID string) shardstreams.Config {
	return o.getOverridesForUser(userID).ShardStreams
}

func (o *Overrides) BlockedQueries(_ context.Context, userID string) []*validation.BlockedQuery {
	return o.getOverridesForUser(userID).BlockedQueries
}

func (o *Overrides) RequiredLabels(_ context.Context, userID string) []string {
	return o.getOverridesForUser(userID).RequiredLabels
}

func (o *Overrides) RequiredNumberLabels(_ context.Context, userID string) int {
	return o.getOverridesForUser(userID).RequiredNumberLabels
}

func (o *Overrides) DefaultLimits() *Limits {
	return o.defaultLimits
}

func (o *Overrides) PerStreamRateLimit(userID string) RateLimit {
	user := o.getOverridesForUser(userID)

	return RateLimit{
		Limit: rate.Limit(float64(user.PerStreamRateLimit.Val())),
		Burst: user.PerStreamRateLimitBurst.Val(),
	}
}

func (o *Overrides) IncrementDuplicateTimestamps(userID string) bool {
	return o.getOverridesForUser(userID).IncrementDuplicateTimestamp
}

func (o *Overrides) DiscoverGenericFields(userID string) map[string][]string {
	return o.getOverridesForUser(userID).DiscoverGenericFields.Fields
}

func (o *Overrides) DiscoverServiceName(userID string) []string {
	return o.getOverridesForUser(userID).DiscoverServiceName
}

func (o *Overrides) DiscoverLogLevels(userID string) bool {
	return o.getOverridesForUser(userID).DiscoverLogLevels
}

func (o *Overrides) LogLevelFields(userID string) []string {
	return o.getOverridesForUser(userID).LogLevelFields
}

func (o *Overrides) LogLevelFromJSONMaxDepth(userID string) int {
	return o.getOverridesForUser(userID).LogLevelFromJSONMaxDepth
}

// VolumeEnabled returns whether volume endpoints are enabled for a user.
func (o *Overrides) VolumeEnabled(userID string) bool {
	return o.getOverridesForUser(userID).VolumeEnabled
}

func (o *Overrides) VolumeMaxSeries(userID string) int {
	return o.getOverridesForUser(userID).VolumeMaxSeries
}

func (o *Overrides) IndexGatewayShardSize(userID string) int {
	return o.getOverridesForUser(userID).IndexGatewayShardSize
}

func (o *Overrides) IndexGatewayMaxCapacity(userID string) float64 {
	return o.getOverridesForUser(userID).IndexGatewayMaxCapacity
}

func (o *Overrides) BloomGatewayEnabled(userID string) bool {
	return o.getOverridesForUser(userID).BloomGatewayEnabled
}

func (o *Overrides) BloomCreationEnabled(userID string) bool {
	return o.getOverridesForUser(userID).BloomCreationEnabled
}

// CompactionEnabled reports whether dataobj compaction runs for the tenant.
func (o *Overrides) CompactionEnabled(userID string) bool {
	return o.getOverridesForUser(userID).DataObjCompactionEnabled
}

// DeletionSweepEnabled reports whether the dataobj deletion sweep runs for
// the tenant.
func (o *Overrides) DeletionSweepEnabled(userID string) bool {
	return o.getOverridesForUser(userID).DataObjDeletionSweepEnabled
}

// DataObjRetentionEnabled reports whether the tenant allows the dataobj
// retention task. The task also needs dataobj compaction and a retention
// period of at least 24 hours.
func (o *Overrides) DataObjRetentionEnabled(userID string) bool {
	return o.getOverridesForUser(userID).DataObjRetentionEnabled
}

// MaxLogsRunSizeUncompressedBytes returns the exclusive upper bound of the
// uncompressed size of a run that dataobj log compaction writes for the
// tenant, in bytes. 0 means no maximum.
func (o *Overrides) MaxLogsRunSizeUncompressedBytes(userID string) uint64 {
	return uint64(o.getOverridesForUser(userID).DataObjCompactionMaxLogsRunSizeUncompressedBytes)
}

func (o *Overrides) BloomPlanningStrategy(userID string) string {
	return o.getOverridesForUser(userID).BloomPlanningStrategy
}

func (o *Overrides) BloomSplitSeriesKeyspaceBy(userID string) int {
	return o.getOverridesForUser(userID).BloomSplitSeriesKeyspaceBy
}

func (o *Overrides) BloomTaskTargetSeriesChunksSizeBytes(userID string) uint64 {
	return uint64(o.getOverridesForUser(userID).BloomTaskTargetSeriesChunkSize)
}

func (o *Overrides) BloomBuildMaxBuilders(userID string) int {
	return o.getOverridesForUser(userID).BloomBuildMaxBuilders
}

func (o *Overrides) BuilderResponseTimeout(userID string) time.Duration {
	return o.getOverridesForUser(userID).BloomBuilderResponseTimeout
}

func (o *Overrides) PrefetchBloomBlocks(userID string) bool {
	return o.getOverridesForUser(userID).BloomPrefetchBlocks
}

func (o *Overrides) BloomTaskMaxRetries(userID string) int {
	return o.getOverridesForUser(userID).BloomBuildTaskMaxRetries
}

func (o *Overrides) BloomMaxBlockSize(userID string) int {
	return o.getOverridesForUser(userID).BloomMaxBlockSize.Val()
}

func (o *Overrides) BloomMaxBloomSize(userID string) int {
	return o.getOverridesForUser(userID).BloomMaxBloomSize.Val()
}

func (o *Overrides) BloomBlockEncoding(userID string) string {
	return o.getOverridesForUser(userID).BloomBlockEncoding
}

func (o *Overrides) AllowStructuredMetadata(userID string) bool {
	return o.getOverridesForUser(userID).AllowStructuredMetadata
}

func (o *Overrides) MaxStructuredMetadataSize(userID string) int {
	return o.getOverridesForUser(userID).MaxStructuredMetadataSize.Val()
}

func (o *Overrides) MaxStructuredMetadataCount(userID string) int {
	return o.getOverridesForUser(userID).MaxStructuredMetadataEntriesCount
}

func (o *Overrides) OTLPConfig(userID string) otlplabels.OTLPConfig {
	otlpConfig := o.getOverridesForUser(userID).OTLPConfig
	if otlpConfig == nil {
		// this should never happen other than tests but putting it here just to avoid panic
		otlpConfig = &otlplabels.OTLPConfig{}
	}

	return *otlpConfig
}

func (o *Overrides) BlockIngestionUntil(userID string) time.Time {
	return time.Time(o.getOverridesForUser(userID).BlockIngestionUntil)
}

func (o *Overrides) BlockIngestionStatusCode(userID string) int {
	return o.getOverridesForUser(userID).BlockIngestionStatusCode
}

// BlockIngestionPolicyUntil returns the time until the ingestion policy is blocked for a given user.
// Order of priority is: named policy block > global policy block. The global policy block is enforced
// only if the policy is empty.
func (o *Overrides) BlockIngestionPolicyUntil(userID string, policy string) time.Time {
	limits := o.getOverridesForUser(userID)

	if forPolicy, ok := limits.BlockIngestionPolicyUntil[policy]; ok {
		return time.Time(forPolicy)
	}

	// We enforce the global policy on streams not matching any policy
	if policy == "" {
		if forPolicy, ok := limits.BlockIngestionPolicyUntil[GlobalPolicy]; ok {
			return time.Time(forPolicy)
		}
	}

	return time.Time{} // Zero time means no blocking
}

func (o *Overrides) EnforcedLabels(userID string) []string {
	return o.getOverridesForUser(userID).EnforcedLabels
}

// PolicyEnforcedLabels returns the labels enforced by the policy for a given user.
// The output is the union of the global and policy specific labels.
func (o *Overrides) PolicyEnforcedLabels(userID string, policy string) []string {
	limits := o.getOverridesForUser(userID)
	return append(limits.PolicyEnforcedLabels[GlobalPolicy], limits.PolicyEnforcedLabels[policy]...)
}

func (o *Overrides) PoliciesStreamMapping(userID string) PolicyStreamMapping {
	return o.getOverridesForUser(userID).PolicyStreamMapping
}

func (o *Overrides) ShardAggregations(userID string) []string {
	return o.getOverridesForUser(userID).ShardAggregations
}

func (o *Overrides) LoglineQueryMode(userID string) string {
	return o.getOverridesForUser(userID).LoglineQueryMode
}

func (o *Overrides) LoglineQueryMinQueryBytesForIndex(userID string) int64 {
	return o.getOverridesForUser(userID).LoglineQueryMinQueryBytesForIndex
}

func (o *Overrides) LoglineQueryGroupPlanning(userID string) bool {
	return o.getOverridesForUser(userID).LoglineQueryGroupPlanning
}

func (o *Overrides) PatternIngesterTokenizableJSONFields(userID string) []string {
	defaultFields := o.getOverridesForUser(userID).PatternIngesterTokenizableJSONFieldsDefault
	appendFields := o.getOverridesForUser(userID).PatternIngesterTokenizableJSONFieldsAppend
	deleteFields := o.getOverridesForUser(userID).PatternIngesterTokenizableJSONFieldsDelete

	outputMap := make(map[string]struct{}, len(defaultFields)+len(appendFields))

	for _, field := range defaultFields {
		outputMap[field] = struct{}{}
	}

	for _, field := range appendFields {
		outputMap[field] = struct{}{}
	}

	for _, field := range deleteFields {
		delete(outputMap, field)
	}

	output := make([]string, 0, len(outputMap))
	for field := range outputMap {
		output = append(output, field)
	}

	return output
}

func (o *Overrides) PatternIngesterTokenizableJSONFieldsAppend(userID string) []string {
	return o.getOverridesForUser(userID).PatternIngesterTokenizableJSONFieldsAppend
}

func (o *Overrides) PatternIngesterTokenizableJSONFieldsDelete(userID string) []string {
	return o.getOverridesForUser(userID).PatternIngesterTokenizableJSONFieldsDelete
}

func (o *Overrides) MetricAggregationEnabled(userID string) bool {
	return o.getOverridesForUser(userID).MetricAggregationEnabled
}

func (o *Overrides) PatternPersistenceEnabled(userID string) bool {
	return o.getOverridesForUser(userID).PatternPersistenceEnabled
}

func (o *Overrides) PersistenceGranularity(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).PatternPersistenceGranularity)
}

func (o *Overrides) PatternRateThreshold(userID string) float64 {
	return o.getOverridesForUser(userID).PatternRateThreshold
}

// S3SSEType returns the per-tenant S3 SSE type.
func (o *Overrides) S3SSEType(user string) string {
	return o.getOverridesForUser(user).S3SSEType
}

// S3SSEKMSKeyID returns the per-tenant S3 KMS-SSE key id.
func (o *Overrides) S3SSEKMSKeyID(user string) string {
	return o.getOverridesForUser(user).S3SSEKMSKeyID
}

// S3SSEKMSEncryptionContext returns the per-tenant S3 KMS-SSE encryption context.
func (o *Overrides) S3SSEKMSEncryptionContext(user string) string {
	return o.getOverridesForUser(user).S3SSEKMSEncryptionContext
}

// DataObjMaxBytesPerShard returns the target maximum number of bytes assigned to a specific shard
// in a query that reads data objects.
//
// The result is a uint64, because the default does not fit in an int that has 32 bits.
func (o *Overrides) DataObjMaxBytesPerShard(userID string) uint64 {
	return uint64(o.getOverridesForUser(userID).DataObjMaxBytesPerShard)
}

// DataObjReadStart returns the time, inclusive, from which the tenant reads stream-first metric
// queries from data objects. now is the current time.
//
// The result is the later of the data-object query start time and now minus the retention
// period. A retention period of 0 or less adds no bound.
//
// Retention can delete data objects older than the retention period. A read of them could then
// miss samples, so the querier reads that range from chunks.
//
// The zero time turns data-object reads off for the tenant. DataObjReadStart returns it when the
// data-object query start time is not set.
func (o *Overrides) DataObjReadStart(userID string, now time.Time) time.Time {
	limits := o.getOverridesForUser(userID)
	start := time.Time(limits.DataObjQueryStartTime)
	if start.IsZero() {
		return time.Time{}
	}
	if retention := time.Duration(limits.RetentionPeriod); retention > 0 {
		if retentionStart := now.Add(-retention); retentionStart.After(start) {
			return retentionStart
		}
	}
	return start
}

// StreamFirstExecutionEnabled reports whether eligible metric queries of the tenant run in
// stream-first sample order.
func (o *Overrides) StreamFirstExecutionEnabled(userID string) bool {
	return o.getOverridesForUser(userID).StreamFirstExecutionEnabled
}

func (o *Overrides) LogStreamCreation(userID string) bool {
	return o.getOverridesForUser(userID).LogStreamCreation
}

func (o *Overrides) LogPushRequest(userID string) bool {
	return o.getOverridesForUser(userID).LogPushRequest
}

func (o *Overrides) LogHashOfLabels(userID string) bool {
	return o.getOverridesForUser(userID).LogHashOfLabels
}

func (o *Overrides) LogPushRequestStreams(userID string) bool {
	return o.getOverridesForUser(userID).LogPushRequestStreams
}

func (o *Overrides) FilterPushRequestStreamsIPs(userID string) []string {
	return o.getOverridesForUser(userID).FilterPushRequestStreamsIPs
}

func (o *Overrides) LogServiceNameDiscovery(userID string) bool {
	return o.getOverridesForUser(userID).LogServiceNameDiscovery
}

func (o *Overrides) LogDuplicateMetrics(userID string) bool {
	return o.getOverridesForUser(userID).LogDuplicateMetrics
}

func (o *Overrides) LogDuplicateStreamInfo(userID string) bool {
	return o.getOverridesForUser(userID).LogDuplicateStreamInfo
}

func (o *Overrides) LogOTLPAttributeExpansion(userID string) bool {
	return o.getOverridesForUser(userID).LogOTLPAttributeExpansion
}

func (o *Overrides) LimitedLogPushErrors(userID string) bool {
	return o.getOverridesForUser(userID).LimitedLogPushErrors
}

func (o *Overrides) getOverridesForUser(userID string) *Limits {
	if o.tenantLimits != nil {
		l := o.tenantLimits.TenantLimits(userID)
		if l != nil {
			return l
		}
	}
	return o.defaultLimits
}

// OverwriteMarshalingStringMap will overwrite the src map when unmarshaling
// as opposed to merging.
type OverwriteMarshalingStringMap struct {
	m map[string]string
}

func NewOverwriteMarshalingStringMap(m map[string]string) OverwriteMarshalingStringMap {
	return OverwriteMarshalingStringMap{m: m}
}

func (sm *OverwriteMarshalingStringMap) Map() map[string]string {
	return sm.m
}

// MarshalJSON explicitly uses the type receiver and not pointer receiver
// or it won't be called
func (sm OverwriteMarshalingStringMap) MarshalJSON() ([]byte, error) {
	return json.Marshal(sm.m)
}

func (sm *OverwriteMarshalingStringMap) UnmarshalJSON(val []byte) error {
	var def map[string]string
	if err := json.Unmarshal(val, &def); err != nil {
		return err
	}
	sm.m = def

	return nil
}

// MarshalYAML explicitly uses the type receiver and not pointer receiver
// or it won't be called
func (sm OverwriteMarshalingStringMap) MarshalYAML() (interface{}, error) {
	return sm.m, nil
}

func (sm *OverwriteMarshalingStringMap) UnmarshalYAML(value *yaml.Node) error {
	var def map[string]string

	err := value.Decode(&def)
	if err != nil {
		return err
	}
	sm.m = def

	return nil
}

func (o *Overrides) SimulatedPushLatency(userID string) time.Duration {
	return o.getOverridesForUser(userID).SimulatedPushLatency
}

// SortSchema returns the per-tenant sort schema. Falls back to DefaultSortSchema if not set.
func (o *Overrides) SortSchema(userID string) SortSchema {
	s := o.getOverridesForUser(userID).SortSchema
	if len(s) == 0 {
		return DefaultSortSchema
	}
	return s
}

// DataObjShardLayout returns the shard layout of new data objects for userID.
func (o *Overrides) DataObjShardLayout(userID string) streams.ShardLayout {
	layout, err := o.getOverridesForUser(userID).DataObjShardFactor.Layout()
	if err != nil {
		// Limits.Validate rejects invalid factors, so only unvalidated limits
		// reach this branch.
		return streams.DefaultShardLayout()
	}
	return layout
}

// DataObjBloomDenyList returns the names of the structured metadata columns
// that get no bloom filter in the data object indexes of userID.
func (o *Overrides) DataObjBloomDenyList(userID string) []string {
	list := o.getOverridesForUser(userID).DataObjBloomDenyList
	trimmed := make([]string, 0, len(list))
	for _, name := range list {
		// StringSliceCSV splits on commas and keeps the spaces around a name.
		if name = strings.TrimSpace(name); name != "" {
			trimmed = append(trimmed, name)
		}
	}
	return trimmed
}

// DataObjLateLogsThreshold returns the late log threshold of userID. Zero means
// that the dataobj-builder keeps late and in-time lines of the tenant together.
func (o *Overrides) DataObjLateLogsThreshold(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).DataObjLateLogsThreshold)
}

// DataObjBuilderEnabled reports whether the dataobj-builder builds data objects
// for userID.
func (o *Overrides) DataObjBuilderEnabled(userID string) bool {
	return o.getOverridesForUser(userID).DataObjBuilderEnabled
}

// TSDBShardedIndexShardFactor returns the number of fingerprint-range files of
// the sharded TSDB index copy for userID.
func (o *Overrides) TSDBShardedIndexShardFactor(userID string) int {
	return o.getOverridesForUser(userID).TSDBShardedIndexShardFactor
}

// SortSchemaLabels returns the ordered SortKeyFqn sort keys from the per-tenant sort schema as strings.
// Implements logsobj.TenantOverrides.
func (o *Overrides) SortSchemaLabels(userID string) []string {
	schema := o.SortSchema(userID)
	result := make([]string, len(schema))
	for i, fqn := range schema {
		result[i] = string(fqn)
	}
	return result
}
