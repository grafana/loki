package metastore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"github.com/thanos-io/objstore/providers/filesystem"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/columnar/columnartest"
	"github.com/grafana/loki/v3/pkg/columnar/types"
	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/watermarks"
	"github.com/grafana/loki/v3/pkg/memory"
)

func TestListTableOfContentsWindows(t *testing.T) {
	first := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	second := first.Add(MetastoreWindowSize)

	for _, kind := range testBucketKinds {
		t.Run("returns the sorted windows and skips legacy shared ToCs in the "+kind.name+" bucket", func(t *testing.T) {
			bucket := kind.new(t)
			for _, name := range []string{
				TableOfContentsPath("tenant-a", second),
				TableOfContentsPath("tenant-b", first),
				TableOfContentsPath("tenant-a", first),
				"tocs/2025-01-01T00_00_00Z.toc",
			} {
				require.NoError(t, bucket.Upload(t.Context(), name, strings.NewReader("")))
			}

			windows, err := ListTableOfContentsWindows(t.Context(), bucket)
			require.NoError(t, err)
			require.Equal(t, []time.Time{first, second}, windows)
		})
	}

	t.Run("returns no windows when no ToC exists", func(t *testing.T) {
		windows, err := ListTableOfContentsWindows(t.Context(), objstore.NewInMemBucket())
		require.NoError(t, err)
		require.Empty(t, windows)
	})

	t.Run("returns an error for a ToC directory that is not a window", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		require.NoError(t, bucket.Upload(t.Context(), "tocs/not-a-window/tenant-a/toc.toc", strings.NewReader("")))

		_, err := ListTableOfContentsWindows(t.Context(), bucket)
		require.ErrorContains(t, err, "tocs/not-a-window/ is not a window")
	})

	t.Run("returns an error for a ToC directory that parses as a window in another form", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		require.NoError(t, bucket.Upload(t.Context(), "tocs/2025-01-01T01_00_00+01_00/tenant-a/toc.toc", strings.NewReader("")))

		_, err := ListTableOfContentsWindows(t.Context(), bucket)
		require.ErrorContains(t, err, "the window 2025-01-01T00:00:00Z has the directory tocs/2025-01-01T00_00_00Z/")
	})
}

func TestReachableObjects(t *testing.T) {
	const tenant = "tenant-a"
	first := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	second := first.Add(MetastoreWindowSize)

	for _, kind := range testBucketKinds {
		t.Run("returns the index objects of every window and the log objects that they reference in the "+kind.name+" bucket", func(t *testing.T) {
			bucket := kind.new(t)
			storeIndexFor(t, bucket, "indexes/aa/first", tenant, []string{"objects/00/log-1", "objects/00/log-2"})
			storeIndexFor(t, bucket, "indexes/tenants/tenant-a/bb/second", tenant, []string{"objects/tenants/tenant-a/cc/log-3"})
			registerIndex(t, bucket, tenant, first, "indexes/aa/first")
			registerIndex(t, bucket, tenant, second, "indexes/tenants/tenant-a/bb/second")

			paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 2, nil)
			require.NoError(t, err)
			require.Equal(t, []string{
				"index/v0/indexes/aa/first",
				"index/v0/indexes/tenants/tenant-a/bb/second",
				"objects/00/log-1",
				"objects/00/log-2",
				"objects/tenants/tenant-a/cc/log-3",
			}, paths)
		})
	}

	t.Run("returns the log objects of the other stats sections of an index object that has an empty stats section", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		layout := streams.NewLayout(streams.DefaultShardLayout(), nil)
		statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), layout)
		statsBuilder.SetTenant(tenant)
		statsBuilder.Append(stats.Stat{ObjectPath: "objects/00/in-stats"})
		objBuilder := dataobj.NewBuilder(nil)
		require.NoError(t, objBuilder.Append(stats.NewLayoutSectionBuilder(tenant, layout)))
		require.NoError(t, objBuilder.Append(statsBuilder))
		uploadObject(t, bucket, "indexes/aa/with-empty", objBuilder.Flush)
		registerIndex(t, bucket, tenant, first, "indexes/aa/with-empty")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/with-empty", "objects/00/in-stats"}, paths)
	})

	t.Run("returns the log objects of an index object that the index builder wrote", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		builder, err := indexobj.NewBuilder(tenant, DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil)
		require.NoError(t, err)
		require.NoError(t, builder.SetLayout(streams.NewLayout(streams.DefaultShardLayout(), nil)))
		require.NoError(t, builder.AppendStat("objects/00/in-stats", 0, 0, nil, time.Unix(10, 0), time.Unix(20, 0), 1, 1))
		builder.ObserveLabelPosting(postings.LabelObservation{ObjectPath: "objects/00/in-postings", ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(time.Unix(10, 0))})
		uploadObject(t, bucket, "indexes/aa/built", builder.Flush)
		registerIndex(t, bucket, tenant, first, "indexes/aa/built")

		paths, reachability, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/built", "objects/00/in-stats"}, paths)
		require.Zero(t, reachability.MissingIndexObjects)
	})

	t.Run("returns the log objects of an index object with stats and no postings", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		storeIndex(t, bucket, "indexes/aa/index", tenant, nil, []string{"objects/00/in-stats"})
		registerIndex(t, bucket, tenant, first, "indexes/aa/index")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/index", "objects/00/in-stats"}, paths)
	})

	t.Run("returns an error and no paths when an index object holds a watermarks section", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		builder, err := indexobj.NewBuilder(tenant, DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil)
		require.NoError(t, err)
		require.NoError(t, builder.AppendWatermark("topic", 0, 10))
		uploadObject(t, bucket, "indexes/aa/empty", builder.Flush)
		registerIndex(t, bucket, tenant, first, "indexes/aa/empty")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorContains(t, err, "index object indexes/aa/empty: section 0 has unknown type "+watermarks.SectionType().String())
		require.Nil(t, paths)
	})

	t.Run("returns every log object when the paths fill several read batches", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		logPaths := make([]string, 2500)
		for i := range logPaths {
			logPaths[i] = fmt.Sprintf("objects/00/log-%05d", i)
		}
		storeIndexFor(t, bucket, "indexes/aa/index", tenant, logPaths)
		registerIndex(t, bucket, tenant, first, "indexes/aa/index")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, append([]string{"index/v0/indexes/aa/index"}, logPaths...), paths)
	})

	t.Run("returns a log object once when two index objects reference it", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		storeIndexFor(t, bucket, "indexes/aa/one", tenant, []string{"objects/00/shared"})
		storeIndexFor(t, bucket, "indexes/aa/two", tenant, []string{"objects/00/shared"})
		registerIndex(t, bucket, tenant, first, "indexes/aa/one")
		registerIndex(t, bucket, tenant, first, "indexes/aa/two")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 2, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/one", "index/v0/indexes/aa/two", "objects/00/shared"}, paths)
	})

	t.Run("opens at most max open files index objects at the same time", func(t *testing.T) {
		files := objstore.NewInMemBucket()
		for i := range 8 {
			indexPath := fmt.Sprintf("indexes/aa/index-%d", i)
			storeIndexFor(t, files, indexPath, tenant, []string{fmt.Sprintf("objects/00/log-%d", i)})
			registerIndex(t, files, tenant, first, indexPath)
		}
		bucket := &concurrencyBucket{Bucket: files}

		_, _, err := ReachableObjects(t.Context(), bucket, tenant, 3, nil)
		require.NoError(t, err)
		require.LessOrEqual(t, bucket.peak.Load(), int32(3))
		require.Greater(t, bucket.peak.Load(), int32(1))
	})

	t.Run("returns only the log objects of the stats sections", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		storeIndex(t, bucket, "indexes/aa/index", tenant, []string{"objects/00/in-postings"}, []string{"objects/00/in-stats"})
		registerIndex(t, bucket, tenant, first, "indexes/aa/index")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/index", "objects/00/in-stats"}, paths)
	})

	t.Run("returns only the index object when it holds postings and no stats", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		storeIndex(t, bucket, "indexes/aa/index", tenant, []string{"objects/00/in-postings"}, nil)
		registerIndex(t, bucket, tenant, first, "indexes/aa/index")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/index"}, paths)
	})

	t.Run("returns an index object once when the ToCs of two windows point to it", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		storeIndexFor(t, bucket, "indexes/aa/index", tenant, []string{"objects/00/log"})
		registerIndex(t, bucket, tenant, first, "indexes/aa/index")
		registerIndex(t, bucket, tenant, second, "indexes/aa/index")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/index", "objects/00/log"}, paths)
	})

	t.Run("does not return the objects of another tenant or of legacy shared ToCs", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		storeIndexFor(t, bucket, "indexes/aa/mine", tenant, []string{"objects/00/mine"})
		storeIndexFor(t, bucket, "indexes/aa/other", "tenant-b", []string{"objects/00/other"})
		registerIndex(t, bucket, tenant, first, "indexes/aa/mine")
		registerIndex(t, bucket, "tenant-b", second, "indexes/aa/other")
		require.NoError(t, NewIndexBucket(bucket).Upload(t.Context(), "tocs/2025-01-01T12_00_00Z.toc", strings.NewReader("legacy")))

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/mine", "objects/00/mine"}, paths)
	})

	t.Run("returns no paths when the tenant has no ToC", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		storeIndexFor(t, bucket, "indexes/aa/other", "tenant-b", []string{"objects/00/other"})
		registerIndex(t, bucket, "tenant-b", first, "indexes/aa/other")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Empty(t, paths)
	})

	for _, kind := range testBucketKinds {
		t.Run("counts a missing index object that a ToC points to and returns the other paths in the "+kind.name+" bucket", func(t *testing.T) {
			bucket := kind.new(t)
			storeIndexFor(t, bucket, "indexes/aa/present", tenant, []string{"objects/00/log"})
			registerIndex(t, bucket, tenant, first, "indexes/aa/present")
			registerIndex(t, bucket, tenant, second, "indexes/aa/missing")

			paths, reachability, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
			require.NoError(t, err)
			require.Equal(t, []string{"index/v0/indexes/aa/missing", "index/v0/indexes/aa/present", "objects/00/log"}, paths)
			require.Equal(t, ReachabilityStats{MissingIndexObjects: 1}, reachability)
		})
	}

	t.Run("returns an error and no paths when an existing index object cannot be read", func(t *testing.T) {
		files := objstore.NewInMemBucket()
		storeIndexFor(t, files, "indexes/aa/index", tenant, []string{"objects/00/log"})
		registerIndex(t, files, tenant, first, "indexes/aa/index")
		bucket := &getRangeFailBucket{Bucket: files, name: "index/v0/indexes/aa/index"}

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorIs(t, err, errGetFailed)
		require.ErrorContains(t, err, "opening index object indexes/aa/index")
		require.Nil(t, paths)
	})

	t.Run("returns an error and no paths when the check for a missing index object fails", func(t *testing.T) {
		files := objstore.NewInMemBucket()
		registerIndex(t, files, tenant, first, "indexes/aa/missing")
		bucket := &existsFailBucket{Bucket: files}

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorContains(t, err, "opening index object indexes/aa/missing")
		require.Nil(t, paths)
	})

	t.Run("returns an error and no paths when a ToC read fails with an error other than not found", func(t *testing.T) {
		files := objstore.NewInMemBucket()
		storeIndexFor(t, files, "indexes/aa/index", tenant, []string{"objects/00/log"})
		registerIndex(t, files, tenant, first, "indexes/aa/index")
		bucket := &getOverrideBucket{Bucket: files, name: "index/v0/" + TableOfContentsPath(tenant, first), get: failGet}

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorIs(t, err, errGetFailed)
		require.Nil(t, paths)
	})

	t.Run("returns an error and no paths when a ToC read fails partway", func(t *testing.T) {
		files := objstore.NewInMemBucket()
		storeIndexFor(t, files, "indexes/aa/index", tenant, []string{"objects/00/log"})
		registerIndex(t, files, tenant, first, "indexes/aa/index")
		bucket := &getOverrideBucket{Bucket: files, name: "index/v0/" + TableOfContentsPath(tenant, first), get: failGetAfter8Bytes}

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorIs(t, err, errGetFailed)
		require.Nil(t, paths)
	})

	t.Run("returns the index read error and not a context error when a later ToC read sees the cancellation", func(t *testing.T) {
		files := objstore.NewInMemBucket()
		require.NoError(t, files.Upload(t.Context(), "index/v0/indexes/aa/broken", strings.NewReader("not a data object")))
		registerIndex(t, files, tenant, first, "indexes/aa/broken")
		storeIndexFor(t, files, "indexes/aa/later", tenant, []string{"objects/00/log"})
		registerIndex(t, files, tenant, second, "indexes/aa/later")
		bucket := &getOverrideBucket{Bucket: files, name: "index/v0/" + TableOfContentsPath(tenant, second), get: blockUntilCancelled}

		_, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorContains(t, err, "opening index object indexes/aa/broken")
		require.NotErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, errNotCancelled)
	})

	t.Run("returns an error and no paths when a ToC holds the sections of another tenant", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		storeIndexFor(t, bucket, "indexes/aa/other", "tenant-b", []string{"objects/00/other"})
		registerIndex(t, bucket, "tenant-b", first, "indexes/aa/other")
		indexBucket := NewIndexBucket(bucket)
		r, err := indexBucket.Get(t.Context(), TableOfContentsPath("tenant-b", first))
		require.NoError(t, err)
		require.NoError(t, indexBucket.Upload(t.Context(), TableOfContentsPath(tenant, first), r))
		require.NoError(t, r.Close())

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorContains(t, err, `ToC holds tenant "tenant-b"`)
		require.Nil(t, paths)
	})

	t.Run("skips the streams and pointers sections of an old index object and returns the paths of the stats sections", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		streamsBuilder := streams.NewBuilder(streams.NewMetrics(), 1<<20, 1000, streams.DefaultShardLayout())
		streamsBuilder.SetTenant(tenant)
		streamsBuilder.Record(labels.FromStrings("app", "foo"), time.Unix(10, 0), 1)
		require.NoError(t, objBuilder.Append(streamsBuilder))
		require.NoError(t, objBuilder.Append(rawSectionBuilder{sectionType: legacyPointersSectionType}))
		uploadObject(t, bucket, "indexes/aa/legacy", objBuilder.Flush)
		registerIndex(t, bucket, tenant, first, "indexes/aa/legacy")
		storeIndexFor(t, bucket, "indexes/aa/current", tenant, []string{"objects/00/log"})
		registerIndex(t, bucket, tenant, second, "indexes/aa/current")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/aa/current", "index/v0/indexes/aa/legacy", "objects/00/log"}, paths)
	})

	t.Run("returns an error and no paths when an index object holds a section of an unknown type", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		unknown := dataobj.SectionType{Namespace: "github.com/grafana/loki", Kind: "unknown", Version: 1}
		require.NoError(t, objBuilder.Append(rawSectionBuilder{sectionType: unknown}))
		uploadObject(t, bucket, "indexes/aa/unknown", objBuilder.Flush)
		registerIndex(t, bucket, tenant, first, "indexes/aa/unknown")

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorContains(t, err, "index object indexes/aa/unknown: section 0 has unknown type "+unknown.String())
		require.Nil(t, paths)
	})

	t.Run("returns an error and no paths when a ToC holds a section of an unknown type", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		objBuilder := dataobj.NewBuilder(nil)
		streamsBuilder := streams.NewBuilder(streams.NewMetrics(), 1<<20, 1000, streams.DefaultShardLayout())
		streamsBuilder.SetTenant(tenant)
		streamsBuilder.Record(labels.FromStrings("app", "foo"), time.Unix(10, 0), 1)
		require.NoError(t, objBuilder.Append(streamsBuilder))
		uploadObject(t, bucket, TableOfContentsPath(tenant, first), objBuilder.Flush)

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorContains(t, err, "section 0 has unknown type")
		require.ErrorContains(t, err, "the index objects that it points to are unknown")
		require.Nil(t, paths)
	})

	for _, tc := range []struct {
		name    string
		path    string
		wantErr string
	}{
		{"returns an error and no paths for a log object path with a leading slash", "/objects/00/log", "not a clean relative path"},
		{"returns an error and no paths for a log object path that is not clean", "objects//00/log", "not a clean relative path"},
		{"returns an error and no paths for an empty log object path", "", "null or empty value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := objstore.NewInMemBucket()
			storeIndexFor(t, bucket, "indexes/aa/index", tenant, []string{tc.path})
			registerIndex(t, bucket, tenant, first, "indexes/aa/index")

			paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, paths)
		})
	}

	for _, tc := range []struct {
		name      string
		indexPath string
		wantErr   string
	}{
		{"returns an error and no paths for an index pointer outside indexes/", "index/v0/indexes/aa/index", "not in indexes/"},
		{"returns an error and no paths for an index pointer that is not clean", "indexes/aa/../bb/index", "not a clean relative path"},
		{"returns an error and no paths for an index pointer with a leading slash", "/indexes/aa/index", "not a clean relative path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := objstore.NewInMemBucket()
			registerIndex(t, bucket, tenant, first, tc.indexPath)

			paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, paths)
		})
	}

	t.Run("returns an error and no paths when a ToC cannot be decoded", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		require.NoError(t, NewIndexBucket(bucket).Upload(t.Context(), TableOfContentsPath(tenant, first), strings.NewReader("not a data object")))

		paths, _, err := ReachableObjects(t.Context(), bucket, tenant, 1, nil)
		require.ErrorContains(t, err, "decoding ToC")
		require.Nil(t, paths)
	})

	t.Run("returns an error when the ToC listing fails", func(t *testing.T) {
		_, _, err := ReachableObjects(t.Context(), failingIterBucket{objstore.NewInMemBucket()}, tenant, 1, nil)
		require.ErrorContains(t, err, "listing ToC windows")
	})

	for _, tc := range []struct {
		name         string
		tenant       string
		maxOpenFiles int
		wantErr      string
	}{
		{"returns an error for an empty tenant", "", 1, "tenant must not be empty"},
		{"returns an error for an unsafe tenant", "..", 1, "invalid tenant"},
		{"returns an error when max open files is zero", tenant, 0, "max open files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ReachableObjects(t.Context(), objstore.NewInMemBucket(), tc.tenant, tc.maxOpenFiles, nil)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// testBucketKinds are the buckets that tests run against. The in-memory and
// the filesystem buckets list directories in different ways.
var testBucketKinds = []struct {
	name string
	new  func(t *testing.T) objstore.Bucket
}{
	{name: "in-memory", new: func(*testing.T) objstore.Bucket { return objstore.NewInMemBucket() }},
	{name: "filesystem", new: func(t *testing.T) objstore.Bucket {
		bucket, err := filesystem.NewBucket(t.TempDir())
		require.NoError(t, err)
		return bucket
	}},
}

// storeIndex stores an index object of tenant at path in the index storage
// of bucket. The object holds a postings section that references
// postingsPaths, and a stats section that references statsPaths. It leaves
// out a section whose paths are empty.
func storeIndex(t *testing.T, bucket objstore.Bucket, path, tenant string, postingsPaths, statsPaths []string) {
	t.Helper()

	objBuilder := dataobj.NewBuilder(nil)
	if len(postingsPaths) > 0 {
		postingsBuilder := postings.NewBuilder(nil, 0, 0, 1<<20)
		postingsBuilder.SetTenant(tenant)
		for i, objectPath := range postingsPaths {
			postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
				ObjectPath: objectPath, ColumnName: "app", LabelValue: "foo", StreamID: int64(i + 1), Time: postings.At(time.Unix(10, 0)),
			})
		}
		require.NoError(t, objBuilder.Append(postingsBuilder))
	}
	if len(statsPaths) > 0 {
		statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), streams.NewLayout(streams.DefaultShardLayout(), nil))
		statsBuilder.SetTenant(tenant)
		for _, objectPath := range statsPaths {
			statsBuilder.Append(stats.Stat{ObjectPath: objectPath})
		}
		require.NoError(t, objBuilder.Append(statsBuilder))
	}
	uploadObject(t, bucket, path, objBuilder.Flush)
}

// storeIndexFor stores an index object of tenant at path in the index
// storage of bucket. Its postings and stats sections both reference logPaths,
// as the index builder writes them.
func storeIndexFor(t *testing.T, bucket objstore.Bucket, path, tenant string, logPaths []string) {
	t.Helper()
	storeIndex(t, bucket, path, tenant, logPaths, logPaths)
}

// uploadObject stores the object that flush builds at path in the index
// storage of bucket.
func uploadObject(t *testing.T, bucket objstore.Bucket, path string, flush func() (*dataobj.Object, io.Closer, error)) {
	t.Helper()
	obj, closer, err := flush()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })
	r, err := obj.Reader(t.Context())
	require.NoError(t, err)
	defer r.Close()
	require.NoError(t, NewIndexBucket(bucket).Upload(t.Context(), path, r))
}

// registerIndex adds the index object at path to the ToC of tenant for
// window.
func registerIndex(t *testing.T, bucket objstore.Bucket, tenant string, window time.Time, path string) {
	t.Helper()
	toc := NewTableOfContentsWriter(NewIndexBucket(bucket), DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	require.NoError(t, toc.WriteEntry(t.Context(), tenant, TableOfContentsEntry{
		Path:      path,
		StartTime: window.Add(time.Minute),
		EndTime:   window.Add(2 * time.Minute),
	}))
}

var errListingFailed = errors.New("listing failed")

// failingIterBucket fails every listing.
type failingIterBucket struct {
	objstore.Bucket
}

func (failingIterBucket) Iter(context.Context, string, func(string) error, ...objstore.IterOption) error {
	return errListingFailed
}

var (
	errGetFailed    = errors.New("get failed")
	errNotCancelled = errors.New("the context was not cancelled in time")
)

// getOverrideBucket calls get for a Get of the object at name. Other calls
// go to the wrapped bucket.
type getOverrideBucket struct {
	objstore.Bucket
	name string
	get  func(ctx context.Context, b objstore.Bucket, name string) (io.ReadCloser, error)
}

func (b *getOverrideBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	if name == b.name {
		return b.get(ctx, b.Bucket, name)
	}
	return b.Bucket.Get(ctx, name)
}

// failGet fails the Get.
func failGet(context.Context, objstore.Bucket, string) (io.ReadCloser, error) {
	return nil, errGetFailed
}

// failGetAfter8Bytes lets the Get succeed, and fails the read after 8 bytes.
func failGetAfter8Bytes(ctx context.Context, b objstore.Bucket, name string) (io.ReadCloser, error) {
	r, err := b.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(r, 8), iotest.ErrReader(errGetFailed)), r}, nil
}

// blockUntilCancelled waits until ctx ends and returns its error. It returns
// errNotCancelled after 10 seconds, so that a test fails and does not hang.
func blockUntilCancelled(ctx context.Context, _ objstore.Bucket, _ string) (io.ReadCloser, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return nil, errNotCancelled
	}
}

// concurrencyBucket records the peak number of range reads that run at the
// same time. Only index objects get range reads, because ToCs are read with
// one Get. Each range read waits a little, so that reads of different objects
// overlap.
type concurrencyBucket struct {
	objstore.Bucket
	active atomic.Int32
	peak   atomic.Int32
}

func (b *concurrencyBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	n := b.active.Inc()
	defer b.active.Dec()
	for {
		peak := b.peak.Load()
		if n <= peak || b.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	time.Sleep(50 * time.Millisecond)
	return b.Bucket.GetRange(ctx, name, off, length)
}

func TestCheckObjectPath(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"accepts a clean relative path", "objects/00/log", false},
		{"accepts a path with dots inside a segment", "objects/00/a..b", false},
		{"accepts a path with a space", "objects/00/a b", false},
		{"rejects an empty path", "", true},
		{"rejects the current directory", ".", true},
		{"rejects the parent directory", "..", true},
		{"rejects a path that starts with the parent directory", "../objects/00/log", true},
		{"rejects a path with a current directory segment", "objects/./00/log", true},
		{"rejects a path with a parent directory segment", "objects/00/../log", true},
		{"rejects a path with a double slash", "objects//00/log", true},
		{"rejects a path with a trailing slash", "objects/00/", true},
		{"rejects a path with a leading slash", "/objects/00/log", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkObjectPath(tc.path)
			if tc.wantErr {
				require.ErrorContains(t, err, "not a clean relative path")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestReachabilityWalk_addBatchPaths(t *testing.T) {
	newWalk := func() *reachabilityWalk {
		return &reachabilityWalk{reachable: make(map[string]struct{})}
	}

	t.Run("returns an error when a path is null", func(t *testing.T) {
		batch := &stats.RecordBatch{
			Rows:       2,
			ObjectPath: columnartest.Array(t, types.KindUTF8, nil, "objects/00/a", nil).(*columnar.UTF8),
		}

		err := newWalk().addBatchPaths(batch)
		require.EqualError(t, err, "object_path column holds a null or empty value")
	})

	t.Run("returns an error when a null path holds a valid path in its slot", func(t *testing.T) {
		validity := memory.NewBitmap(nil, 1)
		validity.AppendValues(false)
		w := newWalk()
		batch := &stats.RecordBatch{
			Rows:       1,
			ObjectPath: columnar.NewUTF8([]byte("objects/00/a"), []int32{0, 12}, validity),
		}

		require.EqualError(t, w.addBatchPaths(batch), "object_path column holds a null or empty value")
		require.Empty(t, w.reachable)
	})

	t.Run("returns an error when the batch has no object_path column", func(t *testing.T) {
		err := newWalk().addBatchPaths(&stats.RecordBatch{Rows: 1})
		require.EqualError(t, err, "object_path batch has no object_path column")
	})

	t.Run("keeps a repeated path valid when the batch memory changes", func(t *testing.T) {
		w := newWalk()
		data := []byte("objects/00/a")
		batch := &stats.RecordBatch{
			Rows:       2,
			ObjectPath: columnar.NewUTF8(append(data, data...), []int32{0, 12, 24}, memory.Bitmap{}),
		}
		require.NoError(t, w.addBatchPaths(batch))
		require.NoError(t, w.addBatchPaths(batch))
		clear(batch.ObjectPath.Data())

		require.Equal(t, map[string]struct{}{"objects/00/a": {}}, w.reachable)
	})
}

func TestReachabilityWalk_startProgress(t *testing.T) {
	t.Run("reports the number of reachable paths every interval and stops when stop returns", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var reported []int
			w := &reachabilityWalk{
				reachable:  map[string]struct{}{"objects/00/a": {}},
				progressFn: func(discovered int) { reported = append(reported, discovered) },
			}

			stop := w.startProgress()
			time.Sleep(reachabilityProgressInterval)
			synctest.Wait()
			w.add("objects/00/b")
			time.Sleep(reachabilityProgressInterval)
			synctest.Wait()
			stop()
			time.Sleep(2 * reachabilityProgressInterval)

			require.Equal(t, []int{1, 2}, reported)
		})
	})

	t.Run("returns a stop function that does nothing when there is no progress function", func(t *testing.T) {
		w := &reachabilityWalk{reachable: make(map[string]struct{})}
		w.startProgress()()
	})
}

func TestReachabilityWalk_addObjectPaths(t *testing.T) {
	t.Run("returns the error of a read that fails", func(t *testing.T) {
		reader := openObjectPathReader(t, []string{"objects/00/a", "objects/00/b"})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		w := &reachabilityWalk{reachable: make(map[string]struct{})}
		err := w.addObjectPaths(ctx, reader)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, w.reachable)
	})

	t.Run("adds the path of every row of the section", func(t *testing.T) {
		reader := openObjectPathReader(t, []string{"objects/00/a", "objects/00/b"})

		w := &reachabilityWalk{reachable: make(map[string]struct{})}
		require.NoError(t, w.addObjectPaths(t.Context(), reader))
		require.Equal(t, map[string]struct{}{"objects/00/a": {}, "objects/00/b": {}}, w.reachable)
	})
}

// getRangeFailBucket fails every GetRange call for name.
type getRangeFailBucket struct {
	objstore.Bucket
	name string
}

func (b *getRangeFailBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	if name == b.name {
		return nil, errGetFailed
	}
	return b.Bucket.GetRange(ctx, name, off, length)
}

// existsFailBucket fails every Exists call.
type existsFailBucket struct {
	objstore.Bucket
}

func (existsFailBucket) Exists(context.Context, string) (bool, error) {
	return false, errors.New("exists failed")
}

// rawSectionBuilder builds a section of sectionType that holds a few bytes,
// which no section reader can decode.
type rawSectionBuilder struct {
	sectionType dataobj.SectionType
}

func (b rawSectionBuilder) Type() dataobj.SectionType { return b.sectionType }

func (rawSectionBuilder) Flush(w dataobj.SectionWriter) (int64, error) {
	return w.WriteSection(nil, []byte("data"), []byte("metadata"))
}

func (rawSectionBuilder) Reset() {}

// openObjectPathReader returns an open reader of the object_path column of a
// stats section that holds one row for each path.
func openObjectPathReader(t *testing.T, paths []string) *stats.Reader {
	t.Helper()

	statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), streams.NewLayout(streams.DefaultShardLayout(), nil))
	statsBuilder.SetTenant("tenant")
	for _, objectPath := range paths {
		statsBuilder.Append(stats.Stat{ObjectPath: objectPath})
	}
	objBuilder := dataobj.NewBuilder(nil)
	require.NoError(t, objBuilder.Append(statsBuilder))
	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })

	var sections []*dataobj.Section
	for _, section := range obj.Sections().Filter(stats.CheckSection) {
		sections = append(sections, section)
	}
	require.Len(t, sections, 1)
	sec, err := stats.Open(t.Context(), sections[0])
	require.NoError(t, err)
	column, ok, err := sec.ObjectPathColumn()
	require.NoError(t, err)
	require.True(t, ok)

	reader := stats.NewReader(stats.ReaderOptions{ProjectedColumns: []*stats.Column{column}})
	require.NoError(t, reader.Open(t.Context()))
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	return reader
}
