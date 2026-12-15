package executor

import (
	"context"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// filterSourceLayout is the layout of the stats sections that the filter
// tests build, with the sort schema of filterStatRow.
var filterSourceLayout = streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service_name"})

// buildFilterSourceIndex uploads an index with one postings row and one stats
// row per log object, for each tenant. A small postingsSectionSize splits the
// postings into several sections.
func buildFilterSourceIndex(t *testing.T, bucket objstore.Bucket, path string, postingsSectionSize int, objectsByTenant map[string][]string) {
	t.Helper()
	buildFilterSourceIndexWithOptions(t, bucket, path, postingsSectionSize, objectsByTenant, nil)
}

// buildFilterSourceIndexWithOptions is buildFilterSourceIndex with options for
// the object builder.
func buildFilterSourceIndexWithOptions(t *testing.T, bucket objstore.Bucket, path string, postingsSectionSize int, objectsByTenant map[string][]string, opts []dataobj.BuilderOption) {
	t.Helper()
	objBuilder := dataobj.NewBuilder(nil, opts...)
	for tenant, objects := range objectsByTenant {
		appendFilterPostings(t, objBuilder, tenant, postingsSectionSize, objects, false)
		var rows []stats.Stat
		for _, object := range objects {
			rows = append(rows, filterStatRow(object, 0))
		}
		appendFilterStats(t, objBuilder, tenant, filterSourceLayout, rows)
	}
	uploadFilterSourceIndex(t, bucket, path, objBuilder)
}

// appendFilterPostings appends one postings section builder with a label row
// per object, and a bloom row per object when withBlooms is true.
func appendFilterPostings(t *testing.T, objBuilder *dataobj.Builder, tenant string, sectionSize int, objects []string, withBlooms bool) {
	t.Helper()
	postingsBuilder := postings.NewBuilder(nil, 0, 0, sectionSize)
	postingsBuilder.SetTenant(tenant)
	for i, object := range objects {
		ts := time.Unix(0, int64(1_000+i))
		postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
			ObjectPath: object, ColumnName: "service_name", LabelValue: object,
			StreamID: 1, Time: postings.At(ts), UncompressedSize: 100,
		})
		if withBlooms {
			postingsBuilder.PrepareBloomColumn(object, 0, "trace_id", 1, 1)
			require.NoError(t, postingsBuilder.ObserveBloomPosting(postings.BloomObservation{
				ObjectPath: object, ShardBuckets: 1, ColumnName: "trace_id",
				Value: "trace-" + object, StreamID: 1, Timestamp: ts,
			}))
		}
	}
	require.NoError(t, objBuilder.Append(postingsBuilder))
}

// appendFilterStats appends one stats section that holds rows and records
// layout.
func appendFilterStats(t *testing.T, objBuilder *dataobj.Builder, tenant string, layout streams.Layout, rows []stats.Stat) {
	t.Helper()
	statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), layout)
	statsBuilder.SetTenant(tenant)
	for _, row := range rows {
		statsBuilder.Append(row)
	}
	require.NoError(t, objBuilder.Append(statsBuilder))
}

func filterStatRow(object string, sectionIndex int64) stats.Stat {
	return stats.Stat{
		ObjectPath: object, SectionIndex: sectionIndex, SortSchema: "label:service_name",
		Labels:       map[string]string{"service_name": object},
		MinTimestamp: 1_000 + sectionIndex, MaxTimestamp: 1_010 + sectionIndex,
		RowCount: 1, UncompressedSize: 100,
	}
}

func uploadFilterSourceIndex(t *testing.T, bucket objstore.Bucket, path string, objBuilder *dataobj.Builder) {
	t.Helper()
	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)
	defer closer.Close()
	require.NoError(t, uploadObjectToBucket(context.Background(), bucket, path, obj))
}

// readAllStatsRowsFromBucket reads the rows of every stats section of the
// object at path.
func readAllStatsRowsFromBucket(t *testing.T, bucket objstore.Bucket, path string) []stats.Stat {
	t.Helper()
	ctx := context.Background()
	var rows []stats.Stat
	for _, sec := range openObjectFromBucket(ctx, t, bucket, path).Sections() {
		if !stats.CheckSection(sec) {
			continue
		}
		statsSec, err := stats.Open(ctx, sec)
		require.NoError(t, err)
		reader := stats.NewRowReader(ctx, statsSec, nil)
		for reader.Next() {
			rows = append(rows, reader.At())
		}
		require.NoError(t, reader.Err())
		require.NoError(t, reader.Close())
	}
	return rows
}

// indexObjectPaths returns the sorted, distinct log object paths that the
// postings and stats rows of the index at path reference.
func indexObjectPaths(t *testing.T, bucket objstore.Bucket, path string) (postingsPaths, statsPaths []string) {
	t.Helper()
	ctx := context.Background()
	for _, row := range readAllPostingsRowsFromBucket(ctx, t, bucket, path) {
		postingsPaths = append(postingsPaths, row.ObjectPath)
	}
	for _, row := range readAllStatsRowsFromBucket(t, bucket, path) {
		statsPaths = append(statsPaths, row.ObjectPath)
	}
	slices.Sort(postingsPaths)
	slices.Sort(statsPaths)
	return slices.Compact(postingsPaths), slices.Compact(statsPaths)
}

// sizeRecordingBucket records the size that each upload reader reports
// before the upload reads it.
type sizeRecordingBucket struct {
	objstore.Bucket
	sizes   map[string]int64
	sizeErr error
}

func (b *sizeRecordingBucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	size, err := objstore.TryToGetSize(r)
	if err != nil {
		b.sizeErr = err
	}
	b.sizes[name] = size
	return b.Bucket.Upload(ctx, name, r, opts...)
}

func TestDoIndexFilter(t *testing.T) {
	ctx := context.Background()
	const sourcePath = "indexes/source"

	t.Run("keeps only the postings and stats rows of the listed objects", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, bucket, sourcePath, 1<<20, map[string][]string{
			"acme": {"logs/a", "logs/b", "logs/c"},
		})

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a", "logs/c"},
		}))
		require.NoError(t, err)

		postingsPaths, statsPaths := indexObjectPaths(t, bucket, artifact.Path)
		require.Equal(t, []string{"logs/a", "logs/c"}, postingsPaths)
		require.Equal(t, []string{"logs/a", "logs/c"}, statsPaths)
	})

	t.Run("reads the source index through the buffer pool of the ranges reader", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, bucket, sourcePath, 1<<20, map[string][]string{"acme": {"logs/a"}})
		pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)
		cfg := rangeio.DefaultConfig()
		cfg.BufferPool = pool
		c := newTestExecutorContext(t, bucket)
		c.rangesReader = rangeio.NewRangesReader(cfg)

		_, err = oneArtifact(t)(c.doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		}))

		require.NoError(t, err)
		require.Positive(t, pool.IdleBytes())
	})

	// runSource writes an index object of a run over objects: label postings
	// of column for every object, and the stats rows of statObjects only.
	runSource := func(t *testing.T, bucket objstore.Bucket, path, column string, objects, statObjects []string) {
		t.Helper()
		objBuilder := dataobj.NewBuilder(nil)
		postingsBuilder := postings.NewBuilder(nil, 0, 0, 1<<20)
		postingsBuilder.SetTenant("acme")
		for i, object := range objects {
			postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
				ObjectPath: object, ColumnName: column, LabelValue: object,
				StreamID: 1, Time: postings.At(time.Unix(0, int64(1_000+i))), UncompressedSize: 100,
			})
		}
		require.NoError(t, objBuilder.Append(postingsBuilder))
		var rows []stats.Stat
		for _, object := range statObjects {
			rows = append(rows, filterStatRow(object, 0))
		}
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, rows)
		uploadFilterSourceIndex(t, bucket, path, objBuilder)
	}

	t.Run("keeps the rows of the listed objects from every index object of a run in key order", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objects := []string{"logs/a", "logs/b", "logs/c"}
		runSource(t, bucket, "indexes/run/z", "zone", objects, []string{"logs/b", "logs/c"})
		runSource(t, bucket, "indexes/run/a", "app", objects, []string{"logs/a"})

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/run/a", "indexes/run/z"}, SourcesInKeyOrder: true,
			ObjectPaths: []string{"logs/a", "logs/c"},
		}))
		require.NoError(t, err)

		rows := readAllPostingsRowsFromBucket(ctx, t, bucket, artifact.Path)
		var keys []string
		for _, row := range rows {
			keys = append(keys, row.ColumnName+"="+row.LabelValue)
		}
		require.Equal(t, []string{"app=logs/a", "app=logs/c", "zone=logs/a", "zone=logs/c"}, keys)
		require.True(t, slices.IsSortedFunc(rows, postings.CompareRows))

		_, statsPaths := indexObjectPaths(t, bucket, artifact.Path)
		require.Equal(t, []string{"logs/a", "logs/c"}, statsPaths)
	})

	t.Run("merges the index objects of the run in any order when the plan does not say they are in key order", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objects := []string{"logs/a", "logs/b"}
		runSource(t, bucket, "indexes/run/z", "zone", objects, []string{"logs/b"})
		runSource(t, bucket, "indexes/run/a", "app", objects, []string{"logs/a"})

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/run/z", "indexes/run/a"},
			ObjectPaths: []string{"logs/a"},
		}))
		require.NoError(t, err)
		rows := readAllPostingsRowsFromBucket(ctx, t, bucket, artifact.Path)
		require.Len(t, rows, 2)
		require.True(t, slices.IsSortedFunc(rows, postings.CompareRows))
	})

	t.Run("returns an error when the index objects of the run are not in key order", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objects := []string{"logs/a", "logs/b"}
		runSource(t, bucket, "indexes/run/z", "zone", objects, []string{"logs/b"})
		runSource(t, bucket, "indexes/run/a", "app", objects, []string{"logs/a"})

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/run/z", "indexes/run/a"}, SourcesInKeyOrder: true,
			ObjectPaths: []string{"logs/a"},
		})
		require.ErrorContains(t, err, `a row of section 1/2 of the sequence, of object "indexes/run/a", sorts below the row before it, of object "indexes/run/z"`)
	})

	t.Run("reports the posting key bounds of the kept postings rows only", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objects := []string{"logs/a", "logs/b", "logs/c"}
		runSource(t, bucket, "indexes/run/z", "zone", objects, []string{"logs/b", "logs/c"})
		runSource(t, bucket, "indexes/run/a", "app", objects, []string{"logs/a"})

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/run/a", "indexes/run/z"}, SourcesInKeyOrder: true,
			ObjectPaths: []string{"logs/a", "logs/b"},
		}))
		require.NoError(t, err)
		require.Equal(t, postings.Key{Kind: postings.KindLabel, ColumnName: "app", LabelValue: "logs/a"}, artifact.PostingKeys.Min())
		require.Equal(t, postings.Key{Kind: postings.KindLabel, ColumnName: "zone", LabelValue: "logs/b"}, artifact.PostingKeys.Max())
	})

	t.Run("writes a run of several index objects whose rows together are the kept rows", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		var objects []string
		for i := range 300 {
			objects = append(objects, fmt.Sprintf("logs/%04d", i))
		}
		runSource(t, bucket, "indexes/run/a", "app", objects, objects)
		kept := objects[:200]

		artifacts, err := newSplittingContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/run/a"}, ObjectPaths: kept,
		})
		require.NoError(t, err)
		require.Greater(t, len(artifacts), 1)
		var postingsPaths, statsPaths []string
		for _, artifact := range artifacts {
			for _, row := range readAllPostingsRowsFromBucket(ctx, t, bucket, artifact.Path) {
				postingsPaths = append(postingsPaths, row.ObjectPath)
			}
			for _, row := range readAllStatsRowsFromBucket(t, bucket, artifact.Path) {
				statsPaths = append(statsPaths, row.ObjectPath)
			}
		}
		slices.Sort(statsPaths)
		require.Equal(t, kept, postingsPaths)
		require.Equal(t, kept, statsPaths)
	})

	t.Run("returns an error when no index object of a run has stats rows of a listed object", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objects := []string{"logs/a", "logs/b"}
		runSource(t, bucket, "indexes/run/a", "app", objects, []string{"logs/a"})
		runSource(t, bucket, "indexes/run/z", "zone", objects, []string{"logs/a"})

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/run/a", "indexes/run/z"}, SourcesInKeyOrder: true,
			ObjectPaths: []string{"logs/b"},
		})
		require.ErrorContains(t, err, "no stats rows for object \"logs/b\"")
	})

	t.Run("returns an error when only some index objects of the source record a layout", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		runSource(t, bucket, "indexes/run/a", "app", []string{"logs/a"}, []string{"logs/a"})
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/a"}, false)
		uploadFilterSourceIndex(t, bucket, "indexes/run/b", objBuilder)

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/run/a", "indexes/run/b"},
			ObjectPaths: []string{"logs/a"},
		})
		require.ErrorContains(t, err, "records no stream layout")
	})

	t.Run("returns an error when the index objects of the source record different layouts", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		runSource(t, bucket, "indexes/run/a", "app", []string{"logs/a"}, []string{"logs/a"})
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/a"}, false)
		appendFilterStats(t, objBuilder, "acme", streams.NewLayout(streams.MustShardLayoutFromBuckets(8), []string{"label:service_name"}), []stats.Stat{filterStatRow("logs/a", 1)})
		uploadFilterSourceIndex(t, bucket, "indexes/run/b", objBuilder)

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/run/a", "indexes/run/b"},
			ObjectPaths: []string{"logs/a"},
		})
		require.ErrorContains(t, err, "stream layout")
	})

	for _, buckets := range []uint32{1, 8, 256} {
		t.Run(fmt.Sprintf("records the layout of the source index and keeps the shard buckets of the rows with a shard bucket count of %d", buckets), func(t *testing.T) {
			layout := streams.NewLayout(streams.MustShardLayoutFromBuckets(buckets), []string{"label:service_name"})
			bucket := objstore.NewInMemBucket()
			objects := []string{"logs/a", "logs/b"}
			objBuilder := dataobj.NewBuilder(nil)
			appendFilterPostings(t, objBuilder, "acme", 1<<20, objects, false)
			var rows []stats.Stat
			for _, object := range objects {
				row := filterStatRow(object, 0)
				row.ShardBucket = buckets - 1
				rows = append(rows, row)
			}
			appendFilterStats(t, objBuilder, "acme", layout, rows)
			uploadFilterSourceIndex(t, bucket, sourcePath, objBuilder)

			artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(t.Context(), &physical.IndexFilter{
				NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
				ObjectPaths: []string{"logs/a"},
			}))
			require.NoError(t, err)

			got, ok, err := indexobj.TenantLayout(t.Context(), openObjectFromBucket(t.Context(), t, bucket, artifact.Path), "acme")
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, layout, got)
			keptRows := readAllStatsRowsFromBucket(t, bucket, artifact.Path)
			require.Len(t, keptRows, 1)
			require.Equal(t, buckets-1, keptRows[0].ShardBucket)
		})
	}

	t.Run("reads every postings section of the source index", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objects := []string{"logs/a", "logs/b", "logs/c", "logs/d", "logs/e", "logs/f"}
		buildFilterSourceIndex(t, bucket, sourcePath, 64, map[string][]string{"acme": objects})
		sourcePostings := 0
		for _, sec := range openObjectFromBucket(ctx, t, bucket, sourcePath).Sections() {
			if postings.CheckSection(sec) {
				sourcePostings++
			}
		}
		require.Greater(t, sourcePostings, 1, "the source index must hold several postings sections")

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a", "logs/f"},
		}))
		require.NoError(t, err)

		postingsPaths, _ := indexObjectPaths(t, bucket, artifact.Path)
		require.Equal(t, []string{"logs/a", "logs/f"}, postingsPaths)
	})

	t.Run("keeps the bloom postings rows of the listed objects only", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/a", "logs/b"}, true)
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, []stats.Stat{filterStatRow("logs/a", 0), filterStatRow("logs/b", 0)})
		uploadFilterSourceIndex(t, bucket, sourcePath, objBuilder)

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		}))
		require.NoError(t, err)

		var blooms []string
		for _, row := range readAllPostingsRowsFromBucket(ctx, t, bucket, artifact.Path) {
			if row.Kind == postings.KindBloom {
				blooms = append(blooms, row.ObjectPath)
			}
		}
		require.Equal(t, []string{"logs/a"}, blooms)
	})

	t.Run("keeps every stats row of a listed object across several stats sections", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/a", "logs/b"}, false)
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, []stats.Stat{filterStatRow("logs/a", 0), filterStatRow("logs/b", 0)})
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, []stats.Stat{filterStatRow("logs/a", 1), filterStatRow("logs/b", 1)})
		uploadFilterSourceIndex(t, bucket, sourcePath, objBuilder)
		sourceStats := 0
		for _, sec := range openObjectFromBucket(ctx, t, bucket, sourcePath).Sections() {
			if stats.CheckSection(sec) {
				sourceStats++
			}
		}
		require.Equal(t, 2, sourceStats, "the source index must hold two stats sections")

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		}))
		require.NoError(t, err)

		type key struct {
			object  string
			section int64
		}
		var got []key
		for _, row := range readAllStatsRowsFromBucket(t, bucket, artifact.Path) {
			got = append(got, key{row.ObjectPath, row.SectionIndex})
		}
		require.ElementsMatch(t, []key{{"logs/a", 0}, {"logs/a", 1}}, got)
	})

	t.Run("copies every field of the kept postings and stats rows", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/a", "logs/b"}, true)
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, []stats.Stat{filterStatRow("logs/a", 0), filterStatRow("logs/a", 1), filterStatRow("logs/b", 0)})
		uploadFilterSourceIndex(t, bucket, sourcePath, objBuilder)

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		}))
		require.NoError(t, err)

		var wantPostings []postings.Row
		for _, row := range readAllPostingsRowsFromBucket(ctx, t, bucket, sourcePath) {
			if row.ObjectPath == "logs/a" {
				wantPostings = append(wantPostings, row)
			}
		}
		var wantStats []stats.Stat
		for _, row := range readAllStatsRowsFromBucket(t, bucket, sourcePath) {
			if row.ObjectPath == "logs/a" {
				wantStats = append(wantStats, row)
			}
		}
		require.ElementsMatch(t, wantPostings, readAllPostingsRowsFromBucket(ctx, t, bucket, artifact.Path))
		require.ElementsMatch(t, wantStats, readAllStatsRowsFromBucket(t, bucket, artifact.Path))
	})

	t.Run("skips streams sections of the source index", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/a", "logs/b"}, false)
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, []stats.Stat{filterStatRow("logs/a", 0), filterStatRow("logs/b", 0)})

		streamsBuilder := streams.NewBuilder(nil, 8192, 0, streams.DefaultShardLayout())
		streamsBuilder.SetTenant("acme")
		streamsBuilder.Record(labels.FromStrings("service_name", "logs/a"), time.Unix(0, 1_000), 100)
		require.NoError(t, objBuilder.Append(streamsBuilder))

		uploadFilterSourceIndex(t, bucket, sourcePath, objBuilder)

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		}))
		require.NoError(t, err)

		for _, sec := range openObjectFromBucket(ctx, t, bucket, artifact.Path).Sections() {
			require.False(t, streams.CheckSection(sec), "output must not hold a streams section")
		}
		postingsPaths, statsPaths := indexObjectPaths(t, bucket, artifact.Path)
		require.Equal(t, []string{"logs/a"}, postingsPaths)
		require.Equal(t, []string{"logs/a"}, statsPaths)
	})

	t.Run("returns an error when the source index holds an unsupported section type", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/a"}, false)
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, []stats.Stat{filterStatRow("logs/a", 0)})

		indexPointersBuilder := indexpointers.NewBuilder(nil, 1024, 0)
		indexPointersBuilder.SetTenant("acme")
		indexPointersBuilder.Append(indexpointers.IndexPointer{Path: "indexes/other", StartTs: time.Unix(0, 1_000), EndTs: time.Unix(0, 2_000)})
		require.NoError(t, objBuilder.Append(indexPointersBuilder))

		uploadFilterSourceIndex(t, bucket, sourcePath, objBuilder)

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		})
		require.EqualError(t, err, `filtering source index "indexes/source": unknown section "github.com/grafana/loki/indexpointers@v4"`)
	})

	t.Run("does not copy rows of other tenants", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, bucket, sourcePath, 1<<20, map[string][]string{
			"acme":  {"logs/a"},
			"other": {"logs/a", "logs/other"},
		})

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		}))
		require.NoError(t, err)

		output := openObjectFromBucket(ctx, t, bucket, artifact.Path)
		for _, sec := range output.Sections() {
			require.Equal(t, "acme", sec.Tenant)
		}
		postingsPaths, statsPaths := indexObjectPaths(t, bucket, artifact.Path)
		require.Equal(t, []string{"logs/a"}, postingsPaths)
		require.Equal(t, []string{"logs/a"}, statsPaths)
	})

	t.Run("returns an error when a listed object has no rows in the source index", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, bucket, sourcePath, 1<<20, map[string][]string{"acme": {"logs/a"}})

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a", "logs/missing"},
		})
		require.ErrorContains(t, err, "logs/missing")
	})

	t.Run("returns an error when a listed object has stats rows but no postings rows", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/b"}, false)
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, []stats.Stat{filterStatRow("logs/a", 0), filterStatRow("logs/b", 0)})
		uploadFilterSourceIndex(t, bucket, sourcePath, objBuilder)

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		})
		require.ErrorContains(t, err, `no postings rows for object "logs/a"`)
	})

	t.Run("returns an error when a listed object has postings rows but no stats rows", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		appendFilterPostings(t, objBuilder, "acme", 1<<20, []string{"logs/a", "logs/b"}, false)
		appendFilterStats(t, objBuilder, "acme", filterSourceLayout, []stats.Stat{filterStatRow("logs/b", 0)})
		uploadFilterSourceIndex(t, bucket, sourcePath, objBuilder)

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		})
		require.ErrorContains(t, err, `no stats rows for object "logs/a"`)
	})

	t.Run("returns an error when the plan has no tenant or no source index", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, bucket, sourcePath, 1<<20, map[string][]string{"acme": {"logs/a"}})
		execCtx := newTestExecutorContext(t, bucket)

		_, err := execCtx.doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), SourceIndexPaths: []string{sourcePath}, ObjectPaths: []string{"logs/a"},
		})
		require.ErrorContains(t, err, "malformed plan")

		_, err = execCtx.doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", ObjectPaths: []string{"logs/a"},
		})
		require.ErrorContains(t, err, "malformed plan")
	})

	t.Run("returns an error when no objects are listed", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, bucket, sourcePath, 1<<20, map[string][]string{"acme": {"logs/a"}})

		_, err := newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
		})
		require.ErrorContains(t, err, "no object paths")
	})

	t.Run("uploads the index with its size known before the upload reads it", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, inner, sourcePath, 1<<20, map[string][]string{"acme": {"logs/a", "logs/b"}})
		bucket := &sizeRecordingBucket{Bucket: inner, sizes: map[string]int64{}}

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		}))
		require.NoError(t, err)
		require.NoError(t, bucket.sizeErr)

		attrs, err := inner.Attributes(ctx, artifact.Path)
		require.NoError(t, err)
		require.Equal(t, attrs.Size, bucket.sizes[artifact.Path])
	})

	t.Run("returns an error when the source index does not exist", func(t *testing.T) {
		_, err := newTestExecutorContext(t, objstore.NewInMemBucket()).doIndexFilter(ctx, &physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{sourcePath},
			ObjectPaths: []string{"logs/a"},
		})
		require.ErrorContains(t, err, sourcePath)
	})
}

func TestExecuteIndexFilter(t *testing.T) {
	t.Run("emits one record with the content-hash path of the uploaded index", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, bucket, "indexes/source", 1<<20, map[string][]string{"acme": {"logs/a", "logs/b"}})

		pipeline := newTestExecutorContext(t, bucket).executeIndexFilter(&physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/source"},
			ObjectPaths: []string{"logs/a"},
		})
		reader := TranslateEOF(pipeline)
		defer reader.Close()
		require.NoError(t, reader.Open(ctx))
		var records []arrow.RecordBatch
		for {
			rec, err := reader.Read(ctx)
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			records = append(records, rec)
		}
		require.Len(t, records, 1)

		artifact, err := oneArtifact(t)(v2.DecodeResultArtifacts(records[0]))
		require.NoError(t, err)
		exists, err := bucket.Exists(ctx, artifact.Path)
		require.NoError(t, err)
		require.True(t, exists)

		uploaded, err := bucket.Get(ctx, artifact.Path)
		require.NoError(t, err)
		defer uploaded.Close()
		wantPath, err := dataobj.ObjectKey(dataobj.IndexDirectory, "acme", uploaded, dataobj.ObjectKeyPrefixSize)
		require.NoError(t, err)
		require.Equal(t, wantPath, artifact.Path)
	})

	t.Run("records level 1 when the source index records no level", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndex(t, bucket, "indexes/source", 1<<20, map[string][]string{"acme": {"logs/a", "logs/b"}})

		pipeline := newTestExecutorContext(t, bucket).executeIndexFilter(&physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/source"},
			ObjectPaths: []string{"logs/a"},
		})
		reader := TranslateEOF(pipeline)
		defer reader.Close()
		require.NoError(t, reader.Open(ctx))
		rec, err := reader.Read(ctx)
		require.NoError(t, err)
		artifact, err := oneArtifact(t)(v2.DecodeResultArtifacts(rec))
		require.NoError(t, err)

		obj, err := dataobj.FromBucket(ctx, bucket, artifact.Path, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		got, ok := obj.SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.SizeLeveledCompaction{Level: 1}, got)
	})

	t.Run("records the level of the source index in the file metadata of the uploaded index", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		buildFilterSourceIndexWithOptions(t, bucket, "indexes/source", 1<<20, map[string][]string{"acme": {"logs/a", "logs/b"}},
			[]dataobj.BuilderOption{dataobj.WithSizeLeveledCompaction(dataobj.SizeLeveledCompaction{Level: 2})})

		pipeline := newTestExecutorContext(t, bucket).executeIndexFilter(&physical.IndexFilter{
			NodeID: ulid.Make(), Tenant: "acme", SourceIndexPaths: []string{"indexes/source"},
			ObjectPaths: []string{"logs/a"},
		})
		reader := TranslateEOF(pipeline)
		defer reader.Close()
		require.NoError(t, reader.Open(ctx))
		rec, err := reader.Read(ctx)
		require.NoError(t, err)
		artifact, err := oneArtifact(t)(v2.DecodeResultArtifacts(rec))
		require.NoError(t, err)

		obj, err := dataobj.FromBucket(ctx, bucket, artifact.Path, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		got, ok := obj.SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.SizeLeveledCompaction{Level: 2}, got)
	})
}
