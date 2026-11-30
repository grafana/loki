package postings

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
)

func TestCheckShardBucketSpans(t *testing.T) {
	t.Run("accepts a section that has a span for every label row", func(t *testing.T) {
		section := openLabelSection(t, true)

		require.NoError(t, CheckShardBucketSpans(section))
	})

	t.Run("accepts a section that has no label row", func(t *testing.T) {
		section := openLabelSection(t, false)

		require.NoError(t, CheckShardBucketSpans(section))
	})

	t.Run("rejects a section that lacks the columns of the spans", func(t *testing.T) {
		section := withoutColumns(openLabelSection(t, true), ColumnTypeMinShardBucket, ColumnTypeMaxShardBucket)

		require.ErrorContains(t, CheckShardBucketSpans(section), "postings section has no min_shard_bucket column")
	})

	t.Run("rejects a section that lacks the column of the maximum bucket", func(t *testing.T) {
		section := withoutColumns(openLabelSection(t, true), ColumnTypeMaxShardBucket)

		require.ErrorContains(t, CheckShardBucketSpans(section), "postings section has no max_shard_bucket column")
	})
}

// openLabelSection returns a postings section with one label row, or with one bloom row and no label
// row when withLabelRow is false.
func openLabelSection(t *testing.T, withLabelRow bool) *Section {
	t.Helper()

	b := NewBuilder(nil, 0, 0, 1<<20)
	ts := time.Unix(0, 0).UTC()
	if withLabelRow {
		b.ObserveLabelPosting(LabelObservation{
			ObjectPath: "/obj", SectionIndex: 0, ColumnName: "env", LabelValue: "prod",
			StreamID: 1, Time: At(ts), UncompressedSize: 100, ShardBucket: 3,
		})
	} else {
		b.PrepareBloomColumn("/obj", 0, "trace_id", 1000, 0)
		require.NoError(t, b.ObserveBloomPosting(BloomObservation{
			ObjectPath: "/obj", SectionIndex: 0, ColumnName: "trace_id",
			StreamID: 2, Timestamp: ts, UncompressedSize: 200,
		}))
	}

	objBuilder := dataobj.NewBuilder(nil)
	require.NoError(t, objBuilder.Append(b))
	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	for _, s := range obj.Sections() {
		if !CheckSection(s) {
			continue
		}
		section, err := Open(t.Context(), s)
		require.NoError(t, err)
		return section
	}
	t.Fatal("no postings section in the object")
	return nil
}

// withoutColumns returns a copy of the section that lacks the columns of the given types, as an index
// object that an old writer made.
func withoutColumns(section *Section, types ...ColumnType) *Section {
	legacy := &Section{inner: section.inner}
	for _, column := range section.columns {
		drop := false
		for _, t := range types {
			drop = drop || column.Type == t
		}
		if !drop {
			legacy.columns = append(legacy.columns, column)
		}
	}
	return legacy
}
