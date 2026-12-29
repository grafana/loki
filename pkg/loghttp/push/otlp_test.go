package push

import (
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.uber.org/goleak"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/grafana/loki/v3/pkg/loghttp/push/otlpattrs"
	"github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/logproto"

	"bytes"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

var defaultGlobalOTLPConfig = GlobalOTLPConfig{}

func init() {
	flagext.DefaultValues(&defaultGlobalOTLPConfig)
}

type otlpAttributeExpansionTenantConfigs struct{}

func (otlpAttributeExpansionTenantConfigs) TenantConfig(_ string) *runtime.Config {
	return &runtime.Config{LogOTLPAttributeExpansion: true}
}

func TestOTLPToLokiPushRequest(t *testing.T) {
	now := time.Unix(0, time.Now().UnixNano())
	defaultServiceDetection := []string{
		"service",
		"app",
		"application",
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

	for _, tc := range []struct {
		name                string
		generateLogs        func() plog.Logs
		expectedPushRequest logproto.PushRequest
		expectedStats       Stats
		otlpConfig          OTLPConfig
		discoverServiceName []string
	}{
		{
			name: "no logs",
			generateLogs: func() plog.Logs {
				return plog.NewLogs()
			},
			expectedPushRequest: logproto.PushRequest{},
			expectedStats:       *NewPushStats(),
			otlpConfig:          DefaultOTLPConfig(defaultGlobalOTLPConfig),
		},
		{
			name: "resource with no logs",
			generateLogs: func() plog.Logs {
				ld := plog.NewLogs()
				ld.ResourceLogs().AppendEmpty().Resource().Attributes().PutStr("service.name", "service-1")
				return ld
			},
			expectedPushRequest: logproto.PushRequest{},
			expectedStats:       *NewPushStats(),
			otlpConfig:          DefaultOTLPConfig(defaultGlobalOTLPConfig),
		},
		{
			name:       "resource with a log entry",
			otlpConfig: DefaultOTLPConfig(defaultGlobalOTLPConfig),
			generateLogs: func() plog.Logs {
				ld := plog.NewLogs()
				ld.ResourceLogs().AppendEmpty().Resource().Attributes().PutStr("service.name", "service-1")
				ld.ResourceLogs().At(0).ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr("test body")
				ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				return ld
			},
			expectedPushRequest: logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: `{service_name="service-1"}`,
						Entries: []logproto.Entry{
							{
								Timestamp:          now,
								Line:               "test body",
								StructuredMetadata: push.LabelsAdapter{},
							},
						},
					},
				},
			},
			expectedStats: Stats{
				PolicyNumLines: map[string]int64{
					"service-1-policy": 1,
				},
				LogLinesBytes: PolicyWithRetentionWithBytes{
					"service-1-policy": {
						time.Hour: 9,
					},
				},
				StructuredMetadataBytes: PolicyWithRetentionWithBytes{
					"service-1-policy": {
						time.Hour: 0,
					},
				},
				StreamLabelsSize:                  21,
				MostRecentEntryTimestamp:          now,
				StreamSizeBytes:                   map[string]int64{},
				MostRecentEntryTimestampPerStream: map[string]time.Time{},
			},
		},
		{
			name:       "no resource attributes defined",
			otlpConfig: DefaultOTLPConfig(defaultGlobalOTLPConfig),
			generateLogs: func() plog.Logs {
				ld := plog.NewLogs()
				ld.ResourceLogs().AppendEmpty()
				ld.ResourceLogs().At(0).ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr("test body")
				ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				return ld
			},
			expectedPushRequest: logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: `{service_name="unknown_service"}`,
						Entries: []logproto.Entry{
							{
								Timestamp:          now,
								Line:               "test body",
								StructuredMetadata: push.LabelsAdapter{},
							},
						},
					},
				},
			},
			expectedStats: Stats{
				PolicyNumLines: map[string]int64{
					"others": 1,
				},
				LogLinesBytes: PolicyWithRetentionWithBytes{
					"others": {
						time.Hour: 9,
					},
				},
				StructuredMetadataBytes: PolicyWithRetentionWithBytes{
					"others": {
						time.Hour: 0,
					},
				},
				StreamLabelsSize:                  27,
				MostRecentEntryTimestamp:          now,
				StreamSizeBytes:                   map[string]int64{},
				MostRecentEntryTimestampPerStream: map[string]time.Time{},
			},
		},
		{
			name:       "service.name not defined in resource attributes",
			otlpConfig: DefaultOTLPConfig(defaultGlobalOTLPConfig),
			generateLogs: func() plog.Logs {
				ld := plog.NewLogs()
				ld.ResourceLogs().AppendEmpty().Resource().Attributes().PutStr("service.namespace", "foo")
				ld.ResourceLogs().At(0).ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr("test body")
				ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				return ld
			},
			expectedPushRequest: logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: `{service_name="unknown_service", service_namespace="foo"}`,
						Entries: []logproto.Entry{
							{
								Timestamp:          now,
								Line:               "test body",
								StructuredMetadata: push.LabelsAdapter{},
							},
						},
					},
				},
			},
			expectedStats: Stats{
				PolicyNumLines: map[string]int64{
					"others": 1,
				},
				LogLinesBytes: PolicyWithRetentionWithBytes{
					"others": {
						time.Hour: 9,
					},
				},
				StructuredMetadataBytes: PolicyWithRetentionWithBytes{
					"others": {
						time.Hour: 0,
					},
				},
				StreamLabelsSize:                  47,
				MostRecentEntryTimestamp:          now,
				StreamSizeBytes:                   map[string]int64{},
				MostRecentEntryTimestampPerStream: map[string]time.Time{},
			},
		},
		{
			name:       "service.name not defined and discovery candidate is empty",
			otlpConfig: DefaultOTLPConfig(defaultGlobalOTLPConfig),
			discoverServiceName: []string{
				"container_name",
			},
			generateLogs: func() plog.Logs {
				ld := plog.NewLogs()
				ld.ResourceLogs().AppendEmpty().Resource().Attributes().PutStr("container.name", "")
				ld.ResourceLogs().At(0).ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr("test body")
				ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0).SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				return ld
			},
			expectedPushRequest: logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: `{container_name="", service_name="unknown_service"}`,
						Entries: []logproto.Entry{
							{
								Timestamp:          now,
								Line:               "test body",
								StructuredMetadata: push.LabelsAdapter{},
							},
						},
					},
				},
			},
			expectedStats: Stats{
				PolicyNumLines: map[string]int64{
					"others": 1,
				},
				LogLinesBytes: PolicyWithRetentionWithBytes{
					"others": {
						time.Hour: 9,
					},
				},
				StructuredMetadataBytes: PolicyWithRetentionWithBytes{
					"others": {
						time.Hour: 0,
					},
				},
				StreamLabelsSize:                  41,
				MostRecentEntryTimestamp:          now,
				StreamSizeBytes:                   map[string]int64{},
				MostRecentEntryTimestampPerStream: map[string]time.Time{},
			},
		},
		{
			name:       "resource attributes and scope attributes stored as structured metadata",
			otlpConfig: DefaultOTLPConfig(defaultGlobalOTLPConfig),
			generateLogs: func() plog.Logs {
				ld := plog.NewLogs()
				ld.ResourceLogs().AppendEmpty()
				ld.ResourceLogs().At(0).Resource().Attributes().PutStr("service.name", "service-1")
				ld.ResourceLogs().At(0).Resource().Attributes().PutStr("service.image", "loki")
				ld.ResourceLogs().At(0).ScopeLogs().AppendEmpty()
				ld.ResourceLogs().At(0).ScopeLogs().At(0).Scope().SetName("fizz")
				ld.ResourceLogs().At(0).ScopeLogs().At(0).Scope().Attributes().PutStr("op", "buzz")
				for i := 0; i < 2; i++ {
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().AppendEmpty()
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).Body().SetStr(fmt.Sprintf("test body - %d", i))
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				}
				return ld
			},
			expectedPushRequest: logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: `{service_name="service-1"}`,
						Entries: []logproto.Entry{
							{
								Timestamp: now,
								Line:      "test body - 0",
								StructuredMetadata: push.LabelsAdapter{
									{
										Name:  "service_image",
										Value: "loki",
									},
									{
										Name:  "op",
										Value: "buzz",
									},
									{
										Name:  "scope_name",
										Value: "fizz",
									},
								},
							},
							{
								Timestamp: now,
								Line:      "test body - 1",
								StructuredMetadata: push.LabelsAdapter{
									{
										Name:  "service_image",
										Value: "loki",
									},
									{
										Name:  "op",
										Value: "buzz",
									},
									{
										Name:  "scope_name",
										Value: "fizz",
									},
								},
							},
						},
					},
				},
			},
			expectedStats: Stats{
				PolicyNumLines: map[string]int64{
					"service-1-policy": 2,
				},
				LogLinesBytes: PolicyWithRetentionWithBytes{
					"service-1-policy": {
						time.Hour: 26,
					},
				},
				StructuredMetadataBytes: PolicyWithRetentionWithBytes{
					"service-1-policy": {
						time.Hour: 37,
					},
				},
				StreamLabelsSize:                  21,
				MostRecentEntryTimestamp:          now,
				StreamSizeBytes:                   map[string]int64{},
				MostRecentEntryTimestampPerStream: map[string]time.Time{},
			},
		},
		{
			name:       "attributes with nested data",
			otlpConfig: DefaultOTLPConfig(defaultGlobalOTLPConfig),
			generateLogs: func() plog.Logs {
				ld := plog.NewLogs()
				ld.ResourceLogs().AppendEmpty()
				ld.ResourceLogs().At(0).Resource().Attributes().PutStr("service.name", "service-1")
				ld.ResourceLogs().At(0).Resource().Attributes().PutEmptyMap("resource.nested").PutStr("foo", "bar")
				ld.ResourceLogs().At(0).ScopeLogs().AppendEmpty()
				ld.ResourceLogs().At(0).ScopeLogs().At(0).Scope().SetName("fizz")
				ld.ResourceLogs().At(0).ScopeLogs().At(0).Scope().Attributes().PutEmptyMap("scope.nested").PutStr("foo", "bar")
				for i := 0; i < 2; i++ {
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().AppendEmpty()
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).Body().SetStr(fmt.Sprintf("test body - %d", i))
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).SetTimestamp(pcommon.Timestamp(now.UnixNano()))
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).Attributes().PutEmptyMap("log.nested").PutStr("foo", fmt.Sprintf("bar - %d", i))
				}
				return ld
			},
			expectedPushRequest: logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: `{service_name="service-1"}`,
						Entries: []logproto.Entry{
							{
								Timestamp: now,
								Line:      "test body - 0",
								StructuredMetadata: push.LabelsAdapter{
									{
										Name:  "log_nested_foo",
										Value: "bar - 0",
									},
									{
										Name:  "resource_nested_foo",
										Value: "bar",
									},
									{
										Name:  "scope_nested_foo",
										Value: "bar",
									},
									{
										Name:  "scope_name",
										Value: "fizz",
									},
								},
							},
							{
								Timestamp: now,
								Line:      "test body - 1",
								StructuredMetadata: push.LabelsAdapter{
									{
										Name:  "log_nested_foo",
										Value: "bar - 1",
									},
									{
										Name:  "resource_nested_foo",
										Value: "bar",
									},
									{
										Name:  "scope_nested_foo",
										Value: "bar",
									},
									{
										Name:  "scope_name",
										Value: "fizz",
									},
								},
							},
						},
					},
				},
			},
			expectedStats: Stats{
				PolicyNumLines: map[string]int64{
					"service-1-policy": 2,
				},
				LogLinesBytes: PolicyWithRetentionWithBytes{
					"service-1-policy": {
						time.Hour: 26,
					},
				},
				StructuredMetadataBytes: PolicyWithRetentionWithBytes{
					"service-1-policy": {
						time.Hour: 97,
					},
				},
				StreamLabelsSize:                  21,
				MostRecentEntryTimestamp:          now,
				StreamSizeBytes:                   map[string]int64{},
				MostRecentEntryTimestampPerStream: map[string]time.Time{},
			},
		},
		{
			name: "custom otlp config",
			otlpConfig: OTLPConfig{
				ResourceAttributes: ResourceAttributesConfig{
					AttributesConfig: []AttributesConfig{
						{
							Action:     IndexLabel,
							Attributes: []string{"pod.name"},
						},
						{
							Action: IndexLabel,
							Regex:  relabel.MustNewRegexp("service.*"),
						},
						{
							Action: Drop,
							Regex:  relabel.MustNewRegexp("drop.*"),
						},
						{
							Action:     StructuredMetadata,
							Attributes: []string{"resource.nested"},
						},
					},
				},
				ScopeAttributes: []AttributesConfig{
					{
						Action:     Drop,
						Attributes: []string{"drop.function"},
					},
				},
				LogAttributes: []AttributesConfig{
					{
						Action: StructuredMetadata,
						Regex:  relabel.MustNewRegexp(".*_id"),
					},
					{
						Action: Drop,
						Regex:  relabel.MustNewRegexp(".*"),
					},
				},
			},
			generateLogs: func() plog.Logs {
				ld := plog.NewLogs()
				ld.ResourceLogs().AppendEmpty()
				ld.ResourceLogs().At(0).Resource().Attributes().PutStr("service.name", "service-1")
				ld.ResourceLogs().At(0).Resource().Attributes().PutStr("pod.name", "service-1-abc")
				ld.ResourceLogs().At(0).Resource().Attributes().PutStr("pod.ip", "10.200.200.200")
				ld.ResourceLogs().At(0).Resource().Attributes().PutStr("drop.service.addr", "192.168.0.1")
				ld.ResourceLogs().At(0).Resource().Attributes().PutStr("drop.service.version", "v1")
				ld.ResourceLogs().At(0).Resource().Attributes().PutEmptyMap("resource.nested").PutStr("foo", "bar")
				ld.ResourceLogs().At(0).ScopeLogs().AppendEmpty()
				ld.ResourceLogs().At(0).ScopeLogs().At(0).Scope().SetName("fizz")
				ld.ResourceLogs().At(0).ScopeLogs().At(0).Scope().Attributes().PutStr("drop.function", "login")
				ld.ResourceLogs().At(0).ScopeLogs().At(0).Scope().Attributes().PutEmptyMap("scope.nested").PutStr("foo", "bar")
				for i := 0; i < 2; i++ {
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().AppendEmpty()
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).Body().SetStr(fmt.Sprintf("test body - %d", i))
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).SetTimestamp(pcommon.Timestamp(now.UnixNano()))
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).Attributes().PutStr("user_id", "u1")
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).Attributes().PutStr("order_id", "o1")
					ld.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(i).Attributes().PutEmptyMap("drop.log.nested").PutStr("foo", fmt.Sprintf("bar - %d", i))
				}
				return ld
			},
			expectedPushRequest: logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: `{pod_name="service-1-abc", service_name="service-1"}`,
						Entries: []logproto.Entry{
							{
								Timestamp: now,
								Line:      "test body - 0",
								StructuredMetadata: push.LabelsAdapter{
									{
										Name:  "user_id",
										Value: "u1",
									},
									{
										Name:  "order_id",
										Value: "o1",
									},
									{
										Name:  "pod_ip",
										Value: "10.200.200.200",
									},
									{
										Name:  "resource_nested_foo",
										Value: "bar",
									},
									{
										Name:  "scope_nested_foo",
										Value: "bar",
									},
									{
										Name:  "scope_name",
										Value: "fizz",
									},
								},
							},
							{
								Timestamp: now,
								Line:      "test body - 1",
								StructuredMetadata: push.LabelsAdapter{
									{
										Name:  "user_id",
										Value: "u1",
									},
									{
										Name:  "order_id",
										Value: "o1",
									},
									{
										Name:  "pod_ip",
										Value: "10.200.200.200",
									},
									{
										Name:  "resource_nested_foo",
										Value: "bar",
									},
									{
										Name:  "scope_nested_foo",
										Value: "bar",
									},
									{
										Name:  "scope_name",
										Value: "fizz",
									},
								},
							},
						},
					},
				},
			},
			expectedStats: Stats{
				PolicyNumLines: map[string]int64{
					"service-1-policy": 2,
				},
				LogLinesBytes: PolicyWithRetentionWithBytes{
					"service-1-policy": {
						time.Hour: 26,
					},
				},
				StructuredMetadataBytes: PolicyWithRetentionWithBytes{
					"service-1-policy": {
						time.Hour: 113,
					},
				},
				StreamLabelsSize:                  42,
				MostRecentEntryTimestamp:          now,
				StreamSizeBytes:                   map[string]int64{},
				MostRecentEntryTimestampPerStream: map[string]time.Time{},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discoverServiceName := defaultServiceDetection
			if tc.discoverServiceName != nil {
				discoverServiceName = tc.discoverServiceName
			}

			stats := NewPushStats()
			tracker := NewMockTracker()
			streamResolver := newMockStreamResolver("fake", &fakeLimits{})
			streamResolver.policyForOverride = func(_ context.Context, lbs labels.Labels) string {
				if lbs.Get("service_name") == "service-1" {
					return "service-1-policy"
				}
				return "others"
			}

			pushReq, err := otlpToLokiPushRequest(
				context.Background(),
				tc.generateLogs(),
				"foo",
				tc.otlpConfig,
				nil,
				discoverServiceName,
				tracker,
				stats,
				log.NewNopLogger(),
				streamResolver,
				constants.OTLP,
				false,
			)
			require.NoError(t, err)
			require.Equal(t, tc.expectedPushRequest, flatOTLPRequest(pushReq))

			// TotalExpandedEntriesSize is the size of each entry after resource/scope attributes have been
			// merged into its structured metadata, which is exactly what expectedPushRequest's entries already
			// contain.
			expectedStats := tc.expectedStats
			for _, stream := range tc.expectedPushRequest.Streams {
				for i := range stream.Entries {
					expectedStats.TotalExpandedEntriesSize += int64(util.EntryTotalSize(&stream.Entries[i]))
				}
			}

			require.Equal(t, expectedStats, *stats)

			totalBytes := 0.0
			for _, policyMapping := range stats.LogLinesBytes {
				for _, b := range policyMapping {
					totalBytes += float64(b)
				}
			}
			for _, policyMapping := range stats.StructuredMetadataBytes {
				for _, b := range policyMapping {
					totalBytes += float64(b)
				}
			}
			require.Equal(t, totalBytes, tracker.Total(), "Total tracked bytes must equal total bytes of the stats.")
		})
	}
}

func TestOTLPToLokiPushRequestAttributeExpansionReport(t *testing.T) {
	now := time.Unix(0, time.Now().UnixNano())
	otlpConfig := DefaultOTLPConfig(GlobalOTLPConfig{
		DefaultOTLPResourceAttributesAsIndexLabels: []string{"service.name"},
	})
	generateLogs := func() plog.Logs {
		logs := plog.NewLogs()
		resourceLogs := logs.ResourceLogs().AppendEmpty()
		resourceLogs.Resource().Attributes().PutStr("service.name", "svc")
		resourceLogs.Resource().Attributes().PutStr("cluster", "prod")
		resourceLogs.Resource().Attributes().PutStr("cloud.region", "us-east-1")

		scopeLogs := resourceLogs.ScopeLogs().AppendEmpty()
		scopeLogs.Scope().SetName("testlib")
		for range 3 {
			record := scopeLogs.LogRecords().AppendEmpty()
			record.Body().SetStr("a log line")
			record.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
		}
		return logs
	}

	for _, tc := range []struct {
		name           string
		expectedReport *otlpattrs.Report
	}{
		{
			name: "enabled",
			expectedReport: &otlpattrs.Report{
				Records:                3,
				Attributes:             3, // service.name is promoted as label
				AttributeExpandedBytes: 147,
				Top: []otlpattrs.Attribute{
					{Kind: otlpattrs.KindResource, Name: "cloud_region", Records: 3, ExpandedBytes: 63},
					{Kind: otlpattrs.KindScope, Name: "scope_name", Records: 3, ExpandedBytes: 51},
					{Kind: otlpattrs.KindResource, Name: "cluster", Records: 3, ExpandedBytes: 33},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenantConfigs, err := runtime.NewTenantConfigs(otlpAttributeExpansionTenantConfigs{})
			require.NoError(t, err)

			stats := NewPushStats()
			streamResolver := newMockStreamResolver("fake", &fakeLimits{})
			streamResolver.policyForOverride = func(_ context.Context, _ labels.Labels) string {
				return "test-policy"
			}

			_, err = otlpToLokiPushRequest(
				context.Background(),
				generateLogs(),
				"test-user",
				otlpConfig,
				tenantConfigs,
				[]string{},
				NewMockTracker(),
				stats,
				log.NewNopLogger(),
				streamResolver,
				constants.OTLP,
				false,
			)
			require.NoError(t, err)

			require.NotNil(t, stats.OTLPAttributes)
			require.Equal(t, *tc.expectedReport, stats.OTLPAttributes.Report(0))
		})
	}
}

type otlpStreamLoggingConfig struct{}

func (otlpStreamLoggingConfig) TenantConfig(string) *runtime.Config {
	return &runtime.Config{LogPushRequestStreams: true, LogOTLPAttributeExpansion: true}
}

func TestOTLPAttributeExpansion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*OTLPConfig)
		backfill  bool
	}{
		{name: "shared resources and scopes"},
		{name: "log attributes split scopes", configure: func(c *OTLPConfig) {
			c.LogAttributes = []AttributesConfig{{Action: IndexLabel, Attributes: []string{"route"}}}
		}},
		{name: "severity splits scopes", configure: func(c *OTLPConfig) { c.SeverityTextAsLabel = true }},
		{name: "dropped attributes", configure: func(c *OTLPConfig) {
			c.ResourceAttributes.AttributesConfig = append(c.ResourceAttributes.AttributesConfig, AttributesConfig{Action: Drop, Attributes: []string{"resource.id"}})
			c.ScopeAttributes = []AttributesConfig{{Action: Drop, Attributes: []string{"scope.id"}}}
			c.LogAttributes = []AttributesConfig{{Action: Drop, Attributes: []string{"route"}}}
		}},
		{name: "backfill labels", backfill: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultOTLPConfig(defaultGlobalOTLPConfig)
			if tc.configure != nil {
				tc.configure(&cfg)
			}
			logs := plog.NewLogs()
			at := pcommon.Timestamp(time.Unix(123456, 0).UnixNano())
			// prepare the otlp push request
			for r := range 3 {
				resource := logs.ResourceLogs().AppendEmpty()
				// The first two resources share labels but have different metadata.
				resource.Resource().Attributes().PutStr("service.name", fmt.Sprintf("service-%d", r/2))
				resource.Resource().Attributes().PutStr("resource.id", fmt.Sprint(r))
				for s := range 3 {
					scope := resource.ScopeLogs().AppendEmpty()
					scope.Scope().Attributes().PutStr("scope.id", fmt.Sprint(s))
					// Empty scope between two populated scopes.
					if s == 1 {
						continue
					}
					for e := range 4 {
						record := scope.LogRecords().AppendEmpty()
						record.SetTimestamp(at + pcommon.Timestamp(e))
						record.Body().SetStr(fmt.Sprintf("resource-%d/scope-%d/entry-%d", r, s, e))
						record.Attributes().PutStr("route", fmt.Sprint(e%2))
						record.SetSeverityText([]string{"INFO", "ERROR"}[e%2])
					}
				}
			}

			// prepare the config
			ctx := context.Background()
			if tc.backfill {
				ctx = InjectBackfillShardContext(ctx, testBackfillShard)
			}
			configs, err := runtime.NewTenantConfigs(otlpStreamLoggingConfig{})
			require.NoError(t, err)
			resolver := newMockStreamResolver("test", &fakeLimits{})
			resolver.policyForOverride = func(_ context.Context, lbs labels.Labels) string {
				return lbs.Get("service_name") + "/" + lbs.Get("route")
			}
			parse := func(deferExpansion bool) (*logproto.InternalPushRequest, *Stats, float64) {
				stats, tracker := NewPushStats(), NewMockTracker()
				req, err := otlpToLokiPushRequest(ctx, logs, "test", cfg, configs, nil, tracker, stats, log.NewNopLogger(), resolver, constants.OTLP, deferExpansion)
				require.NoError(t, err)
				return req, stats, tracker.Total()
			}

			// parse the push request with and without expansion
			expanded, expandedStats, expandedTracked := parse(false)
			nested, nestedStats, nestedTracked := parse(true)

			// ensure both of them have same logical data and statistics
			require.Equal(t, expandedStats, nestedStats, "representation must not change parser statistics")
			require.Equal(t, expandedTracked, nestedTracked)
			var received int64
			for _, byPolicy := range []PolicyWithRetentionWithBytes{expandedStats.LogLinesBytes, expandedStats.StructuredMetadataBytes} {
				for _, byRetention := range byPolicy {
					for _, size := range byRetention {
						received += size
					}
				}
			}
			require.Equal(t, float64(received), expandedTracked)
			require.Len(t, nested.Streams, len(expanded.Streams))
			want := map[string]logproto.Stream{}
			for _, stream := range expanded.Streams {
				want[stream.Labels] = stream.FlatView()
			}
			for _, stream := range nested.Streams {
				flat := stream.FlatView()
				expected, ok := want[flat.Labels]
				require.True(t, ok)
				require.Len(t, flat.Entries, len(expected.Entries))
				for i, entry := range flat.Entries {
					require.Equal(t, expected.Entries[i].Timestamp, entry.Timestamp)
					require.Equal(t, expected.Entries[i].Line, entry.Line)
					require.ElementsMatch(t, expected.Entries[i].StructuredMetadata, entry.StructuredMetadata)
				}
				if tc.backfill {
					requireBackfillLabels(t, stream.Labels)
				}
				require.Positive(t, stream.EntryCount())
				resources := 1
				if strings.Contains(stream.Labels, `service_name="service-0"`) {
					resources = 2
				}
				require.Len(t, stream.ResourceLogs, resources)
				for _, resource := range stream.ResourceLogs {
					require.Len(t, resource.ScopeLogs, 2, "empty scopes must not allocate entry groups")
					for _, scope := range resource.ScopeLogs {
						for _, entry := range scope.Entries {
							for _, attr := range entry.StructuredMetadata {
								require.NotContains(t, []string{"resource_id", "scope_id"}, attr.Name)
							}
						}
					}
				}
			}
		})
	}
}

func TestOTLPStreamCreation(t *testing.T) {
	const (
		resourceAttributeAsLabels       = `{service_name="test-service"}`
		resourceAndLogAttributeAsLabels = `{route="indexed", service_name="test-service"}`
		invalidUTF8Route                = "\xff"
	)
	for _, tc := range []struct {
		name        string
		routes      []string // An empty string means the record has no route attribute.
		wantStreams map[string][]string
		wantErrors  int
	}{
		{
			name:        "all log attributes indexed",
			routes:      []string{"indexed", "indexed"},
			wantStreams: map[string][]string{resourceAndLogAttributeAsLabels: {"entry-0", "entry-1"}},
		},
		{
			name:   "mixed indexed and unindexed log attributes",
			routes: []string{"indexed", "", "indexed", ""},
			wantStreams: map[string][]string{
				resourceAndLogAttributeAsLabels: {"entry-0", "entry-2"},
				resourceAttributeAsLabels:       {"entry-1", "entry-3"},
			},
		},
		{
			name:        "no log attributes indexed",
			routes:      []string{"", ""},
			wantStreams: map[string][]string{resourceAttributeAsLabels: {"entry-0", "entry-1"}},
		},
		{
			name:        "all log label values invalid UTF-8",
			routes:      []string{invalidUTF8Route, invalidUTF8Route},
			wantStreams: map[string][]string{},
			wantErrors:  2,
		},
		{
			name:   "mixed UTF-8 and non UTF-8 label values",
			routes: []string{invalidUTF8Route, "indexed", "", invalidUTF8Route},
			wantStreams: map[string][]string{
				resourceAndLogAttributeAsLabels: {"entry-1"},
				resourceAttributeAsLabels:       {"entry-2"},
			},
			wantErrors: 2,
		},
		{
			name:        "empty scope",
			wantStreams: map[string][]string{},
		},
	} {
		for _, deferExpansion := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deferExpansion=%t", tc.name, deferExpansion), func(t *testing.T) {
				cfg := DefaultOTLPConfig(defaultGlobalOTLPConfig)
				cfg.LogAttributes = []AttributesConfig{{Action: IndexLabel, Attributes: []string{"route"}}}
				logs := plog.NewLogs()
				// An empty resource must not create an extra stream in a populated request.
				logs.ResourceLogs().AppendEmpty().Resource().Attributes().PutStr("service.name", "empty-resource")
				resource := logs.ResourceLogs().AppendEmpty()
				resource.Resource().Attributes().PutStr("service.name", "test-service")
				scope := resource.ScopeLogs().AppendEmpty()
				for i, route := range tc.routes {
					record := scope.LogRecords().AppendEmpty()
					record.SetTimestamp(123456)
					record.Body().SetStr(fmt.Sprintf("entry-%d", i))
					if route != "" {
						record.Attributes().PutStr("route", route)
					}
				}

				stats := NewPushStats()
				req, err := otlpToLokiPushRequest(t.Context(), logs, "test", cfg, nil, nil, nil, stats, log.NewNopLogger(), newMockStreamResolver("test", &fakeLimits{}), constants.OTLP, deferExpansion)
				require.NoError(t, err)
				require.Len(t, stats.Errs, tc.wantErrors)
				for _, err := range stats.Errs {
					require.ErrorContains(t, err, "invalid labels with log attributes")
				}
				require.Len(t, req.Streams, len(tc.wantStreams))
				got := make(map[string][]string, len(req.Streams))
				for _, stream := range req.Streams {
					require.Positive(t, stream.EntryCount())
					for _, entry := range stream.FlatView().Entries {
						got[stream.Labels] = append(got[stream.Labels], entry.Line)
					}
				}
				require.Equal(t, tc.wantStreams, got)
				if len(tc.wantStreams) == 0 {
					require.Zero(t, stats.StreamLabelsSize)
				}
			})
		}
	}
}

func TestOTLPUnexpandedAttributePrecedence(t *testing.T) {
	logs := plog.NewLogs()
	resource := logs.ResourceLogs().AppendEmpty()
	resource.Resource().Attributes().PutStr("service.name", "test")
	resource.Resource().Attributes().PutStr("key", "resource")
	scope := resource.ScopeLogs().AppendEmpty()
	scope.Scope().Attributes().PutStr("key", "scope")
	for i := range 2 {
		record := scope.LogRecords().AppendEmpty()
		record.SetTimestamp(123456)
		record.Body().SetStr(fmt.Sprint(i))
		if i == 0 {
			record.Attributes().PutStr("key", "entry")
		}
	}
	req, err := otlpToLokiPushRequest(context.Background(), logs, "test", DefaultOTLPConfig(defaultGlobalOTLPConfig), nil, nil, nil, NewPushStats(), log.NewNopLogger(), newMockStreamResolver("test", &fakeLimits{}), constants.OTLP, true)
	require.NoError(t, err)
	require.Len(t, req.Streams, 1)
	res := req.Streams[0].ResourceLogs[0]
	require.Equal(t, []logproto.LabelAdapter{{Name: "key", Value: "resource"}}, res.Attrs)
	require.Equal(t, []logproto.LabelAdapter{{Name: "key", Value: "scope"}}, res.ScopeLogs[0].Attrs)
	flat := req.Streams[0].FlatView()
	require.Equal(t, []logproto.LabelAdapter{{Name: "key", Value: "entry"}}, []logproto.LabelAdapter(flat.Entries[0].StructuredMetadata))
	require.Equal(t, []logproto.LabelAdapter{{Name: "key", Value: "scope"}}, []logproto.LabelAdapter(flat.Entries[1].StructuredMetadata))
}

func BenchmarkOTLPAttributeExpansion(b *testing.B) {
	logs := plog.NewLogs()
	resource := logs.ResourceLogs().AppendEmpty()
	resource.Resource().Attributes().PutStr("service.name", "test")
	scope := resource.ScopeLogs().AppendEmpty()
	for i := range 20 {
		resource.Resource().Attributes().PutStr(fmt.Sprintf("resource_%d", i), "a shared resource attribute value")
	}
	for i := range 10 {
		scope.Scope().Attributes().PutStr(fmt.Sprintf("scope_%d", i), "a shared scope attribute value")
	}
	for range 1000 {
		record := scope.LogRecords().AppendEmpty()
		record.SetTimestamp(123456)
		record.Body().SetStr("a log line with shared resource and scope attributes")
		record.Attributes().PutStr("entry", "value")
	}
	cfg := DefaultOTLPConfig(defaultGlobalOTLPConfig)
	resolver := newMockStreamResolver("test", &fakeLimits{})
	for _, deferExpansion := range []bool{false, true} {
		b.Run(fmt.Sprintf("deferExpansion=%t", deferExpansion), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, err := otlpToLokiPushRequest(context.Background(), logs, "test", cfg, nil, nil, nil, NewPushStats(), log.NewNopLogger(), resolver, constants.OTLP, deferExpansion)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestOTLPLogToPushEntry(t *testing.T) {
	now := time.Unix(0, time.Now().UnixNano())

	for _, tc := range []struct {
		name           string
		buildLogRecord func() plog.LogRecord
		expectedResp   push.Entry
	}{
		{
			name: "only body and timestamp set",
			buildLogRecord: func() plog.LogRecord {
				log := plog.NewLogRecord()
				log.Body().SetStr("log body")
				log.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				return log
			},
			expectedResp: push.Entry{
				Timestamp:          now,
				Line:               "log body",
				StructuredMetadata: push.LabelsAdapter{},
			},
		},
		{
			name: "all the values set",
			buildLogRecord: func() plog.LogRecord {
				log := plog.NewLogRecord()
				log.Body().SetStr("log body")
				log.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				log.SetObservedTimestamp(pcommon.Timestamp(now.UnixNano() + 1))
				log.SetSeverityNumber(plog.SeverityNumberDebug)
				log.SetSeverityText("debug")
				log.SetDroppedAttributesCount(1)
				log.SetFlags(plog.DefaultLogRecordFlags.WithIsSampled(true))
				log.SetTraceID([16]byte{0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78})
				log.SetSpanID([8]byte{0x12, 0x23, 0xAD, 0x12, 0x23, 0xAD, 0x12, 0x23})
				log.SetEventName("my.event")
				log.Attributes().PutStr("foo", "bar")

				return log
			},
			expectedResp: push.Entry{
				Timestamp: now,
				Line:      "log body",
				StructuredMetadata: push.LabelsAdapter{
					{
						Name:  "foo",
						Value: "bar",
					},
					{
						Name:  "observed_timestamp",
						Value: fmt.Sprintf("%d", now.UnixNano()+1),
					},
					{
						Name:  "severity_number",
						Value: "5",
					},
					{
						Name:  "severity_text",
						Value: "debug",
					},
					{
						Name:  "dropped_attributes_count",
						Value: "1",
					},
					{
						Name:  "flags",
						Value: fmt.Sprintf("%d", plog.DefaultLogRecordFlags.WithIsSampled(true)),
					},
					{
						Name:  "trace_id",
						Value: "12345678123456781234567812345678",
					},
					{
						Name:  "span_id",
						Value: "1223ad1223ad1223",
					},
					{
						Name:  "event_name",
						Value: "my.event",
					},
				},
			},
		},
		{
			name: "event_name attribute conflicts with EventName field — OTLP field wins",
			buildLogRecord: func() plog.LogRecord {
				log := plog.NewLogRecord()
				log.Body().SetStr("log body")
				log.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				log.SetEventName("otlp.field")
				log.Attributes().PutStr(OTLPEventName, "attribute.value")

				return log
			},
			expectedResp: push.Entry{
				Timestamp: now,
				Line:      "log body",
				StructuredMetadata: push.LabelsAdapter{
					{
						Name:  "event_name",
						Value: "otlp.field",
					},
				},
			},
		},
		{
			name: "event_name only",
			buildLogRecord: func() plog.LogRecord {
				log := plog.NewLogRecord()
				log.Body().SetStr("log body")
				log.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
				log.SetEventName("session.start")

				return log
			},
			expectedResp: push.Entry{
				Timestamp: now,
				Line:      "log body",
				StructuredMetadata: push.LabelsAdapter{
					{
						Name:  "event_name",
						Value: "session.start",
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, res, err := otlpLogToPushEntry(tc.buildLogRecord(), DefaultOTLPConfig(defaultGlobalOTLPConfig), false, nil)
			require.NoError(t, err)
			require.Equal(t, tc.expectedResp, res)
		})
	}
}

func TestOtlpError(t *testing.T) {
	for _, tc := range []struct {
		name         string
		msg          string
		inCode       int
		expectedCode int
	}{
		{
			name:         "500 error maps 503",
			msg:          "test error 500 to 503",
			inCode:       http.StatusInternalServerError,
			expectedCode: http.StatusServiceUnavailable,
		},
		{
			name:         "other error",
			msg:          "test error",
			inCode:       http.StatusForbidden,
			expectedCode: http.StatusForbidden,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.NewNopLogger()

			r := httptest.NewRecorder()
			OTLPError(r, tc.msg, tc.inCode, logger)

			require.Equal(t, tc.expectedCode, r.Code)
			require.Equal(t, "application/octet-stream", r.Header().Get("Content-Type"))

			respStatus := &status.Status{}
			require.NoError(t, proto.Unmarshal(r.Body.Bytes(), respStatus))

			require.Equal(t, tc.msg, respStatus.Message)
			require.EqualValues(t, 0, respStatus.Code)
		})
	}
}

func TestOTLPLogAttributesAsIndexLabels(t *testing.T) {
	now := time.Unix(0, time.Now().UnixNano())

	// Create a custom OTLP config that indexes log attributes
	customOTLPConfig := DefaultOTLPConfig(GlobalOTLPConfig{
		DefaultOTLPResourceAttributesAsIndexLabels: []string{"service.name"},
	})

	// Override the LogAttributes to include IndexLabel action
	customOTLPConfig.LogAttributes = []AttributesConfig{
		{
			// Index detected_level and log.level as labels
			Action:     IndexLabel,
			Attributes: []string{"detected_level", "log.level"},
		},
		{
			// Keep other attributes as structured metadata
			Action:     StructuredMetadata,
			Attributes: []string{"trace_id", "error_code", "component"},
		},
	}

	// Generate logs with different log.level attributes
	generateLogs := func() plog.Logs {
		ld := plog.NewLogs()

		// Create resource with service name
		rl := ld.ResourceLogs().AppendEmpty()
		rl.Resource().Attributes().PutStr("service.name", "test-service")

		// Create scope logs
		sl := rl.ScopeLogs().AppendEmpty()

		// Add log with "info" level
		infoLog := sl.LogRecords().AppendEmpty()
		infoLog.Body().SetStr("This is an info message")
		infoLog.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
		infoLog.Attributes().PutStr("detected_level", "info")
		infoLog.Attributes().PutStr("trace_id", "abc123")

		// Add log with "error" level
		errorLog := sl.LogRecords().AppendEmpty()
		errorLog.Body().SetStr("This is an error message")
		errorLog.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
		errorLog.Attributes().PutStr("detected_level", "error")
		errorLog.Attributes().PutStr("error_code", "500")

		// Add log with "debug" level using log.level instead
		debugLog := sl.LogRecords().AppendEmpty()
		debugLog.Body().SetStr("This is a debug message")
		debugLog.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
		debugLog.Attributes().PutStr("log.level", "debug")
		debugLog.Attributes().PutStr("component", "database")

		return ld
	}

	// Run the test
	stats := NewPushStats()
	tracker := NewMockTracker()
	streamResolver := newMockStreamResolver("fake", &fakeLimits{})

	// All logs will use the same policy for simplicity
	streamResolver.policyForOverride = func(_ context.Context, _ labels.Labels) string {
		return "test-policy"
	}

	// Convert OTLP logs to Loki push request
	pushReq, err := otlpToLokiPushRequest(
		context.Background(),
		generateLogs(),
		"test-user",
		customOTLPConfig,
		nil,
		[]string{}, // No service name discovery needed
		tracker,
		stats,
		log.NewNopLogger(),
		streamResolver,
		constants.OTLP,
		false,
	)
	require.NoError(t, err)

	// Debug: Print the actual streams we got
	t.Logf("Number of streams: %d", len(pushReq.Streams))
	for i, stream := range pushReq.Streams {
		t.Logf("Stream %d: Labels=%s, Entries=%d", i, stream.Labels, stream.EntryCount())
	}

	require.Len(t, pushReq.Streams, 3)

	// Create a map of streams by labels for easier verification
	streamsByLabels := make(map[string]logproto.Stream)
	for _, stream := range pushReq.Streams {
		require.Positive(t, stream.EntryCount())
		streamsByLabels[stream.Labels] = stream.FlatView()
	}

	// Check for each expected log level in the streams
	infoStreamFound := false
	errorStreamFound := false
	debugStreamFound := false

	for lbs, stream := range streamsByLabels {
		t.Logf("Checking stream with labels: %s", lbs)

		if strings.Contains(lbs, "detected_level=\"info\"") {
			infoStreamFound = true
			require.Equal(t, "This is an info message", stream.Entries[0].Line)
		}
		if strings.Contains(lbs, "detected_level=\"error\"") {
			errorStreamFound = true
			require.Equal(t, "This is an error message", stream.Entries[0].Line)
		}
		if strings.Contains(lbs, "log_level=\"debug\"") {
			debugStreamFound = true
			require.Equal(t, "This is a debug message", stream.Entries[0].Line)
		}
	}

	require.True(t, infoStreamFound, "Stream with info level not found")
	require.True(t, errorStreamFound, "Stream with error level not found")
	require.True(t, debugStreamFound, "Stream with debug level not found")

	// With no shared metadata, each promoted stream owns just its own entries.
	require.Len(t, tracker.receivedBytes, len(streamsByLabels))
	for lbs, stream := range streamsByLabels {
		require.Equal(t, float64(util.EntriesTotalSize(stream.Entries)), tracker.receivedBytes[lbs], lbs)
	}

	// Verify stats
	require.Equal(t, int64(3), stats.PolicyNumLines["test-policy"], "Should have counted 3 log lines")
}

func TestOTLPStructuredMetadataCalculation(t *testing.T) {
	now := time.Unix(0, time.Now().UnixNano())

	generateLogs := func() plog.Logs {
		ld := plog.NewLogs()

		// Create resource with attributes
		rl := ld.ResourceLogs().AppendEmpty()
		rl.Resource().Attributes().PutStr("service.name", "test-service")
		rl.Resource().Attributes().PutStr("resource.key", "resource.value")

		// Create scope with attributes
		sl := rl.ScopeLogs().AppendEmpty()
		sl.Scope().SetName("test-scope")
		sl.Scope().Attributes().PutStr("scope.key", "scope.value")

		// Add a log record with minimal metadata
		logRecord := sl.LogRecords().AppendEmpty()
		logRecord.Body().SetStr("Test entry with minimal metadata")
		logRecord.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
		logRecord.Attributes().PutStr("entry.key", "entry.value")

		return ld
	}

	// Run the test
	stats := NewPushStats()
	tracker := NewMockTracker()
	streamResolver := newMockStreamResolver("fake", &fakeLimits{})

	streamResolver.policyForOverride = func(_ context.Context, _ labels.Labels) string {
		return "test-policy"
	}

	// Convert OTLP logs to Loki push request
	pushReq, err := otlpToLokiPushRequest(
		context.Background(),
		generateLogs(),
		"test-user",
		DefaultOTLPConfig(defaultGlobalOTLPConfig),
		nil,        // tenantConfigs
		[]string{}, // discoverServiceName
		tracker,
		stats,
		log.NewNopLogger(),
		streamResolver,
		constants.OTLP,
		false,
	)
	require.NoError(t, err)

	// Verify there is exactly one stream
	require.Equal(t, 1, len(pushReq.Streams))

	// Verify we have a single entry with all the expected metadata
	stream := pushReq.Streams[0].FlatView()
	require.Equal(t, 1, len(stream.Entries))

	// Verify the structured metadata bytes are positive
	require.Greater(t, stats.StructuredMetadataBytes["test-policy"][time.Hour], int64(0),
		"Structured metadata bytes should be positive")

	// Verify we can find the resource, scope, and entry metadata in the entry
	entry := stream.Entries[0]

	resourceMetadataFound := false
	scopeMetadataFound := false
	entryMetadataFound := false

	for _, metadata := range entry.StructuredMetadata {
		if metadata.Name == "resource_key" && metadata.Value == "resource.value" {
			resourceMetadataFound = true
		}
		if metadata.Name == "scope_key" && metadata.Value == "scope.value" {
			scopeMetadataFound = true
		}
		if metadata.Name == "entry_key" && metadata.Value == "entry.value" {
			entryMetadataFound = true
		}
	}

	require.True(t, resourceMetadataFound, "Resource metadata should be present in the entry")
	require.True(t, scopeMetadataFound, "Scope metadata should be present in the entry")
	require.True(t, entryMetadataFound, "Entry metadata should be present in the entry")
}

func TestNegativeMetadataScenarioExplicit(t *testing.T) {
	// This test explicitly demonstrates how negative structured metadata size values
	// could occur when subtracting resource/scope attributes from total structured metadata size

	// Setup: Create metadata with a label that would be excluded from size calculation
	resourceMeta := push.LabelsAdapter{
		{Name: "resource_key", Value: "resource_value"}, // 27 bytes
		{Name: "excluded_label", Value: "value"},        // This would be excluded from size calculation
	}

	scopeMeta := push.LabelsAdapter{
		{Name: "scope_key", Value: "scope_value"}, // 20 bytes
	}

	entryMeta := push.LabelsAdapter{
		{Name: "entry_key", Value: "entry_value"}, // 20 bytes
	}

	// ExcludedStructuredMetadataLabels would exclude certain labels
	// from size calculations.
	calculateSize := func(labels push.LabelsAdapter) int {
		size := 0
		for _, label := range labels {
			// Simulate a label being excluded from size calc
			if label.Name != "excluded_label" {
				size += len(label.Name) + len(label.Value)
			}
		}
		return size
	}

	// Calculate sizes with simulated exclusions
	resourceSize := calculateSize(resourceMeta) // 27 bytes (excluded_label not counted)
	scopeSize := calculateSize(scopeMeta)       // 20 bytes
	entrySize := calculateSize(entryMeta)       // 20 bytes

	// The original approach:
	// 1. Add resource and scope attributes to entry metadata
	combined := make(push.LabelsAdapter, 0)
	combined = append(combined, entryMeta...)
	combined = append(combined, resourceMeta...)
	combined = append(combined, scopeMeta...)

	// 2. Calculate combined size (with certain labels excluded)
	combinedSize := calculateSize(combined) // Should be 27 + 20 + 20 = 67 bytes

	// 3. Calculate entry-specific metadata by subtraction
	//    metadataSize := int64(combinedSize - resourceSize - scopeSize)
	oldCalculation := combinedSize - resourceSize - scopeSize

	// Should be: 67 - 27 - 20 = 20 bytes, which equals entrySize

	t.Logf("Resource size: %d bytes", resourceSize)
	t.Logf("Scope size: %d bytes", scopeSize)
	t.Logf("Entry size: %d bytes", entrySize)
	t.Logf("Combined size: %d bytes", combinedSize)
	t.Logf("Old calculation (combined - resource - scope): %d bytes", oldCalculation)

	// Now, to demonstrate how this could produce negative values:
	// In reality, due to potential inconsistencies in how labels were excluded/combined/normalized,
	// the combined size could be LESS than the sum of parts
	simulatedRealCombinedSize := resourceSize + scopeSize - 5 // 5 bytes less than sum

	// Using the original calculation method:
	simulatedRealCalculation := simulatedRealCombinedSize - resourceSize - scopeSize
	// This will be: (27 + 20 - 5) - 27 - 20 = 42 - 47 = -5 bytes

	t.Logf("Simulated real combined size: %d bytes", simulatedRealCombinedSize)
	t.Logf("Simulated real calculation (old method): %d bytes", simulatedRealCalculation)

	// This would be a negative value!
	require.Less(t, simulatedRealCalculation, 0,
		"This demonstrates how the old calculation could produce negative values")

	// Directly use entry's size before combining
	t.Logf("New calculation (direct entry size): %d bytes", entrySize)
	require.Equal(t, entrySize, 20,
		"New calculation provides correct entry size")
	require.Greater(t, entrySize, 0,
		"New calculation always produces non-negative values")
}

func TestOTLPSeverityTextAsLabel(t *testing.T) {
	now := time.Unix(0, time.Now().UnixNano())

	// Create a custom OTLP config with severity_text as label enabled
	customOTLPConfig := DefaultOTLPConfig(GlobalOTLPConfig{
		DefaultOTLPResourceAttributesAsIndexLabels: []string{"service.name"},
	})

	// Explicitly set SeverityTextAsLabel to true for this test
	customOTLPConfig.SeverityTextAsLabel = true

	// Generate logs with different severity_text values
	generateLogs := func() plog.Logs {
		ld := plog.NewLogs()

		// Create resource with service name
		rl := ld.ResourceLogs().AppendEmpty()
		rl.Resource().Attributes().PutStr("service.name", "test-service")

		// Create scope logs
		sl := rl.ScopeLogs().AppendEmpty()

		// Add log with "INFO" severity
		infoLog := sl.LogRecords().AppendEmpty()
		infoLog.Body().SetStr("This is an info message")
		infoLog.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
		infoLog.SetSeverityText("INFO")

		// Add log with "ERROR" severity
		errorLog := sl.LogRecords().AppendEmpty()
		errorLog.Body().SetStr("This is an error message")
		errorLog.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
		errorLog.SetSeverityText("ERROR")

		// Add log with "DEBUG" severity
		debugLog := sl.LogRecords().AppendEmpty()
		debugLog.Body().SetStr("This is a debug message")
		debugLog.SetTimestamp(pcommon.Timestamp(now.UnixNano()))
		debugLog.SetSeverityText("DEBUG")

		return ld
	}

	// Run the test
	stats := NewPushStats()
	tracker := NewMockTracker()
	streamResolver := newMockStreamResolver("fake", &fakeLimits{})

	// All logs will use the same policy for simplicity
	streamResolver.policyForOverride = func(_ context.Context, _ labels.Labels) string {
		return "test-policy"
	}

	// Convert OTLP logs to Loki push request
	pushReq, err := otlpToLokiPushRequest(
		context.Background(),
		generateLogs(),
		"test-user",
		customOTLPConfig,
		nil,
		[]string{}, // No service name discovery needed
		tracker,
		stats,
		log.NewNopLogger(),
		streamResolver,
		constants.OTLP,
		false,
	)
	require.NoError(t, err)

	// Debug: Print the actual streams we got
	t.Logf("Number of streams: %d", len(pushReq.Streams))
	for i, stream := range pushReq.Streams {
		t.Logf("Stream %d: Labels=%s, Entries=%d", i, stream.Labels, stream.EntryCount())
	}

	require.Len(t, pushReq.Streams, 3)

	// Create a map of streams by labels for easier verification
	streamsByLabels := make(map[string]logproto.Stream)
	for _, stream := range pushReq.Streams {
		require.Positive(t, stream.EntryCount())
		streamsByLabels[stream.Labels] = stream.FlatView()
	}

	// Check for each expected severity level in the streams
	infoStreamFound := false
	errorStreamFound := false
	debugStreamFound := false

	for lbs, stream := range streamsByLabels {
		t.Logf("Checking stream with labels: %s", lbs)

		if strings.Contains(lbs, "severity_text=\"INFO\"") {
			infoStreamFound = true
			require.Equal(t, "This is an info message", stream.Entries[0].Line)
		}
		if strings.Contains(lbs, "severity_text=\"ERROR\"") {
			errorStreamFound = true
			require.Equal(t, "This is an error message", stream.Entries[0].Line)
		}
		if strings.Contains(lbs, "severity_text=\"DEBUG\"") {
			debugStreamFound = true
			require.Equal(t, "This is a debug message", stream.Entries[0].Line)
		}
	}

	// Verify all expected streams were found
	require.True(t, infoStreamFound, "Stream with INFO severity_text not found")
	require.True(t, errorStreamFound, "Stream with ERROR severity_text not found")
	require.True(t, debugStreamFound, "Stream with DEBUG severity_text not found")
}

func simpleOTLPLogs() plog.Logs {
	ld := plog.NewLogs()
	rl := ld.ResourceLogs().AppendEmpty()
	rl.Resource().Attributes().PutStr("service.name", "test-service")
	sl := rl.ScopeLogs().AppendEmpty()
	logRecord := sl.LogRecords().AppendEmpty()
	logRecord.Body().SetStr("test log message")
	logRecord.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
	return ld
}

// largeOTLPLogs creates an OTLP log record which is larger than 1MB
// and will compress to less than 1MB (~3kb depending on the compression algorithm).
func largeOTLPLogs() plog.Logs {
	ld := plog.NewLogs()
	rl := ld.ResourceLogs().AppendEmpty()
	rl.Resource().Attributes().PutStr("service.name", "test-service")
	sl := rl.ScopeLogs().AppendEmpty()
	for i := 0; i < 1024; i++ {
		logRecord := sl.LogRecords().AppendEmpty()
		logRecord.Body().SetStr(strings.Repeat(" ", 1024))
	}
	return ld
}

func createJSON(logs plog.Logs) ([]byte, error) {
	req := plogotlp.NewExportRequestFromLogs(logs)
	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return jsonBytes, nil
}

func createGzipCompressedProtobuf(logs plog.Logs) ([]byte, error) {
	req := plogotlp.NewExportRequestFromLogs(logs)
	protoBytes, err := req.MarshalProto()
	if err != nil {
		return nil, err
	}
	return compressWithGzip(protoBytes)
}

func createGzipCompressedJSON(logs plog.Logs) ([]byte, error) {
	req := plogotlp.NewExportRequestFromLogs(logs)
	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return compressWithGzip(jsonBytes)
}

func compressWithGzip(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func createZstdCompressedProtobuf(logs plog.Logs) ([]byte, error) {
	req := plogotlp.NewExportRequestFromLogs(logs)
	protoBytes, err := req.MarshalProto()
	if err != nil {
		return nil, err
	}
	return compressWithZstd(protoBytes)
}

func createZstdCompressedJSON(logs plog.Logs) ([]byte, error) {
	req := plogotlp.NewExportRequestFromLogs(logs)
	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return compressWithZstd(jsonBytes)
}

func compressWithZstd(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer, err := zstd.NewWriter(&buf)
	if err != nil {
		return nil, err
	}
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func createLz4CompressedProtobuf(logs plog.Logs) ([]byte, error) {
	req := plogotlp.NewExportRequestFromLogs(logs)
	protoBytes, err := req.MarshalProto()
	if err != nil {
		return nil, err
	}
	return compressWithLz4(protoBytes)
}

func createLz4CompressedJSON(logs plog.Logs) ([]byte, error) {
	req := plogotlp.NewExportRequestFromLogs(logs)
	jsonBytes, err := req.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return compressWithLz4(jsonBytes)
}

func compressWithLz4(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer := lz4.NewWriter(&buf)
	_, err := writer.Write(data)
	if err != nil {
		return nil, err
	}
	err = writer.Close()
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func createOTLPLogWithNestedAttributes() plog.Logs {
	ld := plog.NewLogs()
	rl := ld.ResourceLogs().AppendEmpty()
	rl.Resource().Attributes().PutStr("service.name", "test-service")

	nestedMap := rl.Resource().Attributes().PutEmptyMap("nested")
	nestedMap.PutStr("key1", "value1")
	nestedMap.PutInt("key2", 42)

	sl := rl.ScopeLogs().AppendEmpty()
	logRecord := sl.LogRecords().AppendEmpty()
	logRecord.Body().SetStr("test log with nested attributes")
	logRecord.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
	return ld
}

func TestContentEncodingAndLength(t *testing.T) {
	testCases := []struct {
		name                 string
		contentType          string
		contentEncoding      string
		generateBody         func() ([]byte, error)
		expectedError        bool
		expectedErrorMessage string
		expectedLogs         plog.Logs
		maxRecvMsgSize       int
		maxDecompressedSize  int64
	}{
		{
			name:            "identity_valid_json",
			contentType:     "application/json",
			contentEncoding: "",
			generateBody: func() ([]byte, error) {
				return createJSON(simpleOTLPLogs())
			},
			expectedError:  false,
			expectedLogs:   simpleOTLPLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "identity_large_json",
			contentType:     "application/json",
			contentEncoding: "",
			generateBody: func() ([]byte, error) {
				return createJSON(largeOTLPLogs())
			},
			expectedError:        true,
			expectedErrorMessage: "message size too large than max",
			expectedLogs:         simpleOTLPLogs(),
			maxRecvMsgSize:       1 << 20, // 1 MB
		},
		{
			name:            "gzip_valid_protobuf",
			contentType:     "application/x-protobuf",
			contentEncoding: "gzip",
			generateBody: func() ([]byte, error) {
				return createGzipCompressedProtobuf(simpleOTLPLogs())
			},
			expectedError:  false,
			expectedLogs:   simpleOTLPLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "gzip_valid_json",
			contentType:     "application/json",
			contentEncoding: "gzip",
			generateBody: func() ([]byte, error) {
				return createGzipCompressedJSON(simpleOTLPLogs())
			},
			expectedError:  false,
			expectedLogs:   simpleOTLPLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "gzip_invalid_data",
			contentType:     "application/x-protobuf",
			contentEncoding: "gzip",
			generateBody: func() ([]byte, error) {
				return []byte("invalid gzip data"), nil
			},
			expectedError:  true,
			expectedLogs:   plog.NewLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "gzip_nested_attributes",
			contentType:     "application/x-protobuf",
			contentEncoding: "gzip",
			generateBody: func() ([]byte, error) {
				return createGzipCompressedProtobuf(createOTLPLogWithNestedAttributes())
			},
			expectedError:  false,
			expectedLogs:   createOTLPLogWithNestedAttributes(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "gzip_large_protobuf",
			contentType:     "application/x-protobuf",
			contentEncoding: "gzip",
			generateBody: func() ([]byte, error) {
				return createGzipCompressedProtobuf(largeOTLPLogs())
			},
			expectedError:  false,
			expectedLogs:   largeOTLPLogs(),
			maxRecvMsgSize: 1 << 20, // 1 MB
		},
		{
			name:            "gzip_too_large_protobuf",
			contentType:     "application/x-protobuf",
			contentEncoding: "gzip",
			generateBody: func() ([]byte, error) {
				return createGzipCompressedProtobuf(largeOTLPLogs())
			},
			expectedError:        true,
			expectedErrorMessage: "message size too large than max (40961 vs 40960)",
			expectedLogs:         largeOTLPLogs(),
			maxRecvMsgSize:       1 << 12, // 4 KB
			maxDecompressedSize:  40960,   // Explicitly set to trigger error
		},
		{
			name:            "zstd_valid_protobuf",
			contentType:     "application/x-protobuf",
			contentEncoding: "zstd",
			generateBody: func() ([]byte, error) {
				return createZstdCompressedProtobuf(simpleOTLPLogs())
			},
			expectedError:  false,
			expectedLogs:   simpleOTLPLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "zstd_valid_json",
			contentType:     "application/json",
			contentEncoding: "zstd",
			generateBody: func() ([]byte, error) {
				return createZstdCompressedJSON(simpleOTLPLogs())
			},
			expectedError:  false,
			expectedLogs:   simpleOTLPLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "zstd_invalid_data",
			contentType:     "application/x-protobuf",
			contentEncoding: "zstd",
			generateBody: func() ([]byte, error) {
				return []byte("invalid zstd data"), nil
			},
			expectedError:  true,
			expectedLogs:   plog.NewLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "zstd_nested_attributes",
			contentType:     "application/x-protobuf",
			contentEncoding: "zstd",
			generateBody: func() ([]byte, error) {
				return createZstdCompressedProtobuf(createOTLPLogWithNestedAttributes())
			},
			expectedError:  false,
			expectedLogs:   createOTLPLogWithNestedAttributes(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "zstd_too_large_protobuf",
			contentType:     "application/x-protobuf",
			contentEncoding: "zstd",
			generateBody: func() ([]byte, error) {
				return createZstdCompressedProtobuf(largeOTLPLogs())
			},
			expectedError:        true,
			expectedErrorMessage: "message size too large than max (40961 vs 40960)",
			expectedLogs:         largeOTLPLogs(),
			maxRecvMsgSize:       1 << 12, // 4 KB
			maxDecompressedSize:  40960,   // Explicitly set to trigger error
		},
		{
			name:            "lz4_valid_protobuf",
			contentType:     "application/x-protobuf",
			contentEncoding: "lz4",
			generateBody: func() ([]byte, error) {
				return createLz4CompressedProtobuf(simpleOTLPLogs())
			},
			expectedError:  false,
			expectedLogs:   simpleOTLPLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "lz4_valid_json",
			contentType:     "application/json",
			contentEncoding: "lz4",
			generateBody: func() ([]byte, error) {
				return createLz4CompressedJSON(simpleOTLPLogs())
			},
			expectedError:  false,
			expectedLogs:   simpleOTLPLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "lz4_invalid_data",
			contentType:     "application/x-protobuf",
			contentEncoding: "lz4",
			generateBody: func() ([]byte, error) {
				return []byte("invalid lz4 data"), nil
			},
			expectedError:  true,
			expectedLogs:   plog.NewLogs(),
			maxRecvMsgSize: 100 << 20, // 100 MB
		},
		{
			name:            "lz4_too_large_protobuf",
			contentType:     "application/x-protobuf",
			contentEncoding: "lz4",
			generateBody: func() ([]byte, error) {
				return createLz4CompressedProtobuf(largeOTLPLogs())
			},
			expectedError:        true,
			expectedErrorMessage: "message size too large than max (81921 vs 81920)",
			expectedLogs:         largeOTLPLogs(),
			maxRecvMsgSize:       1 << 13, // 8 KB
			maxDecompressedSize:  81920,   // Explicitly set to trigger error
		},
		{
			name:            "unsupported_encoding",
			contentType:     "application/x-protobuf",
			contentEncoding: "br",
			generateBody: func() ([]byte, error) {
				return []byte("dummy brotly data"), nil
			},
			expectedError:        true,
			expectedErrorMessage: "unsupported content encoding br: only gzip, lz4 and zstd are supported",
			expectedLogs:         plog.NewLogs(),
			maxRecvMsgSize:       100 << 20, // 100 MB
		},
		{
			name:            "gzip_with_zero_maxDecompressedSize",
			contentType:     "application/x-protobuf",
			contentEncoding: "gzip",
			generateBody: func() ([]byte, error) {
				return createGzipCompressedProtobuf(simpleOTLPLogs())
			},
			expectedError:       false,
			expectedLogs:        simpleOTLPLogs(),
			maxRecvMsgSize:      100 << 20, // 100 MB
			maxDecompressedSize: 0,         // 0 means no limit (should still work for small payloads)
		},
		{
			name:            "gzip_large_with_zero_maxDecompressedSize",
			contentType:     "application/x-protobuf",
			contentEncoding: "gzip",
			generateBody: func() ([]byte, error) {
				return createGzipCompressedProtobuf(largeOTLPLogs())
			},
			expectedError:       false, // No limit when maxDecompressedSize is 0
			expectedLogs:        largeOTLPLogs(),
			maxRecvMsgSize:      1 << 20, // 1 MB
			maxDecompressedSize: 0,       // 0 means no limit
		},
		{
			name:            "zstd_with_zero_maxDecompressedSize",
			contentType:     "application/x-protobuf",
			contentEncoding: "zstd",
			generateBody: func() ([]byte, error) {
				return createZstdCompressedProtobuf(simpleOTLPLogs())
			},
			expectedError:       false,
			expectedLogs:        simpleOTLPLogs(),
			maxRecvMsgSize:      100 << 20, // 100 MB
			maxDecompressedSize: 0,         // 0 means no limit
		},
		{
			name:            "lz4_with_zero_maxDecompressedSize",
			contentType:     "application/x-protobuf",
			contentEncoding: "lz4",
			generateBody: func() ([]byte, error) {
				return createLz4CompressedProtobuf(simpleOTLPLogs())
			},
			expectedError:       false,
			expectedLogs:        simpleOTLPLogs(),
			maxRecvMsgSize:      100 << 20, // 100 MB
			maxDecompressedSize: 0,         // 0 means no limit
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := tc.generateBody()
			require.NoError(t, err)

			req := httptest.NewRequest("POST", "/v1/logs", bytes.NewReader(body))
			req.Header.Set("Content-Type", tc.contentType)
			req.Header.Set("Content-Encoding", tc.contentEncoding)

			stats := NewPushStats()
			maxDecompressedSize := tc.maxDecompressedSize
			// Only apply default if maxDecompressedSize is 0 and not explicitly testing zero behavior
			// For test cases with maxDecompressedSize explicitly set to 0, we want to test the actual behavior
			// For other cases, calculate as 10x maxRecvMsgSize (matching Validate() behavior) or use 100MB if maxRecvMsgSize is 0
			zeroMaxDecompressedSizeTests := map[string]bool{
				"gzip_with_zero_maxDecompressedSize":       true,
				"gzip_large_with_zero_maxDecompressedSize": true,
				"zstd_with_zero_maxDecompressedSize":       true,
				"lz4_with_zero_maxDecompressedSize":        true,
			}
			if maxDecompressedSize == 0 && !zeroMaxDecompressedSizeTests[tc.name] {
				if tc.maxRecvMsgSize > 0 {
					maxDecompressedSize = int64(tc.maxRecvMsgSize) * 50 // 50x default
				} else {
					maxDecompressedSize = 5000 << 20 // 5000 MB fallback default (50x 100MB)
				}
			}
			extractedLogs, err := extractLogs(req, tc.maxRecvMsgSize, maxDecompressedSize, stats)

			if tc.expectedError {
				require.Error(t, err)

				if tc.expectedErrorMessage != "" {
					require.Contains(t, err.Error(), tc.expectedErrorMessage)
				}
				return
			}

			require.NoError(t, err)
			require.NotNil(t, extractedLogs)

			require.Equal(t, tc.contentEncoding, stats.ContentEncoding)
			require.Equal(t, tc.contentType, stats.ContentType)
			require.Greater(t, stats.BodySize, int64(0))

			if tc.expectedLogs.ResourceLogs().Len() > 0 {
				require.Equal(t, tc.expectedLogs.ResourceLogs().Len(), extractedLogs.ResourceLogs().Len())

				if tc.expectedLogs.ResourceLogs().Len() > 0 {
					expectedRL := tc.expectedLogs.ResourceLogs().At(0)
					extractedRL := extractedLogs.ResourceLogs().At(0)
					expectedServiceName, _ := expectedRL.Resource().Attributes().Get("service.name")
					extractedServiceName, _ := extractedRL.Resource().Attributes().Get("service.name")
					require.Equal(t, expectedServiceName.AsString(), extractedServiceName.AsString())
					require.Equal(t, expectedRL.ScopeLogs().Len(), extractedRL.ScopeLogs().Len())

					if expectedRL.ScopeLogs().Len() > 0 {
						expectedSL := expectedRL.ScopeLogs().At(0)
						extractedSL := extractedRL.ScopeLogs().At(0)

						require.Equal(t, expectedSL.LogRecords().Len(), extractedSL.LogRecords().Len())
						if expectedSL.LogRecords().Len() > 0 && extractedSL.LogRecords().Len() > 0 {
							expectedLog := expectedSL.LogRecords().At(0)
							extractedLog := extractedSL.LogRecords().At(0)
							require.Equal(t, expectedLog.Body().AsString(), extractedLog.Body().AsString())
						}
					}
				}
			}
		})
	}
}

func otlpEncodedRequest(body []byte, contentEncoding string) *http.Request {
	req := httptest.NewRequest("POST", "/v1/logs", bytes.NewReader(body))
	req.Header.Set("Content-Type", pbContentType)
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
	}
	return req
}

// TestExtractLogsRepeatedCompressedRequests runs each encoding over a run of requests,
// then aborts one part way through the stream via the decompressed-size limit.
func TestExtractLogsRepeatedCompressedRequests(t *testing.T) {
	for _, enc := range []struct {
		encoding string
		encode   func(plog.Logs) ([]byte, error)
	}{
		{gzipContentEncoding, createGzipCompressedProtobuf},
		{zstdContentEncoding, createZstdCompressedProtobuf},
		{lz4ContentEncoding, createLz4CompressedProtobuf},
	} {
		t.Run("encoding="+enc.encoding, func(t *testing.T) {
			body, err := enc.encode(largeOTLPLogs())
			require.NoError(t, err)

			for range 5 {
				logs, err := extractLogs(otlpEncodedRequest(body, enc.encoding), 0, 0, NewPushStats())
				require.NoError(t, err)
				require.Equal(t, 1024, logs.LogRecordCount())
			}

			// And the failure path, where the reader is released mid-stream.
			_, err = extractLogs(otlpEncodedRequest(body, enc.encoding), 0, 1024, NewPushStats())
			require.ErrorIs(t, err, util.ErrMessageDecompressedSizeTooLarge)
		})
	}
}

// TestExtractLogsDecompressorDoesNotLeakGoroutines covers the abort paths, where the
// request body is only partly consumed. The zstd decoder decodes on its own goroutines;
// left unreleased there, they stay alive for the lifetime of the process.
func TestExtractLogsDecompressorDoesNotLeakGoroutines(t *testing.T) {
	for _, tc := range []struct {
		encoding string
		encode   func(plog.Logs) ([]byte, error)
	}{
		{gzipContentEncoding, createGzipCompressedProtobuf},
		{zstdContentEncoding, createZstdCompressedProtobuf},
		{lz4ContentEncoding, createLz4CompressedProtobuf},
	} {
		t.Run(tc.encoding, func(t *testing.T) {
			body, err := tc.encode(largeOTLPLogs())
			require.NoError(t, err)

			ignore := goleak.IgnoreCurrent()
			for range 50 {
				// Stop reading well before the end of the stream.
				_, err := extractLogs(otlpEncodedRequest(body, tc.encoding), 0, 1024, NewPushStats())
				require.Error(t, err)
			}
			goleak.VerifyNone(t, ignore)
		})
	}
}

func flatOTLPRequest(req *logproto.InternalPushRequest) logproto.PushRequest {
	flat := logproto.PushRequest{Format: req.Format}
	if req.Streams != nil {
		flat.Streams = make([]logproto.Stream, 0, len(req.Streams))
	}
	for _, stream := range req.Streams {
		flat.Streams = append(flat.Streams, stream.FlatView())
	}
	return flat
}
