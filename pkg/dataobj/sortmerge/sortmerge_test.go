package sortmerge_test

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/sortmerge"
	"github.com/grafana/loki/v3/pkg/logproto"
)

var testBuilderConfig = logsobj.BuilderBaseConfig{
	TargetPageSize:    2048,
	TargetObjectSize:  1 << 20, // 1 MiB
	TargetSectionSize: 8 << 10, // 8 KiB
}

const testTenant = "test"

type schemaOverrides []string

func (s schemaOverrides) SortSchemaLabels(_ string) []string { return s }

func (s schemaOverrides) DataObjShardLayout(_ string) streams.ShardLayout {
	return streams.DefaultShardLayout()
}

func (schemaOverrides) DataObjLabelEncoding(string) labelencoding.Encoding {
	return labelencoding.Plain
}

func (schemaOverrides) DataObjMessageEncoding(string) logs.MessageEncoding {
	return logs.MessageEncodingPlain
}

// buildSchemaObject builds a sorted in-memory object for the given per-label
// entries. Each object assigns its own stream IDs, so merging several objects
// exercises stream-ID remapping.
func buildSchemaObject(t *testing.T, sortSchema []string, byLabel map[string][]push.Entry) (*dataobj.Object, func()) {
	t.Helper()

	b, err := logsobj.NewBuilder(testTenant, testBuilderConfig, nil, logsobj.NewBuilderMetrics(), log.NewNopLogger(), schemaOverrides(sortSchema))
	require.NoError(t, err)

	for lbls, entries := range byLabel {
		require.NoError(t, b.Append(logproto.Stream{Labels: lbls, Entries: entries}, entries[0].Timestamp))
	}

	obj, closer, err := b.FlushAndSort(t.Context())
	require.NoError(t, err)
	return obj, func() { _ = closer.Close() }
}

// planGlobalStreams reads the streams sections of the given objects and assigns
// disjoint global stream IDs in stream-order-key order, returning the flattened
// logs sections plus the per-section remap. This mirrors the compactor executor:
// after remap, the merge compares [streamID ASC, timestamp DESC].
func planGlobalStreams(ctx context.Context, t *testing.T, objs []*dataobj.Object, sortSchema []string) ([]*dataobj.Section, []map[int64]int64) {
	t.Helper()

	type entry struct {
		sourceIdx      int
		sourceStreamID int64
		key            streams.SortKey
	}
	var all []entry
	perObjLogs := make([][]*dataobj.Section, len(objs))

	for sourceIdx, obj := range objs {
		for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
			return streams.CheckSection(s) && s.Tenant == testTenant
		}) {
			ss, err := streams.Open(ctx, sec)
			require.NoError(t, err)
			for res := range streams.IterSection(ctx, ss) {
				stream, err := res.Value()
				require.NoError(t, err)
				schemaKey, err := logsobj.ComputeSchemaKey(stream.Labels, sortSchema)
				require.NoError(t, err)
				key := streams.DefaultShardLayout().NewSortKey(stream.Labels, schemaKey)

				all = append(all, entry{sourceIdx: sourceIdx, sourceStreamID: stream.ID, key: key})
			}
		}
		for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
			return logs.CheckSection(s) && s.Tenant == testTenant
		}) {
			perObjLogs[sourceIdx] = append(perObjLogs[sourceIdx], sec)
		}
	}

	slices.SortFunc(all, func(a, b entry) int {
		if r := streams.CompareSortKey(a.key, b.key); r != 0 {
			return r
		}
		if r := cmp.Compare(a.sourceIdx, b.sourceIdx); r != 0 {
			return r
		}
		return cmp.Compare(a.sourceStreamID, b.sourceStreamID)
	})

	remapsByObj := make([]map[int64]int64, len(objs))
	for i := range remapsByObj {
		remapsByObj[i] = map[int64]int64{}
	}
	for i, e := range all {
		gid := int64(i + 1)
		remapsByObj[e.sourceIdx][e.sourceStreamID] = gid
	}

	var sections []*dataobj.Section
	var remaps []map[int64]int64
	for sourceIdx := range objs {
		for _, sec := range perObjLogs[sourceIdx] {
			sections = append(sections, sec)
			remaps = append(remaps, remapsByObj[sourceIdx])
		}
	}
	return sections, remaps
}

// TestIteratorWithStreamRemap_MergesAcrossObjects merges two schema-sorted
// objects with independent stream-ID spaces and overlapping labels, and verifies
// the output carries global stream IDs and is globally ordered by
// [streamID ASC, timestamp DESC].
func TestIteratorWithStreamRemap_MergesAcrossObjects(t *testing.T) {
	ctx := context.Background()
	sortSchema := []string{"label:app"}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	ent := func(base time.Time, n int) []push.Entry {
		out := make([]push.Entry, 0, n)
		for i := range n {
			out = append(out, push.Entry{Timestamp: base.Add(time.Duration(i) * time.Second).UTC(), Line: "x"})
		}
		return out
	}

	// Append labels out of sort order (b before a) so remapping must reorder.
	objA, closeA := buildSchemaObject(t, sortSchema, map[string][]push.Entry{
		`{app="b"}`: ent(t0, 2),
		`{app="a"}`: ent(t0, 2),
	})
	defer closeA()
	objB, closeB := buildSchemaObject(t, sortSchema, map[string][]push.Entry{
		`{app="a"}`: ent(t0.Add(time.Hour), 2),
		`{app="c"}`: ent(t0.Add(time.Hour), 2),
	})
	defer closeB()

	sections, remaps := planGlobalStreams(ctx, t, []*dataobj.Object{objA, objB}, sortSchema)

	runs := make([]sortmerge.Run, len(sections))
	for i, section := range sections {
		runs[i] = sortmerge.Run{{Section: section, Remap: remaps[i]}}
	}
	iter := sortmerge.MixedRunIterator(ctx, runs)

	var (
		count int
		prev  logs.Record
		first = true
	)
	for res := range iter {
		rec, err := res.Value()
		require.NoError(t, err)

		require.Greater(t, rec.StreamID, int64(0))

		if !first {
			require.LessOrEqual(t, recOrder(prev, rec), 0,
				"output must be globally sorted by [globalStreamID ASC, ts DESC]")
		}
		prev, first = rec, false
		count++
	}
	// objA (2 streams x 2) + objB (2 streams x 2) = 8 records; no dedup.
	require.Equal(t, 8, count)
}

func TestSchemaSortedIterator(t *testing.T) {
	ctx := t.Context()
	sortSchema := []string{"label:app"}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const entriesPerStream = 40

	byLabel := map[string][]push.Entry{}
	for _, app := range []string{"a", "b", "c", "d"} {
		entries := make([]push.Entry, 0, entriesPerStream)
		for i := range entriesPerStream {
			entries = append(entries, push.Entry{
				Timestamp: t0.Add(time.Duration(i) * time.Second),
				Line:      strings.Repeat("x", 200),
			})
		}
		byLabel[`{app="`+app+`"}`] = entries
	}
	obj, closeObj := buildSchemaObject(t, sortSchema, byLabel)
	defer closeObj()

	var (
		sections []*dataobj.Section
		ordering []streams.SortKey
		idByApp  = map[string]int64{}
	)
	for _, sec := range obj.Sections().Filter(streams.CheckSection) {
		streamsSection, err := streams.Open(ctx, sec)
		require.NoError(t, err)
		ordering = make([]streams.SortKey, streamsSection.NumRows()+1)
		for res := range streams.IterSection(ctx, streamsSection) {
			stream, err := res.Value()
			require.NoError(t, err)
			schemaKey, err := logsobj.ComputeSchemaKey(stream.Labels, sortSchema)
			require.NoError(t, err)
			ordering[stream.ID] = streams.DefaultShardLayout().NewSortKey(stream.Labels, schemaKey)
			idByApp[stream.Labels.Get("app")] = stream.ID
		}
	}
	for _, sec := range obj.Sections().Filter(logs.CheckSection) {
		sections = append(sections, sec)
	}
	require.Greater(t, len(sections), 1, "the streams must span several sections")

	collect := func(t *testing.T, keep []int64) []logs.Record {
		t.Helper()
		iter, err := sortmerge.SchemaSortedIterator(ctx, sections, ordering, keep)
		require.NoError(t, err)
		var recs []logs.Record
		for res := range iter {
			rec, err := res.Value()
			require.NoError(t, err)
			recs = append(recs, rec)
		}
		return recs
	}

	t.Run("returns only the records of the kept streams, in merge order, when the streams span several sections", func(t *testing.T) {
		recs := collect(t, []int64{idByApp["c"], idByApp["a"]})
		require.Len(t, recs, 2*entriesPerStream)
		for i, rec := range recs {
			require.Contains(t, []int64{idByApp["a"], idByApp["c"]}, rec.StreamID)
			if i > 0 {
				require.LessOrEqual(t, recOrder(recs[i-1], rec), 0)
			}
		}
	})

	t.Run("returns every record when every stream is kept", func(t *testing.T) {
		recs := collect(t, []int64{idByApp["a"], idByApp["b"], idByApp["c"], idByApp["d"]})
		require.Len(t, recs, 4*entriesPerStream)
	})

	t.Run("ignores kept stream IDs that no section holds", func(t *testing.T) {
		recs := collect(t, []int64{idByApp["b"], 9999})
		require.Len(t, recs, entriesPerStream)
		for _, rec := range recs {
			require.Equal(t, idByApp["b"], rec.StreamID)
		}
	})

	t.Run("returns an error when no stream ID is kept", func(t *testing.T) {
		for _, keep := range [][]int64{nil, {}} {
			_, err := sortmerge.SchemaSortedIterator(ctx, sections, ordering, keep)
			require.ErrorContains(t, err, "no stream IDs to keep")
		}
	})
}

// recOrder compares records by [streamID ASC, timestamp DESC].
func recOrder(a, b logs.Record) int {
	if r := cmp.Compare(a.StreamID, b.StreamID); r != 0 {
		return r
	}
	return cmp.Compare(b.Timestamp.UnixNano(), a.Timestamp.UnixNano())
}
