package validation

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"reflect"
	"testing"
	"time"

	dskit_flagext "github.com/grafana/dskit/flagext"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
	"golang.org/x/time/rate"

	"github.com/grafana/loki/v3/pkg/compactor/deletionmode"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/loghttp/push"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/util/flagext"
)

func TestLimitsTagsYamlMatchJson(t *testing.T) {
	limits := reflect.TypeOf(Limits{})
	n := limits.NumField()
	var mismatch []string

	for i := 0; i < n; i++ {
		field := limits.Field(i)

		// Note that we aren't requiring YAML and JSON tags to match, just that
		// they either both exist or both don't exist.
		hasYAMLTag := field.Tag.Get("yaml") != ""
		hasJSONTag := field.Tag.Get("json") != ""

		if hasYAMLTag != hasJSONTag {
			mismatch = append(mismatch, field.Name)
		}
	}

	assert.Empty(t, mismatch, "expected no mismatched JSON and YAML tags")
}

func TestLimitsYamlMatchJson(t *testing.T) {
	inputYAML := `
ingestion_rate_strategy: "some-strategy"
ingestion_rate_mb: 34
ingestion_burst_size_mb: 40
max_label_name_length: 10
max_label_value_length: 20
max_label_names_per_series: 30
reject_old_samples: true
reject_old_samples_max_age: 40s
creation_grace_period: 50s
enforce_metric_name: true
max_line_size: 60
max_line_size_truncate: true
max_streams_per_user: 70
max_global_streams_per_user: 80
max_query_series: 100
max_query_lookback: 110s
max_query_length: 120s
max_query_parallelism: 130
cardinality_limit: 140
max_streams_matchers_per_query: 150
max_concurrent_tail_requests: 160
max_entries_limit_per_query: 170
max_cache_freshness_per_query: 180s
split_queries_by_interval: 190s
ruler_evaluation_delay_duration: 200s
ruler_max_rules_per_rule_group: 210
ruler_max_rule_groups_per_tenant: 220
ruler_remote_write_sigv4_config:
  region: us-east-1
query_timeout: 5m
shard_streams:
  enabled: true
  desired_rate: 4mb
  logging_enabled: true
blocked_queries:
  - pattern: ".*foo.*"
    regex: true
volume_enabled: true
volume_max_series: 10001
`
	inputJSON := `
 {
  "ingestion_rate_strategy": "some-strategy",
  "ingestion_rate_mb": 34,
  "ingestion_burst_size_mb": 40,
  "max_label_name_length": 10,
  "max_label_value_length": 20,
  "max_label_names_per_series": 30,
  "reject_old_samples": true,
  "reject_old_samples_max_age": "40s",
  "creation_grace_period": "50s",
  "enforce_metric_name": true,
  "max_line_size": "60",
  "max_line_size_truncate": true,
  "max_streams_per_user": 70,
  "max_global_streams_per_user": 80,
  "max_query_series": 100,
  "max_query_lookback": "110s",
  "max_query_length": "120s",
  "max_query_parallelism": 130,
  "cardinality_limit": 140,
  "max_streams_matchers_per_query": 150,
  "max_concurrent_tail_requests": 160,
  "max_entries_limit_per_query": 170,
  "max_cache_freshness_per_query": "180s",
  "split_queries_by_interval": "190s",
  "ruler_evaluation_delay_duration": "200s",
  "ruler_max_rules_per_rule_group": 210,
  "ruler_max_rule_groups_per_tenant":220,
  "ruler_remote_write_sigv4_config": {
    "region": "us-east-1"
  },
  "query_timeout": "5m",
  "shard_streams": {
    "desired_rate": "4mb",
    "enabled": true,
    "logging_enabled": true
  },
  "blocked_queries": [
	{
		"pattern": ".*foo.*",
		"regex": true
	}
  ],
  "volume_enabled": true,
  "volume_max_series": 10001
 }
`

	limitsYAML := Limits{}
	err := yaml.Unmarshal([]byte(inputYAML), &limitsYAML)
	require.NoError(t, err, "expected to be able to unmarshal from YAML")

	limitsJSON := Limits{}
	err = json.Unmarshal([]byte(inputJSON), &limitsJSON)
	require.NoError(t, err, "expected to be able to unmarshal from JSON")

	assert.Equal(t, limitsYAML, limitsJSON)
}

func TestOverwriteMarshalingStringMapJSON(t *testing.T) {
	m := NewOverwriteMarshalingStringMap(map[string]string{"foo": "bar"})

	require.Nil(t, json.Unmarshal([]byte(`{"bazz": "buzz"}`), &m))
	require.Equal(t, map[string]string{"bazz": "buzz"}, m.Map())
	out, err := json.Marshal(m)
	require.Nil(t, err)
	var back OverwriteMarshalingStringMap
	require.Nil(t, json.Unmarshal(out, &back))
	require.Equal(t, m, back)
}

func TestOverwriteMarshalingStringMapYAML(t *testing.T) {
	m := NewOverwriteMarshalingStringMap(map[string]string{"foo": "bar"})

	require.Nil(t, yaml.Unmarshal([]byte(`{"bazz": "buzz"}`), &m))
	require.Equal(t, map[string]string{"bazz": "buzz"}, m.Map())
	out, err := yaml.Marshal(m)
	require.Nil(t, err)
	var back OverwriteMarshalingStringMap
	require.Nil(t, yaml.Unmarshal(out, &back))
	require.Equal(t, m, back)
}

func TestLimitsDoesNotMutate(t *testing.T) {
	initialDefault := defaultLimits.Load()
	defer func() {
		defaultLimits.Store(initialDefault)
	}()

	defaultOTLPConfig := push.OTLPConfig{
		ResourceAttributes: push.ResourceAttributesConfig{
			IgnoreDefaults: true,
			AttributesConfig: []push.AttributesConfig{
				{
					Action:     push.IndexLabel,
					Attributes: []string{"pod"},
				},
			},
		},
	}

	// Set new defaults with non-nil values for non-scalar types. The non-empty
	// map default lets us verify that per-tenant overrides do not mutate it.
	newDefaults := Limits{
		StreamRetention: []StreamRetention{
			{
				Period:   model.Duration(24 * time.Hour),
				Selector: `{a="b"}`,
			},
		},
		PolicyEnforcedLabels: map[string][]string{
			"default-policy": {"foo", "bar"},
		},
		OTLPConfig: &defaultOTLPConfig,
	}
	SetDefaultLimitsForYAMLUnmarshalling(newDefaults)

	// defaultPolicyEnforcedLabels is the expected default map value inherited by
	// cases that do not override policy_enforced_labels.
	defaultPolicyEnforcedLabels := map[string][]string{
		"default-policy": {"foo", "bar"},
	}

	for _, tc := range []struct {
		desc string
		yaml string
		exp  Limits
	}{
		{
			// A per-tenant map override is merged into the default map. The merge
			// must operate on a copy so the shared default map is left untouched
			// (verified after each case).
			desc: "map override merges into defaults",
			yaml: `
policy_enforced_labels:
  tenant-policy:
    - baz
`,
			exp: Limits{
				DiscoverGenericFields: FieldDetectorConfig{},
				DiscoverServiceName:   []string{},
				LogLevelFields:        []string{},

				// Rest from new defaults
				StreamRetention: []StreamRetention{
					{
						Period:   model.Duration(24 * time.Hour),
						Selector: `{a="b"}`,
					},
				},
				OTLPConfig:     &defaultOTLPConfig,
				EnforcedLabels: []string{},
				PolicyEnforcedLabels: map[string][]string{
					"default-policy": {"foo", "bar"},
					"tenant-policy":  {"baz"},
				},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			// An explicit empty map contributes no keys, so the default map is
			// preserved unchanged.
			desc: "empty map preserves defaults",
			yaml: `
policy_enforced_labels: {}
`,
			exp: Limits{
				DiscoverGenericFields: FieldDetectorConfig{},
				DiscoverServiceName:   []string{},
				LogLevelFields:        []string{},
				// Rest from new defaults
				StreamRetention: []StreamRetention{
					{
						Period:   model.Duration(24 * time.Hour),
						Selector: `{a="b"}`,
					},
				},
				OTLPConfig:     &defaultOTLPConfig,
				EnforcedLabels: []string{},
				PolicyEnforcedLabels: map[string][]string{
					"default-policy": {"foo", "bar"},
				},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			desc: "slice",
			yaml: `
retention_stream:
  - period: '24h'
    selector: '{foo="bar"}'
`,
			exp: Limits{
				DiscoverGenericFields: FieldDetectorConfig{},
				DiscoverServiceName:   []string{},
				LogLevelFields:        []string{},
				StreamRetention: []StreamRetention{
					{
						Period:   model.Duration(24 * time.Hour),
						Selector: `{foo="bar"}`,
					},
				},

				// Rest from new defaults
				OTLPConfig:                &defaultOTLPConfig,
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{"default-policy": {"foo", "bar"}},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			desc: "scalar field",
			yaml: `
reject_old_samples: true
`,
			exp: Limits{
				RejectOldSamples:      true,
				DiscoverGenericFields: FieldDetectorConfig{},
				DiscoverServiceName:   []string{},
				LogLevelFields:        []string{},

				// Rest from new defaults
				StreamRetention: []StreamRetention{
					{
						Period:   model.Duration(24 * time.Hour),
						Selector: `{a="b"}`,
					},
				},
				OTLPConfig:                &defaultOTLPConfig,
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{"default-policy": {"foo", "bar"}},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			desc: "per tenant query timeout",
			yaml: `
query_timeout: 5m
`,
			exp: Limits{
				DiscoverGenericFields: FieldDetectorConfig{},
				DiscoverServiceName:   []string{},
				LogLevelFields:        []string{},

				QueryTimeout: model.Duration(5 * time.Minute),

				// Rest from new defaults.
				StreamRetention: []StreamRetention{
					{
						Period:   model.Duration(24 * time.Hour),
						Selector: `{a="b"}`,
					},
				},
				OTLPConfig:                &defaultOTLPConfig,
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{"default-policy": {"foo", "bar"}},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
	} {

		t.Run(tc.desc, func(t *testing.T) {
			var out Limits
			dec := yaml.NewDecoder(bytes.NewReader([]byte(tc.yaml)))
			dec.KnownFields(true)
			require.Nil(t, dec.Decode(&out))
			require.Equal(t, tc.exp, out)

			// Unmarshaling a per-tenant override must never mutate the shared
			// global default map.
			require.Equal(t, defaultPolicyEnforcedLabels, defaultLimits.Load().PolicyEnforcedLabels,
				"unmarshaling must not mutate the shared default policy_enforced_labels map")
		})
	}
}

func TestLimitsValidation(t *testing.T) {
	for _, tc := range []struct {
		limits   Limits
		expected error
	}{
		{
			limits:   Limits{DeletionMode: "disabled", BloomBlockEncoding: "none", OTLPConfig: &push.OTLPConfig{}},
			expected: nil,
		},
		{
			limits:   Limits{DeletionMode: "filter-only", BloomBlockEncoding: "none", OTLPConfig: &push.OTLPConfig{}},
			expected: nil,
		},
		{
			limits:   Limits{DeletionMode: "filter-and-delete", BloomBlockEncoding: "none", OTLPConfig: &push.OTLPConfig{}},
			expected: nil,
		},
		{
			limits:   Limits{DeletionMode: "something-else", BloomBlockEncoding: "none", OTLPConfig: &push.OTLPConfig{}},
			expected: deletionmode.ErrUnknownMode,
		},
		{
			limits:   Limits{DeletionMode: "disabled", BloomBlockEncoding: "unknown", OTLPConfig: &push.OTLPConfig{}},
			expected: fmt.Errorf("invalid encoding: unknown, supported: %s", compression.SupportedCodecs()),
		},
	} {
		desc := fmt.Sprintf("%s/%s", tc.limits.DeletionMode, tc.limits.BloomBlockEncoding)
		t.Run(desc, func(t *testing.T) {
			tc.limits.TSDBShardingStrategy = logql.PowerOfTwoVersion.String() // hacky but needed for test
			tc.limits.TSDBMaxBytesPerShard = DefaultTSDBMaxBytesPerShard
			tc.limits.DataObjMaxBytesPerShard = DefaultDataObjMaxBytesPerShard
			if tc.expected == nil {
				require.NoError(t, tc.limits.Validate())
			} else {
				require.ErrorContains(t, tc.limits.Validate(), tc.expected.Error())
			}
		})
	}
}

func Test_PatternIngesterTokenizableJSONFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		yaml     string
		expected []string
	}{
		{
			name: "only defaults",
			yaml: `
pattern_ingester_tokenizable_json_fields_default: log,message
`,
			expected: []string{"log", "message"},
		},
		{
			name: "with append",
			yaml: `
pattern_ingester_tokenizable_json_fields_default: log,message
pattern_ingester_tokenizable_json_fields_append: msg,body
`,
			expected: []string{"log", "message", "msg", "body"},
		},
		{
			name: "with delete",
			yaml: `
pattern_ingester_tokenizable_json_fields_default: log,message
pattern_ingester_tokenizable_json_fields_delete: message
`,
			expected: []string{"log"},
		},
		{
			name: "with append and delete from default",
			yaml: `
pattern_ingester_tokenizable_json_fields_default: log,message
pattern_ingester_tokenizable_json_fields_append: msg,body
pattern_ingester_tokenizable_json_fields_delete: message
`,
			expected: []string{"log", "msg", "body"},
		},
		{
			name: "with append and delete from append",
			yaml: `
pattern_ingester_tokenizable_json_fields_default: log,message
pattern_ingester_tokenizable_json_fields_append: msg,body
pattern_ingester_tokenizable_json_fields_delete: body
`,
			expected: []string{"log", "message", "msg"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := Overrides{
				defaultLimits: &Limits{},
			}
			require.NoError(t, yaml.Unmarshal([]byte(tc.yaml), overrides.defaultLimits))

			actual := overrides.PatternIngesterTokenizableJSONFields("fake")
			require.ElementsMatch(t, tc.expected, actual)
		})
	}
}

func Test_MetricAggregationEnabled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		yaml     string
		expected bool
	}{
		{
			name: "when true",
			yaml: `
metric_aggregation_enabled: true
`,
			expected: true,
		},
		{
			name: "when false",
			yaml: `
metric_aggregation_enabled: false
`,
			expected: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := Overrides{
				defaultLimits: &Limits{},
			}
			require.NoError(t, yaml.Unmarshal([]byte(tc.yaml), overrides.defaultLimits))

			actual := overrides.MetricAggregationEnabled("fake")
			require.Equal(t, tc.expected, actual)
		})
	}
}

func Test_PatternPersistenceEnabled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		yaml     string
		expected bool
	}{
		{
			name: "when true",
			yaml: `
pattern_persistence_enabled: true
`,
			expected: true,
		},
		{
			name: "when false",
			yaml: `
pattern_persistence_enabled: false
`,
			expected: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := Overrides{
				defaultLimits: &Limits{},
			}
			require.NoError(t, yaml.Unmarshal([]byte(tc.yaml), overrides.defaultLimits))

			actual := overrides.PatternPersistenceEnabled("fake")
			require.Equal(t, tc.expected, actual)
		})
	}
}

func Test_PersistenceGranularity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		yaml     string
		expected time.Duration
	}{
		{
			name: "when set to 5 minutes",
			yaml: `
pattern_persistence_granularity: 5m
`,
			expected: 5 * time.Minute,
		},
		{
			name: "when set to 1 hour",
			yaml: `
pattern_persistence_granularity: 1h
`,
			expected: 1 * time.Hour,
		},
		{
			name: "when set to zero",
			yaml: `
pattern_persistence_granularity: 0s
`,
			expected: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := Overrides{
				defaultLimits: &Limits{},
			}
			require.NoError(t, yaml.Unmarshal([]byte(tc.yaml), overrides.defaultLimits))

			actual := overrides.PersistenceGranularity("fake")
			require.Equal(t, tc.expected, actual)
		})
	}
}

func Test_PatternRateThreshold(t *testing.T) {
	for _, tc := range []struct {
		name     string
		yaml     string
		expected float64
	}{
		{
			name:     "when using default value",
			yaml:     `{}`,
			expected: 1.0,
		},
		{
			name: "when set to 2.5 samples per second",
			yaml: `
pattern_rate_threshold: 2.5
`,
			expected: 2.5,
		},
		{
			name: "when set to 0.5 samples per second",
			yaml: `
pattern_rate_threshold: 0.5
`,
			expected: 0.5,
		},
		{
			name: "when set to zero",
			yaml: `
pattern_rate_threshold: 0.0
`,
			expected: 0.0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := Overrides{
				defaultLimits: &Limits{PatternRateThreshold: 1.0},
			}
			require.NoError(t, yaml.Unmarshal([]byte(tc.yaml), overrides.defaultLimits))

			actual := overrides.PatternRateThreshold("fake")
			require.Equal(t, tc.expected, actual)
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestLimits_PolicyOverrideLimits(t *testing.T) {
	limits := &Limits{
		PolicyOverrideLimits: map[string]PolicyOverridableLimits{
			"finance": {MaxLocalStreamsPerUser: ptr(100), MaxGlobalStreamsPerUser: ptr(1000)},
			"ops":     {MaxLocalStreamsPerUser: ptr(50), MaxGlobalStreamsPerUser: ptr(500)},
			// Only local set: the global accessor must report "not overridden" (inherit tenant).
			"partial": {MaxLocalStreamsPerUser: ptr(7)},
		},
	}

	overrides := &Overrides{defaultLimits: limits, tenantLimits: nil}

	v, ok := overrides.PolicyMaxLocalStreamsPerUser("tenant1", "finance")
	require.True(t, ok)
	require.Equal(t, 100, v)
	v, ok = overrides.PolicyMaxGlobalStreamsPerUser("tenant1", "finance")
	require.True(t, ok)
	require.Equal(t, 1000, v)
	v, ok = overrides.PolicyMaxLocalStreamsPerUser("tenant1", "ops")
	require.True(t, ok)
	require.Equal(t, 50, v)
	v, ok = overrides.PolicyMaxGlobalStreamsPerUser("tenant1", "ops")
	require.True(t, ok)
	require.Equal(t, 500, v)

	// Partial entry: local overridden, global inherits (footgun fix).
	v, ok = overrides.PolicyMaxLocalStreamsPerUser("tenant1", "partial")
	require.True(t, ok)
	require.Equal(t, 7, v)
	_, ok = overrides.PolicyMaxGlobalStreamsPerUser("tenant1", "partial")
	require.False(t, ok)

	// Non-existent / empty policy → not overridden.
	_, ok = overrides.PolicyMaxLocalStreamsPerUser("tenant1", "nonexistent")
	require.False(t, ok)
	_, ok = overrides.PolicyMaxGlobalStreamsPerUser("tenant1", "nonexistent")
	require.False(t, ok)
	_, ok = overrides.PolicyMaxLocalStreamsPerUser("tenant1", "")
	require.False(t, ok)

	// Nil PolicyOverrideLimits → not overridden.
	limits.PolicyOverrideLimits = nil
	_, ok = overrides.PolicyMaxLocalStreamsPerUser("tenant1", "finance")
	require.False(t, ok)
	_, ok = overrides.PolicyMaxGlobalStreamsPerUser("tenant1", "finance")
	require.False(t, ok)
}

func TestLimits_PolicyRateOverrides(t *testing.T) {
	limits := &Limits{
		// Tenant per-stream base, to verify burst inherits when only the rate is overridden.
		PerStreamRateLimit:      flagext.ByteSize(9 * 1024 * 1024),
		PerStreamRateLimitBurst: flagext.ByteSize(9 * 1024 * 1024),
		PolicyOverrideLimits: map[string]PolicyOverridableLimits{
			"finance": {
				IngestionRateMB:         ptr(2.0),
				IngestionBurstSizeMB:    ptr(4.0),
				PerStreamRateLimit:      ptr(flagext.ByteSize(3 * 1024 * 1024)),
				PerStreamRateLimitBurst: ptr(flagext.ByteSize(5 * 1024 * 1024)),
			},
			// Rate set, burst unset → burst accessor reports "not overridden" (inherit tenant burst).
			"ops": {IngestionRateMB: ptr(1.0)},
			// Per-stream rate set, burst unset → returned RateLimit inherits the tenant burst.
			"perstream": {PerStreamRateLimit: ptr(flagext.ByteSize(1 * 1024 * 1024))},
			// Empty entry overrides nothing (nil-inherits everywhere).
			"empty": {},
		},
	}

	overrides := &Overrides{defaultLimits: limits, tenantLimits: nil}

	// finance: full override present.
	rateBytes, ok := overrides.PolicyIngestionRateBytes("tenant1", "finance")
	require.True(t, ok)
	require.Equal(t, float64(2*bytesInMB), rateBytes)
	burstBytes, ok := overrides.PolicyIngestionBurstSizeBytes("tenant1", "finance")
	require.True(t, ok)
	require.Equal(t, 4*bytesInMB, burstBytes)
	psrl, ok := overrides.PolicyPerStreamRateLimit("tenant1", "finance")
	require.True(t, ok)
	require.Equal(t, RateLimit{Limit: rate.Limit(3 * 1024 * 1024), Burst: 5 * 1024 * 1024}, psrl)

	// ops: rate overridden, burst NOT overridden.
	rateBytes, ok = overrides.PolicyIngestionRateBytes("tenant1", "ops")
	require.True(t, ok)
	require.Equal(t, float64(1*bytesInMB), rateBytes)
	_, ok = overrides.PolicyIngestionBurstSizeBytes("tenant1", "ops")
	require.False(t, ok)

	// perstream: rate overridden; burst inherits the tenant per-stream burst.
	psrl, ok = overrides.PolicyPerStreamRateLimit("tenant1", "perstream")
	require.True(t, ok)
	require.Equal(t, rate.Limit(1*1024*1024), psrl.Limit)
	require.Equal(t, 9*1024*1024, psrl.Burst)

	// empty entry → nothing overridden.
	_, ok = overrides.PolicyIngestionRateBytes("tenant1", "empty")
	require.False(t, ok)
	_, ok = overrides.PolicyPerStreamRateLimit("tenant1", "empty")
	require.False(t, ok)

	// non-existent / empty policy → false.
	_, ok = overrides.PolicyIngestionRateBytes("tenant1", "nonexistent")
	require.False(t, ok)
	_, ok = overrides.PolicyPerStreamRateLimit("tenant1", "nonexistent")
	require.False(t, ok)
	_, ok = overrides.PolicyIngestionRateBytes("tenant1", "")
	require.False(t, ok)

	// nil map → false.
	limits.PolicyOverrideLimits = nil
	_, ok = overrides.PolicyIngestionRateBytes("tenant1", "finance")
	require.False(t, ok)
	_, ok = overrides.PolicyPerStreamRateLimit("tenant1", "finance")
	require.False(t, ok)
}

func TestLimits_PolicyInheritLimits(t *testing.T) {
	limits := &Limits{
		IngestionRateMB:         5,
		IngestionBurstSizeMB:    10,
		MaxLocalStreamsPerUser:  100,
		MaxGlobalStreamsPerUser: 1000,
		PerStreamRateLimit:      flagext.ByteSize(9 * 1024 * 1024),
		PerStreamRateLimitBurst: flagext.ByteSize(11 * 1024 * 1024),
		PolicyOverrideLimits: map[string]PolicyOverridableLimits{
			// Inherit everything: same values as the tenant, but reported as overridden so usage
			// is tracked in a policy-specific bucket.
			"inherit-all": {InheritLimits: true},
			// Explicit fields win; the rest inherit the tenant value (still overridden).
			"inherit-partial": {InheritLimits: true, IngestionRateMB: ptr(2.0), MaxLocalStreamsPerUser: ptr(7)},
		},
	}

	overrides := &Overrides{defaultLimits: limits, tenantLimits: nil}

	// inherit-all: every accessor returns the tenant value with overridden=true.
	rateBytes, ok := overrides.PolicyIngestionRateBytes("tenant1", "inherit-all")
	require.True(t, ok)
	require.Equal(t, float64(5*bytesInMB), rateBytes)
	burstBytes, ok := overrides.PolicyIngestionBurstSizeBytes("tenant1", "inherit-all")
	require.True(t, ok)
	require.Equal(t, 10*bytesInMB, burstBytes)
	v, ok := overrides.PolicyMaxLocalStreamsPerUser("tenant1", "inherit-all")
	require.True(t, ok)
	require.Equal(t, 100, v)
	v, ok = overrides.PolicyMaxGlobalStreamsPerUser("tenant1", "inherit-all")
	require.True(t, ok)
	require.Equal(t, 1000, v)
	psrl, ok := overrides.PolicyPerStreamRateLimit("tenant1", "inherit-all")
	require.True(t, ok)
	require.Equal(t, RateLimit{Limit: rate.Limit(9 * 1024 * 1024), Burst: 11 * 1024 * 1024}, psrl)

	// inherit-partial: explicit fields win, the rest inherit with overridden=true.
	rateBytes, ok = overrides.PolicyIngestionRateBytes("tenant1", "inherit-partial")
	require.True(t, ok)
	require.Equal(t, float64(2*bytesInMB), rateBytes)
	v, ok = overrides.PolicyMaxLocalStreamsPerUser("tenant1", "inherit-partial")
	require.True(t, ok)
	require.Equal(t, 7, v)
	burstBytes, ok = overrides.PolicyIngestionBurstSizeBytes("tenant1", "inherit-partial")
	require.True(t, ok)
	require.Equal(t, 10*bytesInMB, burstBytes)
	v, ok = overrides.PolicyMaxGlobalStreamsPerUser("tenant1", "inherit-partial")
	require.True(t, ok)
	require.Equal(t, 1000, v)

	// Other policies and tenants without an entry are unaffected.
	_, ok = overrides.PolicyIngestionRateBytes("tenant1", "other")
	require.False(t, ok)
	_, ok = overrides.PolicyIngestionRateBytes("tenant1", "")
	require.False(t, ok)
}

func TestLimits_PolicyInheritLimitsYAML(t *testing.T) {
	var limits Limits
	yamlConfig := `
ingestion_rate_mb: 5
max_global_streams_per_user: 1000
policy_override_limits:
  finance:
    inherit_limits: true
  ops:
    inherit_limits: true
    ingestion_rate_mb: 2
`
	require.NoError(t, yaml.Unmarshal([]byte(yamlConfig), &limits))

	overrides := &Overrides{defaultLimits: &limits, tenantLimits: nil}

	rateBytes, ok := overrides.PolicyIngestionRateBytes("tenant1", "finance")
	require.True(t, ok)
	require.Equal(t, float64(5*bytesInMB), rateBytes)
	v, ok := overrides.PolicyMaxGlobalStreamsPerUser("tenant1", "finance")
	require.True(t, ok)
	require.Equal(t, 1000, v)

	rateBytes, ok = overrides.PolicyIngestionRateBytes("tenant1", "ops")
	require.True(t, ok)
	require.Equal(t, float64(2*bytesInMB), rateBytes)
}

func TestLimits_PolicyChunkIdlePeriodYAML(t *testing.T) {
	var defaults Limits
	defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
	setDefaultLimitsForYAML(t, defaults)

	var l Limits
	require.NoError(t, yaml.Unmarshal([]byte(`
policy_override_limits:
  backfill:
    chunk_idle_period: 5m
`), &l))
	require.NoError(t, l.Validate())

	overrides := &Overrides{defaultLimits: &l}
	idle, ok := overrides.PolicyChunkIdlePeriod("tenant1", "backfill")
	require.True(t, ok)
	require.Equal(t, 5*time.Minute, idle)
}

func TestPolicyShardStreams(t *testing.T) {
	timeOn := true
	desired := flagext.ByteSize(512 * 1024)
	base := shardstreams.Config{
		Enabled:                  true,
		DesiredRate:              flagext.ByteSize(1536 * 1024),
		TimeShardingEnabled:      false,
		TimeShardingIgnoreRecent: 40 * time.Minute,
	}
	limits := &Limits{
		ShardStreams: base,
		PolicyOverrideLimits: map[string]PolicyOverridableLimits{
			// Only flips time sharding; everything else must inherit the tenant config.
			"foo": {ShardStreams: &PerPolicyConfigOverride{TimeShardingEnabled: &timeOn}},
			// Overrides the desired rate only.
			"finance": {ShardStreams: &PerPolicyConfigOverride{DesiredRate: &desired}},
			// Policy entry exists but has no shard_streams override → not overridden, tenant config.
			"ops": {IngestionRateMB: ptr(5.0)},
		},
	}
	overrides := &Overrides{defaultLimits: limits, tenantLimits: nil}

	// No policy → tenant config, not overridden.
	cfg, ok := overrides.PolicyShardStreams("tenant1", "")
	require.False(t, ok)
	require.Equal(t, base, cfg)

	// foo → overridden; only time sharding flipped, rest inherited.
	got, ok := overrides.PolicyShardStreams("tenant1", "foo")
	require.True(t, ok)
	require.True(t, got.TimeShardingEnabled)
	require.True(t, got.Enabled)
	require.Equal(t, base.DesiredRate, got.DesiredRate)
	require.Equal(t, base.TimeShardingIgnoreRecent, got.TimeShardingIgnoreRecent)

	// finance → overridden; only desired rate changed.
	got, ok = overrides.PolicyShardStreams("tenant1", "finance")
	require.True(t, ok)
	require.Equal(t, flagext.ByteSize(512*1024), got.DesiredRate)
	require.False(t, got.TimeShardingEnabled)
	require.True(t, got.Enabled)

	// policy entry without a shard_streams override → not overridden, tenant config.
	cfg, ok = overrides.PolicyShardStreams("tenant1", "ops")
	require.False(t, ok)
	require.Equal(t, base, cfg)

	// unknown policy → not overridden, tenant config.
	cfg, ok = overrides.PolicyShardStreams("tenant1", "unknown")
	require.False(t, ok)
	require.Equal(t, base, cfg)

	// nil PolicyOverrideLimits → not overridden, tenant config.
	limits.PolicyOverrideLimits = nil
	cfg, ok = overrides.PolicyShardStreams("tenant1", "foo")
	require.False(t, ok)
	require.Equal(t, base, cfg)
}

func TestOTLPConfig(t *testing.T) {
	initialDefault := defaultLimits.Load()
	defer func() {
		defaultLimits.Store(initialDefault)
	}()

	for _, tc := range []struct {
		name              string
		defaultOTLPConfig push.OTLPConfig
		globalOTLPConfig  push.GlobalOTLPConfig
		yaml              string
		exp               Limits
	}{
		{
			name: "no oltp config set",
			yaml: `
reject_old_samples: true
`,
			exp: Limits{
				RejectOldSamples: true,
				OTLPConfig:       &push.OTLPConfig{},

				// set all the values which can't be nil
				DiscoverServiceName:       []string{},
				LogLevelFields:            []string{},
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			name: "only default otlp config set",
			defaultOTLPConfig: push.OTLPConfig{
				ResourceAttributes: push.ResourceAttributesConfig{
					AttributesConfig: []push.AttributesConfig{
						{
							Action:     push.IndexLabel,
							Attributes: []string{"foo"},
						},
					},
				},
				ScopeAttributes: []push.AttributesConfig{
					{
						Action:     push.Drop,
						Attributes: []string{"scope1"},
					},
				},
			},
			yaml: `
reject_old_samples: true
`,
			exp: Limits{
				RejectOldSamples: true,
				OTLPConfig: &push.OTLPConfig{
					ResourceAttributes: push.ResourceAttributesConfig{
						AttributesConfig: []push.AttributesConfig{
							{
								Action:     push.IndexLabel,
								Attributes: []string{"foo"},
							},
						},
					},
					ScopeAttributes: []push.AttributesConfig{
						{
							Action:     push.Drop,
							Attributes: []string{"scope1"},
						},
					},
				},

				// set all the values which can't be nil
				DiscoverServiceName:       []string{},
				LogLevelFields:            []string{},
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			name: "only global otlp config set",
			globalOTLPConfig: push.GlobalOTLPConfig{
				DefaultOTLPResourceAttributesAsIndexLabels: []string{"bar"},
			},
			yaml: `
reject_old_samples: true
`,
			exp: Limits{
				RejectOldSamples: true,
				OTLPConfig: &push.OTLPConfig{
					ResourceAttributes: push.ResourceAttributesConfig{
						AttributesConfig: []push.AttributesConfig{
							{
								Action:     push.IndexLabel,
								Attributes: []string{"bar"},
							},
						},
					},
				},

				// set all the values which can't be nil
				DiscoverServiceName:       []string{},
				LogLevelFields:            []string{},
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			name: "both global and default otlp config set with no otlp config change in yaml override",
			globalOTLPConfig: push.GlobalOTLPConfig{
				DefaultOTLPResourceAttributesAsIndexLabels: []string{"foo"},
			},
			defaultOTLPConfig: push.OTLPConfig{
				ResourceAttributes: push.ResourceAttributesConfig{
					AttributesConfig: []push.AttributesConfig{
						{
							Action:     push.IndexLabel,
							Attributes: []string{"bar"},
						},
					},
				},
				ScopeAttributes: []push.AttributesConfig{
					{
						Action:     push.Drop,
						Attributes: []string{"scope1"},
					},
				},
			},
			yaml: `
reject_old_samples: true
`,
			exp: Limits{
				RejectOldSamples: true,
				OTLPConfig: &push.OTLPConfig{
					ResourceAttributes: push.ResourceAttributesConfig{
						AttributesConfig: []push.AttributesConfig{
							{
								Action:     push.IndexLabel,
								Attributes: []string{"foo"},
							},
							{
								Action:     push.IndexLabel,
								Attributes: []string{"bar"},
							},
						},
					},
					ScopeAttributes: []push.AttributesConfig{
						{
							Action:     push.Drop,
							Attributes: []string{"scope1"},
						},
					},
				},

				// set all the values which can't be nil
				DiscoverServiceName:       []string{},
				LogLevelFields:            []string{},
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			name: "global and default otlp config set with additional attribute added by yaml override",
			globalOTLPConfig: push.GlobalOTLPConfig{
				DefaultOTLPResourceAttributesAsIndexLabels: []string{"foo"},
			},
			defaultOTLPConfig: push.OTLPConfig{
				ResourceAttributes: push.ResourceAttributesConfig{
					AttributesConfig: []push.AttributesConfig{
						{
							Action:     push.IndexLabel,
							Attributes: []string{"bar"},
						},
					},
				},
				ScopeAttributes: []push.AttributesConfig{
					{
						Action:     push.Drop,
						Attributes: []string{"scope1"},
					},
				},
			},
			yaml: `
otlp_config:
  resource_attributes:
    attributes_config:
      - action: index_label
        attributes:
          - fizz
`,
			exp: Limits{
				OTLPConfig: &push.OTLPConfig{
					ResourceAttributes: push.ResourceAttributesConfig{
						AttributesConfig: []push.AttributesConfig{
							{
								Action:     push.IndexLabel,
								Attributes: []string{"foo"},
							},
							{
								Action:     push.IndexLabel,
								Attributes: []string{"fizz"},
							},
						},
					},
				},

				// set all the values which can't be nil
				DiscoverServiceName:       []string{},
				LogLevelFields:            []string{},
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
		{
			name: "global config ignored by yaml override",
			globalOTLPConfig: push.GlobalOTLPConfig{
				DefaultOTLPResourceAttributesAsIndexLabels: []string{"foo"},
			},
			defaultOTLPConfig: push.OTLPConfig{
				ResourceAttributes: push.ResourceAttributesConfig{
					AttributesConfig: []push.AttributesConfig{
						{
							Action:     push.IndexLabel,
							Attributes: []string{"bar"},
						},
					},
				},
				ScopeAttributes: []push.AttributesConfig{
					{
						Action:     push.Drop,
						Attributes: []string{"scope1"},
					},
				},
			},
			yaml: `
otlp_config:
  resource_attributes:
    ignore_defaults: true
    attributes_config:
      - action: index_label
        attributes:
          - fizz
`,
			exp: Limits{
				OTLPConfig: &push.OTLPConfig{
					ResourceAttributes: push.ResourceAttributesConfig{
						IgnoreDefaults: true,
						AttributesConfig: []push.AttributesConfig{
							{
								Action:     push.IndexLabel,
								Attributes: []string{"fizz"},
							},
						},
					},
				},

				// set all the values which can't be nil
				DiscoverServiceName:       []string{},
				LogLevelFields:            []string{},
				EnforcedLabels:            []string{},
				PolicyEnforcedLabels:      map[string][]string{},
				PolicyStreamMapping:       PolicyStreamMapping{},
				PolicyOverrideLimits:      map[string]PolicyOverridableLimits{},
				BlockIngestionPolicyUntil: map[string]dskit_flagext.Time{},
			},
		},
	} {

		t.Run(tc.name, func(t *testing.T) {
			newDefaults := Limits{
				OTLPConfig: &tc.defaultOTLPConfig,
			}
			newDefaults.SetGlobalOTLPConfig(tc.globalOTLPConfig)
			SetDefaultLimitsForYAMLUnmarshalling(newDefaults)

			var out Limits
			dec := yaml.NewDecoder(bytes.NewReader([]byte(tc.yaml)))
			dec.KnownFields(true)
			require.Nil(t, dec.Decode(&out))
			require.Equal(t, tc.exp, out)
		})
	}
}

func TestOverrides_DataObjMaxBytesPerShard(t *testing.T) {
	var defaults Limits
	defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

	t.Run("defaults to 10 times the default of the TSDB setting", func(t *testing.T) {
		ov, err := NewOverrides(defaults, nil)
		require.NoError(t, err)

		require.Equal(t, uint64(10*DefaultTSDBMaxBytesPerShard), ov.DataObjMaxBytesPerShard("tenant-1"))
	})

	t.Run("returns a setting that does not fit in an int that has 32 bits", func(t *testing.T) {
		tenantLimits := map[string]*Limits{
			"tenant-1": {DataObjMaxBytesPerShard: 6 << 30},
		}
		ov, err := NewOverrides(defaults, newMockTenantLimits(tenantLimits))
		require.NoError(t, err)

		require.Equal(t, uint64(6<<30), ov.DataObjMaxBytesPerShard("tenant-1"))
	})

	t.Run("returns the setting of the tenant and the default for other tenants", func(t *testing.T) {
		tenantLimits := map[string]*Limits{
			"tenant-1": {DataObjMaxBytesPerShard: 1 << 20},
		}
		ov, err := NewOverrides(defaults, newMockTenantLimits(tenantLimits))
		require.NoError(t, err)

		require.Equal(t, uint64(1<<20), ov.DataObjMaxBytesPerShard("tenant-1"))
		require.Equal(t, uint64(DefaultDataObjMaxBytesPerShard), ov.DataObjMaxBytesPerShard("tenant-2"))
	})

	t.Run("fails validation when the setting is 0", func(t *testing.T) {
		limits := defaults
		limits.DataObjMaxBytesPerShard = 0

		require.ErrorContains(t, limits.Validate(), "querier.dataobj-max-bytes-per-shard must be greater than 0")
	})
}

func TestDataObjCompaction_CompactionEnabled(t *testing.T) {
	t.Run("returns false by default", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

		ov, err := NewOverrides(defaults, nil)
		require.NoError(t, err)
		require.False(t, ov.CompactionEnabled("tenant-a"))
	})

	t.Run("returns the tenant override parsed from YAML and the default for other tenants", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

		var tenant Limits
		require.NoError(t, yaml.Unmarshal([]byte("dataobj_compaction_enabled: true"), &tenant))
		ov, err := NewOverrides(defaults, newMockTenantLimits(map[string]*Limits{"tenant-a": &tenant}))
		require.NoError(t, err)

		require.True(t, ov.CompactionEnabled("tenant-a"))
		require.False(t, ov.CompactionEnabled("tenant-b"))
	})
}

func TestDataObjCompaction_MaxLogsRunSizeUncompressedBytes(t *testing.T) {
	t.Run("returns 8TB by default", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

		ov, err := NewOverrides(defaults, nil)
		require.NoError(t, err)
		require.Equal(t, uint64(8<<40), ov.MaxLogsRunSizeUncompressedBytes("tenant-a"))
	})

	t.Run("returns the tenant override parsed from YAML in powers of 2 and the default for other tenants", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

		var tenant Limits
		require.NoError(t, yaml.Unmarshal([]byte("dataobj_compaction_max_logs_run_size_uncompressed_bytes: 1TB"), &tenant))
		ov, err := NewOverrides(defaults, newMockTenantLimits(map[string]*Limits{"tenant-a": &tenant}))
		require.NoError(t, err)

		require.Equal(t, uint64(1<<40), ov.MaxLogsRunSizeUncompressedBytes("tenant-a"))
		require.Equal(t, uint64(8<<40), ov.MaxLogsRunSizeUncompressedBytes("tenant-b"))
	})
}

func TestOverrides_SortSchemaLabelsDefault(t *testing.T) {
	t.Run("register-flags default", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		ov, err := NewOverrides(defaults, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"label:service_name"}, ov.SortSchemaLabels("any-tenant"))
	})

	t.Run("flag value is the default for tenants without override", func(t *testing.T) {
		var defaults Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		defaults.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-limits.sort-schema=label:cluster"}))
		ov, err := NewOverrides(defaults, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"label:cluster"}, ov.SortSchemaLabels("any-tenant"))
	})

	t.Run("per-tenant yaml wins", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		ov, err := NewOverrides(defaults, newMockTenantLimits(map[string]*Limits{
			"custom": {SortSchema: SortSchema{"label:app"}},
		}))
		require.NoError(t, err)
		require.Equal(t, []string{"label:app"}, ov.SortSchemaLabels("custom"))
		require.Equal(t, []string{"label:service_name"}, ov.SortSchemaLabels("other"))
	})
}

func TestSortSchema_FlagValue(t *testing.T) {
	t.Run("string joins fqns", func(t *testing.T) {
		s := SortSchema{"label:service_name", "label:namespace"}
		require.Equal(t, "label:service_name,label:namespace", s.String())
	})

	t.Run("set replaces previous value", func(t *testing.T) {
		var s SortSchema
		require.NoError(t, s.Set("label:app"))
		require.NoError(t, s.Set("label:job, label:ns"))
		require.Equal(t, SortSchema{"label:job", "label:ns"}, s)
	})

	t.Run("set skips empty parts", func(t *testing.T) {
		var s SortSchema
		require.NoError(t, s.Set("label:app,,label:job,"))
		require.Equal(t, SortSchema{"label:app", "label:job"}, s)
	})
}

func TestSortSchema_RegisterFlags(t *testing.T) {
	t.Run("default is DefaultSortSchema", func(t *testing.T) {
		var l Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		l.RegisterFlags(fs)
		require.Equal(t, DefaultSortSchema, l.SortSchema)
	})

	t.Run("parses comma-separated keys", func(t *testing.T) {
		var l Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		l.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-limits.sort-schema=label:app,label:ns"}))
		require.Equal(t, SortSchema{"label:app", "label:ns"}, l.SortSchema)
		require.NoError(t, l.Validate())
	})

	t.Run("validate rejects bad fqn after flag parse", func(t *testing.T) {
		var l Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		l.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-limits.sort-schema=not-a-fqn"}))
		require.Error(t, l.Validate())
	})

	t.Run("validate rejects duplicates after flag parse", func(t *testing.T) {
		var l Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		l.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-limits.sort-schema=label:app,label:app"}))
		require.Error(t, l.Validate())
	})
}

func Test_LoglineQueryLimits(t *testing.T) {
	var defaults Limits
	dskit_flagext.DefaultValues(&defaults)
	require.Equal(t, "", defaults.LoglineQueryMode, "unset leaves the mode to logline.query and the request header")
	require.Equal(t, int64(defaultLoglineQueryMinQueryBytesForIndex), defaults.LoglineQueryMinQueryBytesForIndex)

	// A tenant overrides both in the runtime config, like any other limit.
	tenant := defaults
	require.NoError(t, yaml.Unmarshal([]byte(`
logline_query_mode: live
logline_query_min_query_bytes_for_index: 0
logline_query_group_planning: true
`), &tenant))
	overrides, err := NewOverrides(defaults, newMockTenantLimits(map[string]*Limits{"live-tenant": &tenant}))
	require.NoError(t, err)

	require.Equal(t, "live", overrides.LoglineQueryMode("live-tenant"))
	require.Equal(t, int64(0), overrides.LoglineQueryMinQueryBytesForIndex("live-tenant"), "an explicit 0 disables the check for that tenant")
	require.True(t, overrides.LoglineQueryGroupPlanning("live-tenant"))

	// A tenant without an entry, including a multi-tenant query, gets the defaults.
	for _, other := range []string{"other", "live-tenant|other"} {
		require.Equal(t, "", overrides.LoglineQueryMode(other))
		require.Equal(t, int64(defaultLoglineQueryMinQueryBytesForIndex), overrides.LoglineQueryMinQueryBytesForIndex(other))
		require.False(t, overrides.LoglineQueryGroupPlanning(other))
	}

	t.Run("validation", func(t *testing.T) {
		for _, mode := range []string{"", "off", "dry_run", "live"} {
			l := defaults
			l.LoglineQueryMode = mode
			require.NoError(t, l.Validate(), "mode %q", mode)
		}

		bad := defaults
		bad.LoglineQueryMode = "on"
		require.ErrorContains(t, bad.Validate(), "logline_query_mode")

		negative := defaults
		negative.LoglineQueryMinQueryBytesForIndex = -1
		require.ErrorContains(t, negative.Validate(), "logline_query_min_query_bytes_for_index")
	})
}

func TestOverrides_DataObjReadStart(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	newOverrides := func(t *testing.T, args ...string) *Overrides {
		t.Helper()
		var defaults Limits
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		defaults.RegisterFlags(fs)
		require.NoError(t, fs.Parse(args))

		ov, err := NewOverrides(defaults, nil)
		require.NoError(t, err)
		return ov
	}

	t.Run("returns the zero time when no start time is set", func(t *testing.T) {
		ov := newOverrides(t)
		require.True(t, ov.DataObjReadStart("tenant", now).IsZero())
	})

	t.Run("returns the zero time when no start time is set even with a retention period", func(t *testing.T) {
		ov := newOverrides(t, "-store.retention=744h")
		require.True(t, ov.DataObjReadStart("tenant", now).IsZero())
	})

	t.Run("returns the start time when the retention period is 0", func(t *testing.T) {
		ov := newOverrides(t, "-querier.dataobj-query-start-time=2025-06-07T08:09:10Z")
		require.Equal(t, time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC), ov.DataObjReadStart("tenant", now).UTC())
	})

	t.Run("returns the start time when it is after the retention bound", func(t *testing.T) {
		ov := newOverrides(t, "-querier.dataobj-query-start-time=2026-05-25T00:00:00Z", "-store.retention=744h")
		require.Equal(t, time.Date(2026, 5, 25, 0, 0, 0, 0, time.UTC), ov.DataObjReadStart("tenant", now).UTC())
	})

	t.Run("returns now minus the retention period when the start time is before it", func(t *testing.T) {
		ov := newOverrides(t, "-querier.dataobj-query-start-time=2025-06-07T08:09:10Z", "-store.retention=744h")
		require.Equal(t, now.Add(-744*time.Hour), ov.DataObjReadStart("tenant", now).UTC())
	})

	t.Run("returns the tenant override values from YAML instead of the CLI flag values", func(t *testing.T) {
		var defaults Limits
		fs := flag.NewFlagSet("test", flag.PanicOnError)
		defaults.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-querier.dataobj-query-start-time=2025-06-07T08:09:10Z"}))

		var tenantLimits Limits
		require.NoError(t, yaml.Unmarshal([]byte("dataobj_query_start_time: \"2026-01-02T03:04:05Z\"\nretention_period: 24h"), &tenantLimits))

		ov, err := NewOverrides(defaults, newMockTenantLimits(map[string]*Limits{"tenant": &tenantLimits}))
		require.NoError(t, err)

		require.Equal(t, now.Add(-24*time.Hour), ov.DataObjReadStart("tenant", now).UTC())
		require.Equal(t, time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC), ov.DataObjReadStart("other-tenant", now).UTC())
	})
}

// setDefaultLimitsForYAML sets the global YAML defaults for the test and
// restores the previous defaults when the test ends.
func setDefaultLimitsForYAML(t *testing.T, defaults Limits) {
	t.Helper()
	previous := defaultLimits.Load()
	SetDefaultLimitsForYAMLUnmarshalling(defaults)
	t.Cleanup(func() { defaultLimits.Store(previous) })
}

func TestShardFactor_Layout(t *testing.T) {
	t.Run("returns the default layout for zero", func(t *testing.T) {
		layout, err := ShardFactor(0).Layout()
		require.NoError(t, err)
		require.Equal(t, streams.DefaultShardLayout(), layout)
	})

	t.Run("returns the layout with the factor as its bucket count", func(t *testing.T) {
		layout, err := ShardFactor(64).Layout()
		require.NoError(t, err)
		require.Equal(t, uint32(64), layout.Buckets())
	})

	t.Run("returns an error for a factor that is not a power of two", func(t *testing.T) {
		_, err := ShardFactor(24).Layout()
		require.ErrorContains(t, err, "not a power of two")
	})
}

func TestShardFactor_Validate(t *testing.T) {
	t.Run("accepts the default factor", func(t *testing.T) {
		require.NoError(t, ShardFactor(streams.DefaultShardBuckets).Validate())
	})

	t.Run("accepts zero, which means the default factor", func(t *testing.T) {
		require.NoError(t, ShardFactor(0).Validate())
	})

	t.Run("accepts every power of two up to the maximum", func(t *testing.T) {
		for f := ShardFactor(1); f <= MaxShardFactor; f *= 2 {
			require.NoError(t, f.Validate(), "factor %d", f)
		}
	})

	t.Run("rejects a factor that is not a power of two", func(t *testing.T) {
		require.EqualError(t, ShardFactor(24).Validate(), "shard bucket count 24 is not a power of two")
	})

	t.Run("rejects the first power of two above the maximum", func(t *testing.T) {
		require.EqualError(t, ShardFactor(2*MaxShardFactor).Validate(), "shard factor 512 is more than the maximum 256")
	})

	t.Run("reports the maximum of the limit for a factor above the maximum of the shard layout", func(t *testing.T) {
		require.EqualError(t, ShardFactor(1<<20).Validate(), "shard factor 1048576 is more than the maximum 256")
	})
}

func TestShardFactor_Set(t *testing.T) {
	t.Run("string returns the value that set parsed", func(t *testing.T) {
		var f ShardFactor
		require.NoError(t, f.Set("32"))
		require.Equal(t, ShardFactor(32), f)
		require.Equal(t, "32", f.String())
	})

	t.Run("returns an error for a value that is not a number", func(t *testing.T) {
		var f ShardFactor
		require.Error(t, f.Set("many"))
	})

	t.Run("returns an error for a negative value", func(t *testing.T) {
		var f ShardFactor
		require.Error(t, f.Set("-1"))
	})

	t.Run("returns an error for a value that overflows uint32", func(t *testing.T) {
		var f ShardFactor
		require.Error(t, f.Set("4294967296"))
		require.Zero(t, f, "a failed set must not change the value")
	})
}

func TestLimits_TSDBShardedIndexShardFactor(t *testing.T) {
	for _, tc := range []struct {
		factor int
		err    bool
	}{
		{factor: 0},
		{factor: 1},
		{factor: 8},
		{factor: 6, err: true},
		{factor: -2, err: true},
	} {
		t.Run(fmt.Sprintf("factor=%d", tc.factor), func(t *testing.T) {
			var l Limits
			l.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
			l.TSDBShardedIndexShardFactor = tc.factor
			if tc.err {
				require.ErrorContains(t, l.Validate(), "tsdb_sharded_index_shard_factor")
				return
			}
			require.NoError(t, l.Validate())
		})
	}
}

func TestLimits_DataObjShardFactor(t *testing.T) {
	t.Run("register flags sets the default factor", func(t *testing.T) {
		var l Limits
		l.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		require.Equal(t, ShardFactor(streams.DefaultShardBuckets), l.DataObjShardFactor)
		require.NoError(t, l.Validate())
	})

	t.Run("validation accepts a factor that is a power of two from the flag", func(t *testing.T) {
		var l Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		l.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-limits.dataobj-shard-factor=16"}))
		require.NoError(t, l.Validate())
		require.Equal(t, ShardFactor(16), l.DataObjShardFactor)
	})

	t.Run("validation rejects a factor that is not a power of two from the flag", func(t *testing.T) {
		var l Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		l.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-limits.dataobj-shard-factor=24"}))
		require.EqualError(t, l.Validate(), "dataobj_shard_factor: shard bucket count 24 is not a power of two")
	})

	t.Run("yaml without the field keeps the default factor", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		setDefaultLimitsForYAML(t, defaults)

		var l Limits
		require.NoError(t, yaml.Unmarshal([]byte(`ingestion_rate_mb: 10`), &l))
		require.Equal(t, ShardFactor(streams.DefaultShardBuckets), l.DataObjShardFactor)
	})

	t.Run("validation accepts a factor that is a power of two from yaml", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		setDefaultLimitsForYAML(t, defaults)

		var l Limits
		require.NoError(t, yaml.Unmarshal([]byte(`dataobj_shard_factor: 128`), &l))
		require.NoError(t, l.Validate())
		require.Equal(t, ShardFactor(128), l.DataObjShardFactor)
	})

	t.Run("validation rejects a factor above the maximum from yaml", func(t *testing.T) {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		setDefaultLimitsForYAML(t, defaults)

		var l Limits
		require.NoError(t, yaml.Unmarshal([]byte(`dataobj_shard_factor: 512`), &l))
		require.EqualError(t, l.Validate(), "dataobj_shard_factor: shard factor 512 is more than the maximum 256")
	})
}

func TestOverrides_ShardLayout(t *testing.T) {
	newDefaults := func() Limits {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		return defaults
	}

	t.Run("returns the default layout for tenants without an override", func(t *testing.T) {
		ov, err := NewOverrides(newDefaults(), nil)
		require.NoError(t, err)
		require.Equal(t, streams.DefaultShardLayout(), ov.DataObjShardLayout("any-tenant"))
	})

	t.Run("returns the default layout when the factor is unset", func(t *testing.T) {
		ov, err := NewOverrides(Limits{}, nil)
		require.NoError(t, err)
		require.Equal(t, streams.DefaultShardLayout(), ov.DataObjShardLayout("any-tenant"))
	})

	t.Run("returns the layout of the tenant's own override", func(t *testing.T) {
		tenantLimits := newDefaults()
		tenantLimits.DataObjShardFactor = 64
		globalLimits := newDefaults()
		globalLimits.DataObjShardFactor = 16
		ov, err := NewOverrides(globalLimits, newMockTenantLimits(map[string]*Limits{"custom": &tenantLimits}))
		require.NoError(t, err)
		require.Equal(t, uint32(64), ov.DataObjShardLayout("custom").Buckets())
		require.Equal(t, uint32(16), ov.DataObjShardLayout("other").Buckets())
	})

	t.Run("returns the default layout when an unvalidated override has an invalid factor", func(t *testing.T) {
		tenantLimits := newDefaults()
		tenantLimits.DataObjShardFactor = 24
		ov, err := NewOverrides(newDefaults(), newMockTenantLimits(map[string]*Limits{"custom": &tenantLimits}))
		require.NoError(t, err)
		require.Equal(t, streams.DefaultShardLayout(), ov.DataObjShardLayout("custom"))
	})
}

func TestOverrides_DataObjBloomDenyList(t *testing.T) {
	newDefaults := func() Limits {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		return defaults
	}
	tenantWith := func(t *testing.T, yamlText string) *Limits {
		t.Helper()
		limits := newDefaults()
		require.NoError(t, yaml.Unmarshal([]byte(yamlText), &limits))
		return &limits
	}

	t.Run("denies observed_timestamp for a tenant without an override", func(t *testing.T) {
		ov, err := NewOverrides(newDefaults(), nil)
		require.NoError(t, err)
		require.Equal(t, []string{"observed_timestamp"}, ov.DataObjBloomDenyList("any-tenant"))
	})

	t.Run("returns the global value for a tenant that does not set the field", func(t *testing.T) {
		global := tenantWith(t, `dataobj_bloom_deny_list: "a,b"`)
		other := *global
		other.DataObjShardFactor = 8
		ov, err := NewOverrides(*global, newMockTenantLimits(map[string]*Limits{"other": &other}))
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b"}, ov.DataObjBloomDenyList("other"))
	})

	t.Run("returns the list of the tenant's own override instead of the global list", func(t *testing.T) {
		custom := tenantWith(t, `dataobj_bloom_deny_list: "observed_timestamp,span_id"`)
		ov, err := NewOverrides(newDefaults(), newMockTenantLimits(map[string]*Limits{"custom": custom}))
		require.NoError(t, err)
		require.Equal(t, []string{"observed_timestamp", "span_id"}, ov.DataObjBloomDenyList("custom"))
		require.Equal(t, []string{"observed_timestamp"}, ov.DataObjBloomDenyList("other"))
	})

	t.Run("ignores the spaces around a name and skips empty names", func(t *testing.T) {
		custom := tenantWith(t, `dataobj_bloom_deny_list: " observed_timestamp , span_id,,"`)
		ov, err := NewOverrides(newDefaults(), newMockTenantLimits(map[string]*Limits{"custom": custom}))
		require.NoError(t, err)
		require.Equal(t, []string{"observed_timestamp", "span_id"}, ov.DataObjBloomDenyList("custom"))
	})

	t.Run("denies no column when the tenant sets an empty list", func(t *testing.T) {
		custom := tenantWith(t, `dataobj_bloom_deny_list: ""`)
		ov, err := NewOverrides(newDefaults(), newMockTenantLimits(map[string]*Limits{"custom": custom}))
		require.NoError(t, err)
		require.Empty(t, ov.DataObjBloomDenyList("custom"))
	})
}

func TestLimits_DataObjLateLogsThreshold(t *testing.T) {
	newDefaults := func() Limits {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		return defaults
	}

	t.Run("is off by default", func(t *testing.T) {
		ov, err := NewOverrides(newDefaults(), nil)
		require.NoError(t, err)
		require.Zero(t, ov.DataObjLateLogsThreshold("any-tenant"))
	})

	t.Run("reads the flag", func(t *testing.T) {
		var l Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		l.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-limits.dataobj-late-logs-threshold=45m"}))
		require.NoError(t, l.Validate())
		require.Equal(t, 45*time.Minute, time.Duration(l.DataObjLateLogsThreshold))
	})

	t.Run("returns the threshold of the tenant's own override", func(t *testing.T) {
		tenantLimits := newDefaults()
		tenantLimits.DataObjLateLogsThreshold = model.Duration(time.Hour)
		ov, err := NewOverrides(newDefaults(), newMockTenantLimits(map[string]*Limits{"custom": &tenantLimits}))
		require.NoError(t, err)
		require.Equal(t, time.Hour, ov.DataObjLateLogsThreshold("custom"))
		require.Zero(t, ov.DataObjLateLogsThreshold("other"))
	})

	t.Run("validation rejects a negative threshold", func(t *testing.T) {
		l := newDefaults()
		l.DataObjLateLogsThreshold = model.Duration(-time.Minute)
		require.ErrorContains(t, l.Validate(), "dataobj_late_logs_threshold")
	})
}

func TestLimits_DataObjMessageEncoding(t *testing.T) {
	var defaults Limits
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	defaults.RegisterFlags(flags)
	require.Equal(t, "plain", defaults.DataObjMessageEncoding)
	require.NoError(t, flags.Parse([]string{"-limits.dataobj-message-encoding=fsst"}))
	require.NoError(t, defaults.Validate())

	t.Run("a tenant can select OnPair when the default is FSST", func(t *testing.T) {
		custom := defaults
		require.NoError(t, yaml.Unmarshal([]byte("dataobj_message_encoding: onpair"), &custom))
		require.NoError(t, custom.Validate())
		overrides, err := NewOverrides(defaults, newMockTenantLimits(map[string]*Limits{"custom": &custom}))
		require.NoError(t, err)
		require.Equal(t, logs.MessageEncodingOnPair, overrides.DataObjMessageEncoding("custom"))
		require.Equal(t, logs.MessageEncodingFSST, overrides.DataObjMessageEncoding("other"))
	})
	t.Run("an empty setting keeps plain encoding", func(t *testing.T) {
		limits := defaults
		limits.DataObjMessageEncoding = ""
		require.NoError(t, limits.Validate())
		overrides, err := NewOverrides(limits, nil)
		require.NoError(t, err)
		require.Equal(t, logs.MessageEncodingPlain, overrides.DataObjMessageEncoding("default"))
	})
	t.Run("validation rejects label encodings for log messages", func(t *testing.T) {
		limits := defaults
		limits.DataObjMessageEncoding = "dictionary"
		require.ErrorContains(t, limits.Validate(), "dataobj_message_encoding")
	})
}

func TestLimits_DataObjLabelEncoding(t *testing.T) {
	var defaults Limits
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	defaults.RegisterFlags(flags)
	require.Equal(t, "plain", defaults.DataObjLabelEncoding)
	require.NoError(t, flags.Parse([]string{"-limits.dataobj-label-encoding=dictionary"}))
	require.NoError(t, defaults.Validate())

	t.Run("a YAML override changes the flag default for only one tenant", func(t *testing.T) {
		custom := defaults
		require.NoError(t, yaml.Unmarshal([]byte("dataobj_label_encoding: dictionary_uncompressed"), &custom))
		require.NoError(t, custom.Validate())
		overrides, err := NewOverrides(defaults, newMockTenantLimits(map[string]*Limits{"custom": &custom}))
		require.NoError(t, err)
		require.Equal(t, labelencoding.DictionaryUncompressed, overrides.DataObjLabelEncoding("custom"))
		require.Equal(t, labelencoding.Dictionary, overrides.DataObjLabelEncoding("other"))
	})
	t.Run("an empty setting keeps the plain format", func(t *testing.T) {
		limits := defaults
		limits.DataObjLabelEncoding = ""
		require.NoError(t, limits.Validate())
		overrides, err := NewOverrides(limits, nil)
		require.NoError(t, err)
		require.Equal(t, labelencoding.Plain, overrides.DataObjLabelEncoding("default"))
	})
	t.Run("validation rejects an unknown encoding", func(t *testing.T) {
		limits := defaults
		limits.DataObjLabelEncoding = "dict"
		require.ErrorContains(t, limits.Validate(), "dataobj_label_encoding")
	})
}

func TestLimits_DataObjBuilderEnabled(t *testing.T) {
	newDefaults := func() Limits {
		var defaults Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		return defaults
	}

	t.Run("is off by default", func(t *testing.T) {
		ov, err := NewOverrides(newDefaults(), nil)
		require.NoError(t, err)
		require.False(t, ov.DataObjBuilderEnabled("any-tenant"))
	})

	t.Run("is true when the flag sets it to true", func(t *testing.T) {
		var l Limits
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		l.RegisterFlags(fs)
		require.NoError(t, fs.Parse([]string{"-limits.dataobj-builder-enabled=true"}))
		require.True(t, l.DataObjBuilderEnabled)
	})

	t.Run("is true when the YAML field sets it to true", func(t *testing.T) {
		l := newDefaults()
		require.NoError(t, yaml.Unmarshal([]byte("dataobj_builder_enabled: true\n"), &l))
		require.True(t, l.DataObjBuilderEnabled)
	})

	t.Run("is true when the JSON field sets it to true", func(t *testing.T) {
		l := newDefaults()
		require.NoError(t, json.Unmarshal([]byte(`{"dataobj_builder_enabled": true}`), &l))
		require.True(t, l.DataObjBuilderEnabled)
	})

	t.Run("keeps the default when the YAML field is missing", func(t *testing.T) {
		l := newDefaults()
		require.NoError(t, yaml.Unmarshal([]byte("dataobj_late_logs_threshold: 1h\n"), &l))
		require.False(t, l.DataObjBuilderEnabled)
	})

	t.Run("returns the value of the tenant's own override", func(t *testing.T) {
		tenantLimits := newDefaults()
		tenantLimits.DataObjBuilderEnabled = true
		ov, err := NewOverrides(newDefaults(), newMockTenantLimits(map[string]*Limits{"custom": &tenantLimits}))
		require.NoError(t, err)
		require.True(t, ov.DataObjBuilderEnabled("custom"))
		require.False(t, ov.DataObjBuilderEnabled("other"))
	})

	t.Run("returns false for a tenant that overrides an enabled default", func(t *testing.T) {
		defaults := newDefaults()
		defaults.DataObjBuilderEnabled = true
		tenantLimits := newDefaults()
		ov, err := NewOverrides(defaults, newMockTenantLimits(map[string]*Limits{"custom": &tenantLimits}))
		require.NoError(t, err)
		require.False(t, ov.DataObjBuilderEnabled("custom"))
		require.True(t, ov.DataObjBuilderEnabled("other"))
	})
}

func TestLimitsValidate_ShouldOnlyRejectANegativeIntermediateSeriesLimit(t *testing.T) {
	var defaults Limits
	defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

	for name, tc := range map[string]struct {
		maxSeries             int
		maxIntermediateSeries int
		wantErr               bool
	}{
		"above the series limit": {maxSeries: 500, maxIntermediateSeries: 50_000},
		"negative":               {maxSeries: 500, maxIntermediateSeries: -1, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := defaults
			l.MaxQuerySeries = tc.maxSeries
			l.MaxQueryIntermediateSeries = tc.maxIntermediateSeries

			if tc.wantErr {
				require.ErrorContains(t, l.Validate(), "max_query_intermediate_series")
			} else {
				require.NoError(t, l.Validate())
			}
		})
	}
}
