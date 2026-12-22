package logsobj

import (
	"cmp"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// TestBuilder_EndToEnd is a sanity check for the full builder pipeline:
// Append -> Flush (object sorted per section), and Append -> FlushAndSort
// (object sorted object-wide) on a second builder with the same dataset.
//
// The dataset is randomly generated with a fixed seed to broadly exercise:
// - intermediate log sections are individually ordered.
// - sort merge of the intermediate log sections and object-wide ordering.
// - stream ID mapping to ensure they are consistent with the sort key order.
func TestBuilder_EndToEnd(t *testing.T) {
	const tenant = "t1"
	apps := []string{"zoo", "alpha", "middle"}
	instances := []string{"b", "a"}
	schemaLabels := []string{"label:app"}

	// Local config: bigger sections so each holds many records with real
	// internal disorder.
	baseCfg := BuilderBaseConfig{
		TargetPageSize:    2048,
		TargetObjectSize:  1 << 20,
		TargetSectionSize: 64 << 10, // 64 KiB
	}

	overrides := tenantOverrides{tenant: schemaLabels}

	appendDataset := func(t *testing.T, b *Builder) {
		t.Helper()

		rng := rand.New(rand.NewSource(42))
		refTime := time.Date(2025, time.September, 17, 12, 0, 0, 0, time.UTC)

		// 1000 entries with ~1 KiB lines and 64 KiB sections give ~15 sections.
		const numEntries = 1000

		for i := range numEntries {
			app := apps[rng.Intn(len(apps))]
			instance := instances[rng.Intn(len(instances))]
			// [-64s, +63s] window around refTime; narrow enough to guarantee timestamp ties.
			ts := refTime.Add(time.Duration(rng.Intn(128)-64) * time.Second)

			md := push.LabelsAdapter{
				{Name: "trace_id", Value: fmt.Sprintf("trace-%04d", i)},
			}
			if rng.Intn(4) == 0 {
				md = append(md, push.LabelAdapter{Name: "span_id", Value: fmt.Sprintf("span-%04d", i)})
			}

			require.NoError(t, b.Append(logproto.Stream{
				Labels: fmt.Sprintf(`{app=%q,instance=%q}`, app, instance),
				Entries: []push.Entry{{
					Timestamp:          ts,
					Line:               builderE2ELine(tenant, app, instance, i),
					StructuredMetadata: md,
				}},
			}, ts))
		}
	}

	b, err := NewBuilder(tenant, baseCfg, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
	require.NoError(t, err)
	appendDataset(t, b)

	obj1, closer, err := b.flushWithoutLayout()
	require.NoError(t, err)
	defer closer.Close()

	require.Equal(t, 1, countTenantSections(obj1, tenant, streams.CheckSection))
	require.Greater(t, countTenantSections(obj1, tenant, logs.CheckSection), 1)
	for _, sec := range obj1.Sections().Filter(logs.CheckSection) {
		assertBuilderE2EOrdered(t, resolveTenantLogsSection(t, obj1, tenant, sec), schemaLabels)
	}
	intermediate := resolveTenantLogs(t, obj1, tenant)

	sortBuilder, err := NewBuilder(tenant, baseCfg, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
	require.NoError(t, err)
	appendDataset(t, sortBuilder)
	obj2, closer2, err := sortBuilder.FlushAndSort(t.Context())
	require.NoError(t, err)
	defer closer2.Close()

	require.Equal(t, []string{tenant}, obj2.Tenants())
	require.Equal(t, 1, countTenantSections(obj2, tenant, streams.CheckSection))
	require.Greater(t, countTenantSections(obj2, tenant, logs.CheckSection), 1)
	assertBuilderE2ESchemaLabels(t, obj2, tenant, schemaLabels)

	got := resolveTenantLogs(t, obj2, tenant)
	assertBuilderE2ESameContent(t, intermediate, got)
	assertBuilderE2EOrdered(t, got, schemaLabels)
	assertStreamStartRows(t, obj2, tenant)
}

type builderE2EResolvedRecord struct {
	streamID int64
	labels   labels.Labels
	ts       int64
	line     string
	metadata string
}

func builderE2ELine(tenant, app, instance string, i int) string {
	switch {
	case i%7 == 0:
		return ""
	case i%5 == 0:
		return "short"
	default:
		prefix := fmt.Sprintf("%s/%s/%s/%02d/", tenant, app, instance, i)
		return prefix + strings.Repeat("x", 1024-len(prefix))
	}
}

func resolveTenantLogs(t *testing.T, obj *dataobj.Object, tenant string) []builderE2EResolvedRecord {
	t.Helper()
	streamLabels := tenantStreamLabels(t, obj, tenant)

	var records []builderE2EResolvedRecord
	for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
		return logs.CheckSection(s) && s.Tenant == tenant
	}) {
		records = append(records, resolveLogsSection(t, streamLabels, sec)...)
	}
	return records
}

func resolveTenantLogsSection(t *testing.T, obj *dataobj.Object, tenant string, sec *dataobj.Section) []builderE2EResolvedRecord {
	t.Helper()
	return resolveLogsSection(t, tenantStreamLabels(t, obj, tenant), sec)
}

func tenantStreamLabels(t *testing.T, obj *dataobj.Object, tenant string) map[int64]labels.Labels {
	t.Helper()
	streamLabels := make(map[int64]labels.Labels)
	for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
		return streams.CheckSection(s) && s.Tenant == tenant
	}) {
		streamSection, err := streams.Open(t.Context(), sec)
		require.NoError(t, err)
		for res := range streams.IterSection(t.Context(), streamSection) {
			stream, err := res.Value()
			require.NoError(t, err)
			streamLabels[stream.ID] = stream.Labels
		}
	}
	return streamLabels
}

func resolveLogsSection(t *testing.T, streamLabels map[int64]labels.Labels, sec *dataobj.Section) []builderE2EResolvedRecord {
	t.Helper()
	var records []builderE2EResolvedRecord
	for res := range iterLogsSection(t, sec) {
		record, err := res.Value()
		require.NoError(t, err)

		ls, ok := streamLabels[record.StreamID]
		require.Truef(t, ok, "record references unknown stream ID %d", record.StreamID)
		records = append(records, builderE2EResolvedRecord{
			streamID: record.StreamID,
			labels:   ls,
			ts:       record.Timestamp.UnixNano(),
			line:     string(record.Line),
			metadata: record.Metadata.String(),
		})
	}
	return records
}

func assertBuilderE2ESameContent(t *testing.T, want, got []builderE2EResolvedRecord) {
	t.Helper()
	require.Equal(t, contentCounts(want), contentCounts(got))
}

func contentCounts(records []builderE2EResolvedRecord) map[string]int {
	counts := make(map[string]int, len(records))
	for _, record := range records {
		key := fmt.Sprintf("%s\x00%d\x00%s\x00%s", record.labels.String(), record.ts, record.line, record.metadata)
		counts[key]++
	}
	return counts
}

func assertBuilderE2EOrdered(t *testing.T, records []builderE2EResolvedRecord, schemaLabels []string) {
	t.Helper()
	for i := 1; i < len(records); i++ {
		require.LessOrEqualf(t, compareRecords(t, records[i-1], records[i], schemaLabels), 0,
			"records out of order at index %d: %+v then %+v", i, records[i-1], records[i])
	}
}

func compareRecords(t *testing.T, a, b builderE2EResolvedRecord, schemaLabels []string) int {
	t.Helper()

	aSchemaKey, err := ComputeSchemaKey(a.labels, schemaLabels)
	require.NoError(t, err)
	bSchemaKey, err := ComputeSchemaKey(b.labels, schemaLabels)
	require.NoError(t, err)

	aKey := streams.DefaultShardLayout().NewSortKey(a.labels, aSchemaKey)
	bKey := streams.DefaultShardLayout().NewSortKey(b.labels, bSchemaKey)

	if res := streams.CompareSortKey(aKey, bKey); res != 0 {
		return res
	}
	if res := cmp.Compare(a.streamID, b.streamID); res != 0 {
		return res
	}
	return cmp.Compare(b.ts, a.ts)
}

func countTenantSections(obj *dataobj.Object, tenant string, check func(*dataobj.Section) bool) int {
	count := 0
	for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
		return check(s) && s.Tenant == tenant
	}) {
		if sec != nil {
			count++
		}
	}
	return count
}

func assertBuilderE2ESchemaLabels(t *testing.T, obj *dataobj.Object, tenant string, want []string) {
	t.Helper()
	for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
		return streams.CheckSection(s) && s.Tenant == tenant
	}) {
		streamsSection, err := streams.Open(t.Context(), sec)
		require.NoError(t, err)
		got, ok, err := streamsSection.Layout()
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, streams.NewLayout(streams.DefaultShardLayout(), want), got)
	}
}

// assertStreamStartRows checks the start row column and the rows column of
// every stream against the logs sections of tenant.
func assertStreamStartRows(t *testing.T, obj *dataobj.Object, tenant string) {
	t.Helper()

	type span struct{ first, count int64 }
	want := make(map[int64]*span)
	for i, record := range resolveTenantLogs(t, obj, tenant) {
		if want[record.streamID] == nil {
			want[record.streamID] = &span{first: int64(i)}
		}
		want[record.streamID].count++
	}

	var found int
	for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
		return streams.CheckSection(s) && s.Tenant == tenant
	}) {
		streamsSection, err := streams.Open(t.Context(), sec)
		require.NoError(t, err)
		require.True(t, streamsSection.HasColumn(streams.ColumnTypeStartRow), "the streams section must have the start row column")

		for res := range streams.IterSection(t.Context(), streamsSection) {
			stream, err := res.Value()
			require.NoError(t, err)
			got, ok := want[stream.ID]
			require.Truef(t, ok, "stream %d has no rows in the logs sections", stream.ID)
			require.Equalf(t, got.first, stream.StartRow, "start row of stream %d", stream.ID)
			require.Equalf(t, got.count, int64(stream.Rows), "rows of stream %d", stream.ID)
			found++
		}
	}
	require.Equal(t, len(want), found, "every stream with rows must be in the streams section")
}
