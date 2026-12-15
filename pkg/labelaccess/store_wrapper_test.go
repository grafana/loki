package labelaccess

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/schema"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/labelaccess/types"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	chunk_local "github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	storage_config "github.com/grafana/loki/v3/pkg/storage/config"
	loki_types "github.com/grafana/loki/v3/pkg/storage/types"
	loki_util "github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/validation"
)

var (
	start      = model.Time(0)
	tenantName = "david"

	// storage.NewClientMetrics registers Azure blob metrics on prometheus.DefaultRegisterer;
	// reuse one instance so parallel tests, -count>1, or multiple helpers do not panic.
	testStorageClientMetrics     storage.ClientMetrics
	testStorageClientMetricsOnce sync.Once
)

func testStorageClientMetricsSingleton() storage.ClientMetrics {
	testStorageClientMetricsOnce.Do(func() {
		testStorageClientMetrics = storage.NewClientMetrics()
	})
	return testStorageClientMetrics
}

func TestWrapperLabelValuesForMetricName(t *testing.T) {
	util_log.Logger = log.NewLogfmtLogger(log.NewSyncWriter(os.Stderr))
	ctx := context.Background()

	chunks := []chunk.Chunk{
		newChunk(logproto.Stream{
			Labels:  `{env="dev", classification="confidential"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 1), Line: "1"}},
		}),
		newChunk(logproto.Stream{
			Labels:  `{env="dev", classification="secret"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 2), Line: "3"}},
		}),
		newChunk(logproto.Stream{
			Labels:  `{env="prod", classification="secret"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 2), Line: "4"}},
		}),
		newChunk(logproto.Stream{
			Labels:  `{env="prod", classification="secret"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 3), Line: "4"}},
		}),
		newChunk(logproto.Stream{
			Labels:  `{env="prod", classification="notsecret"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 3), Line: "5"}},
		}),
		newChunk(logproto.Stream{
			Labels:  `{env="prod-confidential", classification="confidential"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 3), Line: "6"}},
		}),
	}
	m := getLocalStore(t)
	err := m.Put(ctx, chunks)
	require.NoError(t, err)
	w := WrapStore(m)

	for _, tc := range []struct {
		name          string
		labelPolicies []*types.LabelPolicy
		labelValues   map[string][]string
		extraMatchers []*labels.Matcher
	}{
		{
			name: "dev-only",
			labelPolicies: []*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						eq("env", "dev"),
					},
				},
			},
			labelValues: map[string][]string{
				"env":            {"dev"},
				"classification": {"secret", "confidential"},
			},
		},
		{
			name: "not-confidential-not-secret",
			labelPolicies: []*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						neq("classification", "confidential"),
						neq("classification", "secret"),
					},
				},
			},
			labelValues: map[string][]string{
				"env":            {"prod"},
				"classification": {"notsecret"},
			},
		},
		{
			name: "use all matchers",
			labelPolicies: []*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						re("env", ".*"),
					},
				},
			},
			labelValues: map[string][]string{
				"env": {"dev"},
			},
			extraMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "env", "dev"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matchers := LabelPolicySet{}
			matchers[tenantName] = tc.labelPolicies

			ctx = InjectLabelMatchersContext(ctx, matchers)
			ctx = user.InjectOrgID(ctx, tenantName)

			from, through := loki_util.RoundToMilliseconds(time.Unix(0, 0), time.Unix(10, 0))

			for labelName, expLabelValues := range tc.labelValues {
				actualLabelValues, err := w.LabelValuesForMetricName(ctx, tenantName, from, through, "logs", labelName, tc.extraMatchers...)
				require.NoError(t, err)
				require.ElementsMatch(t, expLabelValues, actualLabelValues)
			}
		})
	}
}

func TestWrapperLabelNamesForMetricName(t *testing.T) {
	ctx := context.Background()

	// Each of zone, team and secret_project only exists on streams some of
	// the policies below don't allow.
	chunks := []chunk.Chunk{
		newChunk(logproto.Stream{
			Labels:  `{env="dev", app="api"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 1), Line: "1"}},
		}),
		newChunk(logproto.Stream{
			Labels:  `{env="dev", app="web", team="frontend"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 2), Line: "2"}},
		}),
		newChunk(logproto.Stream{
			Labels:  `{env="prod", app="api", zone="eu"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 2), Line: "3"}},
		}),
		newChunk(logproto.Stream{
			Labels:  `{env="restricted", secret_project="x"}`,
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 3), Line: "4"}},
		}),
	}
	m := getLocalStore(t)
	require.NoError(t, m.Put(ctx, chunks))
	w := WrapStore(m)

	allNames := []string{"env", "app", "team", "zone", "secret_project"}

	for _, tc := range []struct {
		name          string
		noHeader      bool
		policySet     LabelPolicySet
		extraMatchers []*labels.Matcher
		expected      []string
	}{
		{
			name: "single policy",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{eq("env", "dev")}},
			}},
			expected: []string{"env", "app", "team"},
		},
		{
			name: "negative policy",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{
					neq("env", "restricted"),
					nre("app", "web"),
				}},
			}},
			expected: []string{"env", "app", "zone"},
		},
		{
			name: "multiple policies are ORed",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{eq("env", "prod")}},
				{Selector: []*types.LabelMatcher{eq("team", "frontend")}},
			}},
			expected: []string{"env", "app", "zone", "team"},
		},
		{
			name: "request matchers are ANDed with the policy",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{eq("env", "dev")}},
			}},
			extraMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "api"),
			},
			expected: []string{"env", "app"},
		},
		{
			name: "no policy for tenant",
			policySet: LabelPolicySet{"other-tenant": {
				{Selector: []*types.LabelMatcher{eq("env", "dev")}},
			}},
			expected: allNames,
		},
		{
			name:     "no label policy header",
			noHeader: true,
			expected: allNames,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := user.InjectOrgID(context.Background(), tenantName)
			if !tc.noHeader {
				ctx = InjectLabelMatchersContext(ctx, tc.policySet)
			}

			from, through := loki_util.RoundToMilliseconds(time.Unix(0, 0), time.Unix(10, 0))
			names, err := w.LabelNamesForMetricName(ctx, tenantName, from, through, "logs", tc.extraMatchers...)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.expected, names)
		})
	}
}

// recordingStore records the matchers of each label values and label names
// call it receives.
type recordingStore struct {
	storage.Store
	calls [][]string
}

func (s *recordingStore) LabelValuesForMetricName(_ context.Context, _ string, _, _ model.Time, _ string, _ string, matchers ...*labels.Matcher) ([]string, error) {
	s.record(matchers)
	return []string{"value"}, nil
}

func (s *recordingStore) LabelNamesForMetricName(_ context.Context, _ string, _, _ model.Time, _ string, matchers ...*labels.Matcher) ([]string, error) {
	s.record(matchers)
	return []string{"name"}, nil
}

func (s *recordingStore) record(matchers []*labels.Matcher) {
	call := make([]string, len(matchers))
	for i, m := range matchers {
		call[i] = m.String()
	}
	s.calls = append(s.calls, call)
}

func TestWrapperExcludesInternalStreams(t *testing.T) {
	const (
		excludeAggregated = `__aggregated_metric__=""`
		excludePattern    = `__pattern__=""`
	)

	for _, tc := range []struct {
		name          string
		noHeader      bool
		policySet     LabelPolicySet
		extraMatchers []*labels.Matcher
		expected      [][]string
	}{
		{
			name:          "no label policy header",
			noHeader:      true,
			extraMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "api")},
			expected:      [][]string{{`app="api"`}},
		},
		{
			name:          "no label policy header, request selects aggregated metrics",
			noHeader:      true,
			extraMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "__aggregated_metric__", "svc")},
			expected:      [][]string{{`__aggregated_metric__="svc"`}},
		},
		{
			name:          "no label policy header, request selects patterns",
			noHeader:      true,
			extraMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "__pattern__", "svc")},
			expected:      [][]string{{`__pattern__="svc"`}},
		},
		{
			name: "no policy for tenant",
			policySet: LabelPolicySet{"other-tenant": {
				{Selector: []*types.LabelMatcher{eq("env", "dev")}},
			}},
			extraMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "api")},
			expected:      [][]string{{`app="api"`}},
		},
		{
			name: "one policy",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{neq("env", "prod")}},
			}},
			expected: [][]string{
				{`env!="prod"`, excludeAggregated, excludePattern},
			},
		},
		{
			name: "one policy and request matchers",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{neq("env", "prod"), eq("team", "a")}},
			}},
			extraMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "api")},
			expected: [][]string{
				{`env!="prod"`, `team="a"`, `app="api"`, excludeAggregated, excludePattern},
			},
		},
		{
			name: "two policies",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{neq("env", "prod")}},
				{Selector: []*types.LabelMatcher{eq("team", "a")}},
			}},
			extraMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "api")},
			expected: [][]string{
				{`env!="prod"`, `app="api"`, excludeAggregated, excludePattern},
				{`team="a"`, `app="api"`, excludeAggregated, excludePattern},
			},
		},
		{
			name: "request already excludes aggregated metrics",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{neq("env", "prod")}},
			}},
			extraMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "__aggregated_metric__", "")},
			expected: [][]string{
				{`env!="prod"`, excludeAggregated, excludePattern},
			},
		},
		{
			name: "request selects aggregated metrics",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{neq("env", "prod")}},
			}},
			extraMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "__aggregated_metric__", "svc")},
			expected: [][]string{
				{`env!="prod"`, `__aggregated_metric__="svc"`, excludeAggregated, excludePattern},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := user.InjectOrgID(context.Background(), tenantName)
			if !tc.noHeader {
				ctx = InjectLabelMatchersContext(ctx, tc.policySet)
			}
			from, through := loki_util.RoundToMilliseconds(time.Unix(0, 0), time.Unix(10, 0))

			t.Run("label values", func(t *testing.T) {
				rs := &recordingStore{}
				_, err := WrapStore(rs).LabelValuesForMetricName(ctx, tenantName, from, through, "logs", "env", tc.extraMatchers...)
				require.NoError(t, err)
				require.Equal(t, tc.expected, rs.calls)
			})

			t.Run("label names", func(t *testing.T) {
				rs := &recordingStore{}
				_, err := WrapStore(rs).LabelNamesForMetricName(ctx, tenantName, from, through, "logs", tc.extraMatchers...)
				require.NoError(t, err)
				require.Equal(t, tc.expected, rs.calls)
			})
		})
	}
}

// TestWrapperInternalLabelValues covers requesting the values of an internal
// stream label itself, as opposed to filtering by one.
func TestWrapperInternalLabelValues(t *testing.T) {
	for _, tc := range []struct {
		name      string
		noHeader  bool
		policySet LabelPolicySet
		expected  [][]string
	}{
		{
			name:     "no label policy header",
			noHeader: true,
			expected: [][]string{{}},
		},
		{
			name: "no policy for tenant",
			policySet: LabelPolicySet{"other-tenant": {
				{Selector: []*types.LabelMatcher{neq("env", "prod")}},
			}},
			expected: [][]string{{}},
		},
		{
			name: "one policy",
			policySet: LabelPolicySet{tenantName: {
				{Selector: []*types.LabelMatcher{neq("env", "prod")}},
			}},
			expected: [][]string{
				{`env!="prod"`, `__aggregated_metric__=""`, `__pattern__=""`},
			},
		},
	} {
		for _, labelName := range []string{constants.AggregatedMetricLabel, constants.PatternLabel} {
			t.Run(tc.name+" "+labelName, func(t *testing.T) {
				ctx := user.InjectOrgID(context.Background(), tenantName)
				if !tc.noHeader {
					ctx = InjectLabelMatchersContext(ctx, tc.policySet)
				}
				from, through := loki_util.RoundToMilliseconds(time.Unix(0, 0), time.Unix(10, 0))

				rs := &recordingStore{}
				_, err := WrapStore(rs).LabelValuesForMetricName(ctx, tenantName, from, through, "logs", labelName)
				require.NoError(t, err)
				require.Equal(t, tc.expected, rs.calls)
			})
		}
	}
}

func eq(name, value string) *types.LabelMatcher {
	return &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_EQ, Name: name, Value: value}
}

func neq(name, value string) *types.LabelMatcher {
	return &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_NEQ, Name: name, Value: value}
}

func re(name, value string) *types.LabelMatcher {
	return &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_RE, Name: name, Value: value}
}

func nre(name, value string) *types.LabelMatcher {
	return &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_NRE, Name: name, Value: value}
}

// helper methods from loki/pkg/storage
func getLocalStore(t *testing.T) storage.Store {
	limits, err := validation.NewOverrides(validation.Limits{
		MaxQueryLength: model.Duration(6000 * time.Hour),
	}, nil)
	if err != nil {
		panic(err)
	}

	storeConfig := storage.Config{
		FSConfig:          chunk_local.FSConfig{Directory: t.TempDir()},
		MaxChunkBatchSize: 10,
		TSDBShipperConfig: indexshipper.Config{
			ActiveIndexDirectory: t.TempDir(),
			CacheLocation:        t.TempDir(),
			Mode:                 indexshipper.ModeReadWrite,
			IngesterName:         "test-ingester",
			ResyncInterval:       5 * time.Minute,
			CacheTTL:             24 * time.Hour,
			IndexReaderMode:      indexshipper.DefaultIndexReaderMode,
		},
	}

	schemaConfig := storage_config.SchemaConfig{
		Configs: []storage_config.PeriodConfig{
			{
				From:       storage_config.DayTime{Time: start},
				IndexType:  loki_types.IndexTypeTSDB,
				ObjectType: loki_types.StorageTypeFileSystem,
				Schema:     "v13",
				IndexTables: storage_config.IndexPeriodicTableConfig{
					PeriodicTableConfig: storage_config.PeriodicTableConfig{
						Prefix: "index_",
						Period: storage_config.ObjectStorageIndexRequiredPeriod,
					}},
			},
		},
	}

	clientMetrics := testStorageClientMetricsSingleton()
	store, err := storage.NewStore(
		storeConfig,
		storage_config.ChunkStoreConfig{},
		schemaConfig, limits, clientMetrics, nil, util_log.Logger, "namespace")
	if err != nil {
		panic(err)
	}

	return store
}

func newChunk(stream logproto.Stream) chunk.Chunk {
	lbs, err := syntax.ParseLabels(stream.Labels)
	if err != nil {
		panic(err)
	}
	if schema.NewMetadataFromLabels(lbs).Name == "" {
		builder := labels.NewBuilder(lbs)
		schema.Metadata{Name: "logs"}.SetToLabels(builder)
		lbs = builder.Labels()
	}
	from, through := loki_util.RoundToMilliseconds(stream.Entries[0].Timestamp, stream.Entries[len(stream.Entries)-1].Timestamp)
	chk := chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.GZIP, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, 256*1024, 0)
	for _, e := range stream.Entries {
		_, _ = chk.Append(&e)
	}
	chk.Close()
	c := chunk.NewChunk(tenantName, client.Fingerprint(lbs), lbs, chunkenc.NewFacade(chk, 0, 0), from, through, 0)
	// force the checksum creation
	if err := c.Encode(); err != nil {
		panic(err)
	}
	return c
}
