package metastore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/backoff"
	"github.com/minio/minio-go/v7"
	pkgerrors "github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/watermarks"
	lokibucket "github.com/grafana/loki/v3/pkg/storage/bucket"
)

func TestWriteEntry(t *testing.T) {
	t.Run("appends the entry to an existing ToC", func(t *testing.T) {
		tenantID := "test"
		tocBuilder, err := indexobj.NewBuilder(tenantID, DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)

		err = tocBuilder.AppendIndexPointer(indexpointers.IndexPointer{Path: "testdata/metastore.obj", StartTs: unixTime(10), EndTs: unixTime(20)})
		require.NoError(t, err)

		obj, closer, err := tocBuilder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { closer.Close() })

		bucket := newInMemoryBucket(t, tenantID, unixTime(0), obj)
		tocBuilder.Reset()

		writer := newTableOfContentsWriter(t, bucket)
		err = writer.WriteEntry(context.Background(), tenantID, TableOfContentsEntry{
			Path:      "testdata/other.obj",
			StartTime: unixTime(20),
			EndTime:   unixTime(30),
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []tocRow{
			{Tenant: tenantID, Path: "testdata/metastore.obj", StartUnix: 10, EndUnix: 20},
			{Tenant: tenantID, Path: "testdata/other.obj", StartUnix: 20, EndUnix: 30},
		}, readToC(context.Background(), t, bucket, TableOfContentsPath(tenantID, unixTime(0))))
	})

	t.Run("records level 0 in the file metadata of the rebuilt ToC", func(t *testing.T) {
		tenantID := "test"
		tocBuilder, err := indexobj.NewBuilder(tenantID, DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.SizeLeveledCompaction{Level: 5})
		require.NoError(t, err)
		require.NoError(t, tocBuilder.AppendIndexPointer(indexpointers.IndexPointer{Path: "testdata/metastore.obj", StartTs: unixTime(10), EndTs: unixTime(20)}))
		seed, closer, err := tocBuilder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { closer.Close() })
		bucket := newInMemoryBucket(t, tenantID, unixTime(0), seed)

		require.NoError(t, newTableOfContentsWriter(t, bucket).WriteEntry(context.Background(), tenantID, TableOfContentsEntry{
			Path:      "testdata/other.obj",
			StartTime: unixTime(20),
			EndTime:   unixTime(30),
		}))

		obj, err := dataobj.FromBucket(context.Background(), bucket, TableOfContentsPath(tenantID, unixTime(0)), 0)
		require.NoError(t, err)
		got, ok := obj.SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.Uncompacted, got)
	})

	t.Run("fails and reports cancelled when the context is canceled before the ToC is written", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writer := newTableOfContentsWriter(t, bucket)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := writer.WriteEntry(ctx, "test", TableOfContentsEntry{
			Path:      "testdata/metastore.obj",
			StartTime: unixTime(10),
			EndTime:   unixTime(20),
		})
		require.ErrorIs(t, err, context.Canceled, "a caller must not treat an unwritten entry as recorded")
		require.Empty(t, bucket.Objects())
		require.Equal(t, uint64(1), sampleCount(t, writer.metrics.writeSeconds, opWriteEntry, changeCancelled))
	})

	t.Run("writes each tenant's entry only to that tenant's ToC", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writer := newTableOfContentsWriter(t, bucket)

		window := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		require.NoError(t, writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{
			Path:      "indexes/a",
			StartTime: window.Add(time.Hour),
			EndTime:   window.Add(2 * time.Hour),
		}))
		require.NoError(t, writer.WriteEntry(context.Background(), "tenant-b", TableOfContentsEntry{
			Path:      "indexes/b",
			StartTime: window.Add(time.Hour),
			EndTime:   window.Add(2 * time.Hour),
		}))

		require.ElementsMatch(t, []string{
			"tocs/2025-01-01T00_00_00Z/tenant-a/toc.toc",
			"tocs/2025-01-01T00_00_00Z/tenant-b/toc.toc",
		}, slices.Collect(maps.Keys(bucket.Objects())))

		for _, tc := range []struct{ tenant, path string }{
			{"tenant-a", "indexes/a"},
			{"tenant-b", "indexes/b"},
		} {
			rows := readToC(context.Background(), t, bucket, TableOfContentsPath(tc.tenant, window))
			require.Len(t, rows, 1)
			require.Equal(t, tc.tenant, rows[0].Tenant, "a ToC must only hold its own tenant")
			require.Equal(t, tc.path, rows[0].Path)
		}
	})

	t.Run("returns the TimeWindow error and writes nothing when the entry is not valid", func(t *testing.T) {
		bucket := &countingBucket{Bucket: objstore.NewInMemBucket()}
		writer := newTableOfContentsWriter(t, bucket)

		err := writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{
			Path:      "indexes/a",
			StartTime: unixTime(10),
			EndTime:   unixTime(0).Add(MetastoreWindowSize),
		})
		require.ErrorContains(t, err, "spans more than one ToC window")
		require.Zero(t, bucket.Calls())
	})

	t.Run("leaves the ToC unchanged and reports already_applied when the ToC already holds the entry's path", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writer := newTableOfContentsWriter(t, bucket)
		entry := TableOfContentsEntry{Path: "indexes/a", StartTime: unixTime(10), EndTime: unixTime(20)}
		tocPath := TableOfContentsPath("tenant-a", unixTime(0))

		require.NoError(t, writer.WriteEntry(context.Background(), "tenant-a", entry))
		before := bucket.Objects()[tocPath]

		require.NoError(t, writer.WriteEntry(context.Background(), "tenant-a", entry))
		require.Equal(t, []tocRow{{Tenant: "tenant-a", Path: "indexes/a", StartUnix: 10, EndUnix: 20}}, readToC(context.Background(), t, bucket, tocPath))
		require.Equal(t, before, bucket.Objects()[tocPath], "WriteEntry must not rewrite the ToC")

		want := map[changeResult]uint64{changeWritten: 1, changeAlreadyApplied: 1, changeSuperseded: 0, changeFailed: 0, changeConflict: 0}
		require.Equal(t, want, sampleCounts(t, writer.metrics.writeAttemptSeconds, opWriteEntry))
		require.Equal(t, want, sampleCounts(t, writer.metrics.writeSeconds, opWriteEntry))
	})

	t.Run("leaves the ToC unchanged when the ToC holds the entry's path with another time range", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writer := newTableOfContentsWriter(t, bucket)
		tocPath := TableOfContentsPath("tenant-a", unixTime(0))

		require.NoError(t, writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{Path: "indexes/a", StartTime: unixTime(10), EndTime: unixTime(20)}))
		require.NoError(t, writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{Path: "indexes/a", StartTime: unixTime(10), EndTime: unixTime(30)}))

		require.Equal(t, []tocRow{{Tenant: "tenant-a", Path: "indexes/a", StartUnix: 10, EndUnix: 20}}, readToC(context.Background(), t, bucket, tocPath))
		require.Equal(t, map[changeResult]uint64{changeWritten: 1, changeAlreadyApplied: 1, changeSuperseded: 0, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opWriteEntry))
	})

	t.Run("keeps the run ID, run length, posting keys and shard layout of every entry when it adds an entry", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		tocPath := TableOfContentsPath("tenant-a", unixTime(0))

		keys, err := postings.NewKeyRange(
			postings.Key{Kind: postings.KindLabel, ColumnName: "app", LabelValue: "api"},
			postings.Key{Kind: postings.KindLabel, ColumnName: "env", LabelValue: "prod"},
		)
		require.NoError(t, err)
		buckets := indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(16))
		existing := indexpointers.IndexPointer{Path: "indexes/a", StartTs: unixTime(10).UTC(), EndTs: unixTime(20).UTC(), RunID: 3, RunLength: 2, PostingKeys: keys, ShardBuckets: buckets}
		uploadToCPointers(t, bucket, tocPath, "tenant-a", existing)

		writer := newTableOfContentsWriter(t, bucket)
		added := TableOfContentsEntry{Path: "indexes/b", StartTime: unixTime(20), EndTime: unixTime(30)}
		require.NoError(t, writer.WriteEntry(t.Context(), "tenant-a", added))

		require.ElementsMatch(t, []indexpointers.IndexPointer{
			existing,
			{Path: added.Path, StartTs: added.StartTime.UTC(), EndTs: added.EndTime.UTC()},
		}, readToCPointers(t, bucket, tocPath))
	})

	t.Run("skips the entry when its path is the last of more than one read batch of pointers", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		tocPath := TableOfContentsPath("tenant-a", unixTime(0))
		paths := make([]string, 300)
		for i := range paths {
			paths[i] = fmt.Sprintf("indexes/%03d", i)
		}
		uploadToC(t, inner, tocPath, "tenant-a", paths...)
		before := inner.Objects()[tocPath]

		writer := newTableOfContentsWriter(t, inner)
		err := writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{
			Path:      paths[len(paths)-1],
			StartTime: unixTime(10),
			EndTime:   unixTime(20),
		})
		require.NoError(t, err)
		require.Equal(t, before, inner.Objects()[tocPath])
	})

	t.Run("appends the entry once and reports already_applied when GetAndReplace writes the ToC and then returns an error", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		bucket := &failAfterWriteBucket{Bucket: inner}
		writer := newTableOfContentsWriter(t, bucket)
		tocPath := TableOfContentsPath("tenant-a", unixTime(0))

		err := writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{
			Path:      "indexes/a",
			StartTime: unixTime(10),
			EndTime:   unixTime(20),
		})
		require.NoError(t, err)
		require.Equal(t, 2, bucket.calls)
		require.Equal(t, []tocRow{{Tenant: "tenant-a", Path: "indexes/a", StartUnix: 10, EndUnix: 20}}, readToC(context.Background(), t, inner, tocPath))

		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 1, changeSuperseded: 0, changeFailed: 1, changeConflict: 0}, sampleCounts(t, writer.metrics.writeAttemptSeconds, opWriteEntry))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 1, changeSuperseded: 0, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opWriteEntry))
	})

	t.Run("keeps the row that another writer added between two attempts and adds the entry once", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		tocPath := TableOfContentsPath("tenant-a", unixTime(0))
		uploadToC(t, inner, tocPath, "tenant-a", "indexes/old")

		bucket := &conflictBucket{Bucket: inner, concurrentWrite: func() {
			uploadToC(t, inner, tocPath, "tenant-a", "indexes/old", "indexes/other")
		}}
		writer := newTableOfContentsWriter(t, bucket)

		err := writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{
			Path:      "indexes/a",
			StartTime: unixTime(10),
			EndTime:   unixTime(20),
		})
		require.NoError(t, err)
		require.Equal(t, 2, bucket.calls)
		require.Equal(t, []tocRow{
			{Tenant: "tenant-a", Path: "indexes/a", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenant-a", Path: "indexes/old", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenant-a", Path: "indexes/other", StartUnix: 10, EndUnix: 20},
		}, readToC(context.Background(), t, inner, tocPath))

		require.Equal(t, map[changeResult]uint64{changeWritten: 1, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 0, changeConflict: 1}, sampleCounts(t, writer.metrics.writeAttemptSeconds, opWriteEntry))
		require.Equal(t, map[changeResult]uint64{changeWritten: 1, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opWriteEntry))
	})

	t.Run("returns an error and reports failed after the last attempt when every conditional write conflicts", func(t *testing.T) {
		bucket := &failingBucket{Bucket: objstore.NewInMemBucket(), err: errConditionalWriteConflict}
		writer := newTableOfContentsWriterWithBackoff(t, bucket, 3)

		err := writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{
			Path:      "indexes/a",
			StartTime: unixTime(10),
			EndTime:   unixTime(20),
		})
		require.ErrorContains(t, err, "terminated after 3 retries")
		require.ErrorIs(t, err, errConditionalWriteConflict)
		require.Equal(t, 3, bucket.Calls())

		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 0, changeConflict: 3}, sampleCounts(t, writer.metrics.writeAttemptSeconds, opWriteEntry))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 1, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opWriteEntry))
	})

	t.Run("returns an error after the last attempt when every write fails", func(t *testing.T) {
		bucket := &failingBucket{Bucket: objstore.NewInMemBucket()}
		writer := newTableOfContentsWriterWithBackoff(t, bucket, 3)

		err := writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{
			Path:      "indexes/a",
			StartTime: unixTime(10),
			EndTime:   unixTime(20),
		})
		require.ErrorContains(t, err, "terminated after 3 retries")
		require.ErrorIs(t, err, errWriteFailed)
		require.Equal(t, 3, bucket.Calls())

		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 3, changeConflict: 0}, sampleCounts(t, writer.metrics.writeAttemptSeconds, opWriteEntry))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 1, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opWriteEntry))
	})

	t.Run("returns ErrConditionalWriteUnsupported without a retry when the bucket has no conditional writes", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		bucket := &unconditionalBucket{Bucket: inner}
		writer := newTableOfContentsWriterWithBackoff(t, bucket, 3)

		err := writer.WriteEntry(context.Background(), "tenant-a", TableOfContentsEntry{
			Path:      "indexes/a",
			StartTime: unixTime(10),
			EndTime:   unixTime(20),
		})
		require.ErrorIs(t, err, lokibucket.ErrConditionalWriteUnsupported)
		require.Equal(t, 1, bucket.calls)
		require.Empty(t, inner.Objects())

		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 1, changeConflict: 0}, sampleCounts(t, writer.metrics.writeAttemptSeconds, opWriteEntry))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 1, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opWriteEntry))
	})

	t.Run("writes every entry when tenants write concurrently", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writer := newTableOfContentsWriter(t, bucket)

		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				tenant := fmt.Sprintf("tenant-%d", i)
				for j := range 4 {
					assert.NoError(t, writer.WriteEntry(context.Background(), tenant, TableOfContentsEntry{
						Path:      fmt.Sprintf("indexes/%s/%d", tenant, j),
						StartTime: unixTime(10),
						EndTime:   unixTime(20),
					}))
				}
			})
		}
		wg.Wait()

		for i := range 8 {
			rows := readToC(context.Background(), t, bucket, TableOfContentsPath(fmt.Sprintf("tenant-%d", i), unixTime(0)))
			require.Len(t, rows, 4)
		}
	})

	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{
			name:  "returns an error without retrying and leaves the ToC unchanged when the ToC holds a section of another tenant",
			paths: []string{"indexes/b"},
		},
		{
			name:  "returns an error without retrying and leaves the ToC unchanged when a section of another tenant holds the entry's path",
			paths: []string{"indexes/a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := objstore.NewInMemBucket()
			tocPath := TableOfContentsPath("tenant-a", unixTime(0))
			uploadToC(t, inner, tocPath, "tenant-b", tc.paths...)
			before := readToC(context.Background(), t, inner, tocPath)

			bucket := &countingBucket{Bucket: inner}
			writer := newTableOfContentsWriter(t, bucket)

			// The timeout makes a regression that retries fail fast instead of
			// waiting through every retry.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := writer.WriteEntry(ctx, "tenant-a", TableOfContentsEntry{
				Path:      "indexes/a",
				StartTime: unixTime(10),
				EndTime:   unixTime(20),
			})
			require.ErrorIs(t, err, errUnrecoverable)
			require.NotErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, 1, bucket.Calls())
			require.Equal(t, before, readToC(context.Background(), t, inner, tocPath))

			want := map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 1, changeConflict: 0}
			require.Equal(t, want, sampleCounts(t, writer.metrics.writeAttemptSeconds, opWriteEntry))
			require.Equal(t, want, sampleCounts(t, writer.metrics.writeSeconds, opWriteEntry))
		})
	}
}

func TestTableOfContentsEntryTimeWindow(t *testing.T) {
	window := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	require.Equal(t, window, window.Truncate(MetastoreWindowSize))

	for _, tc := range []struct {
		name       string
		start, end time.Time
		wantWindow time.Time
		wantErr    string
	}{
		{
			name:       "returns the window that holds the entry",
			start:      window.Add(time.Hour),
			end:        window.Add(2 * time.Hour),
			wantWindow: window,
		},
		{
			name:       "returns the window that starts at the entry when the entry is zero-width on a window boundary",
			start:      window,
			end:        window,
			wantWindow: window,
		},
		{
			name:       "returns the window when the entry ends at the last instant of the window",
			start:      window.Add(time.Hour),
			end:        window.Add(MetastoreWindowSize - time.Nanosecond),
			wantWindow: window,
		},
		{
			name:       "returns the window in UTC when the entry times are in another time zone",
			start:      window.Add(time.Hour).In(time.FixedZone("UTC+5", 5*60*60)),
			end:        window.Add(2 * time.Hour).In(time.FixedZone("UTC+5", 5*60*60)),
			wantWindow: window,
		},
		{
			name:    "returns an error when the entry has no time range",
			wantErr: "not after the Unix epoch",
		},
		{
			name:    "returns an error when the entry starts at the Unix epoch",
			start:   unixTime(0),
			end:     unixTime(10),
			wantErr: "not after the Unix epoch",
		},
		{
			name:    "returns an error when the entry ends before it starts",
			start:   window.Add(2 * time.Hour),
			end:     window.Add(time.Hour),
			wantErr: "before its start",
		},
		{
			name:    "returns an error when the entry ends on the next window boundary",
			start:   window.Add(time.Hour),
			end:     window.Add(MetastoreWindowSize),
			wantErr: "spans more than one ToC window",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := TableOfContentsEntry{Path: "indexes/a", StartTime: tc.start, EndTime: tc.end}.TimeWindow()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorContains(t, err, "indexes/a")
				require.True(t, got.IsZero())
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantWindow, got)
			require.Equal(t, time.UTC, got.Location())
		})
	}
}

func TestRebuildToc(t *testing.T) {
	t.Run("returns a body that reports the number of bytes it holds", func(t *testing.T) {
		builder, err := indexobj.NewBuilder("test", DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)
		writer := newTableOfContentsWriter(t, objstore.NewInMemBucket())

		rebuilt, err := writer.rebuildToc(context.Background(), builder, nil, tocChange{
			add: runsOfOne([]TableOfContentsEntry{{Path: "testdata/other.obj", StartTime: unixTime(40), EndTime: unixTime(50)}}),
		})
		require.NoError(t, err)
		size, err := objstore.TryToGetSize(rebuilt)
		require.NoError(t, err)
		data, err := io.ReadAll(rebuilt)
		require.NoError(t, err)
		require.NoError(t, rebuilt.Close())
		require.Equal(t, int64(len(data)), size)
	})

	rebuild := func(t *testing.T, existing []byte, change tocChange) []byte {
		t.Helper()
		builder, err := indexobj.NewBuilder("test", DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)
		writer := newTableOfContentsWriter(t, objstore.NewInMemBucket())
		var existingReader io.Reader
		if existing != nil {
			existingReader = bytes.NewReader(existing)
		}
		rebuilt, err := writer.rebuildToc(context.Background(), builder, existingReader, change)
		require.NoError(t, err)
		data, err := io.ReadAll(rebuilt)
		require.NoError(t, err)
		require.NoError(t, rebuilt.Close())
		return data
	}
	revision := func(t *testing.T, toc []byte) uint64 {
		t.Helper()
		obj, err := decodeTableOfContents(toc)
		require.NoError(t, err)
		return obj.Revision()
	}
	entryA := runsOfOne([]TableOfContentsEntry{{Path: "testdata/a.obj", StartTime: unixTime(10), EndTime: unixTime(20)}})
	entryB := runsOfOne([]TableOfContentsEntry{{Path: "testdata/b.obj", StartTime: unixTime(30), EndTime: unixTime(40)}})

	t.Run("stores revision 0 in a new ToC", func(t *testing.T) {
		require.Zero(t, revision(t, rebuild(t, nil, tocChange{add: entryA})))
	})

	t.Run("stores the revision of the existing ToC plus one", func(t *testing.T) {
		first := rebuild(t, nil, tocChange{add: entryA})
		second := rebuild(t, first, tocChange{add: entryB})

		require.Equal(t, uint64(1), revision(t, second))
		require.Equal(t, uint64(2), revision(t, rebuild(t, second, tocChange{remove: map[string]struct{}{"testdata/b.obj": {}}})))
	})

	t.Run("writes different bytes when a change restores the entries of an earlier ToC", func(t *testing.T) {
		first := rebuild(t, nil, tocChange{add: entryA})
		added := rebuild(t, first, tocChange{add: entryB})
		restored := rebuild(t, added, tocChange{remove: map[string]struct{}{"testdata/b.obj": {}}})

		bkt := objstore.NewInMemBucket()
		require.NoError(t, bkt.Upload(t.Context(), "first", bytes.NewReader(first)))
		require.NoError(t, bkt.Upload(t.Context(), "restored", bytes.NewReader(restored)))
		require.Equal(t, readToC(t.Context(), t, bkt, "first"), readToC(t.Context(), t, bkt, "restored"))
		require.NotEqual(t, first, restored)
	})

	t.Run("keeps every pointer of the existing ToC and adds the new entry", func(t *testing.T) {
		tenantID := "test"
		builder, err := indexobj.NewBuilder(tenantID, DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)

		bucket := objstore.NewInMemBucket()
		writer := newTableOfContentsWriter(t, bucket)
		err = writer.WriteEntry(context.Background(), tenantID, TableOfContentsEntry{
			Path:      "testdata/metastore.obj",
			StartTime: unixTime(10),
			EndTime:   unixTime(30),
		})
		require.NoError(t, err)

		reader, err := bucket.Get(context.Background(), TableOfContentsPath(tenantID, unixTime(0)))
		require.NoError(t, err)
		defer reader.Close()

		rebuilt, err := writer.rebuildToc(context.Background(), builder, reader, tocChange{
			add: runsOfOne([]TableOfContentsEntry{{Path: "testdata/other.obj", StartTime: unixTime(40), EndTime: unixTime(50)}}),
		})
		require.NoError(t, err)
		out := objstore.NewInMemBucket()
		require.NoError(t, out.Upload(context.Background(), "toc", rebuilt))
		require.NoError(t, rebuilt.Close())
		require.ElementsMatch(t, []tocRow{
			{Tenant: tenantID, Path: "testdata/metastore.obj", StartUnix: 10, EndUnix: 30},
			{Tenant: tenantID, Path: "testdata/other.obj", StartUnix: 40, EndUnix: 50},
		}, readToC(context.Background(), t, out, "toc"))
	})

	t.Run("returns an error when the ToC holds a row that starts at the Unix epoch", func(t *testing.T) {
		source, err := indexobj.NewBuilder("test", DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)
		require.NoError(t, source.AppendIndexPointer(indexpointers.IndexPointer{Path: "indexes/a", StartTs: unixTime(0), EndTs: unixTime(10)}))
		obj, closer, err := source.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { _ = closer.Close() })
		reader, err := obj.Reader(context.Background())
		require.NoError(t, err)
		defer reader.Close()

		target, err := indexobj.NewBuilder("test", DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)
		writer := newTableOfContentsWriter(t, objstore.NewInMemBucket())
		_, err = writer.rebuildToc(context.Background(), target, reader, tocChange{
			add: runsOfOne([]TableOfContentsEntry{{Path: "indexes/b", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		})
		require.ErrorContains(t, err, "reading index pointers")
		require.ErrorContains(t, err, "nil or zero value for min_timestamp")
	})
}

func TestReplaceIndexPointers(t *testing.T) {
	t.Run("returns an error without retrying and leaves the ToC unchanged when the change removes only some index objects of a run", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := &countingBucket{Bucket: objstore.NewInMemBucket()}
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/run-a", 1), runPointer("idx/run-b", 1), runPointer("idx/other", 0))
		before := readRawToC(t.Context(), t, bucket, tocPath)
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/run-a", "idx/other"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/new", StartTime: unixTime(10), EndTime: unixTime(20)}}))
		require.ErrorIs(t, err, errPartialRun)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
		require.Equal(t, 1, bucket.Calls(), "the call must not retry")
	})

	t.Run("replaces every index object of a run and keeps the other runs", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/run-a", 1), runPointer("idx/run-b", 1), runPointer("idx/kept-a", 2), runPointer("idx/kept-b", 2))
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/run-a", "idx/run-b"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/new", StartTime: unixTime(10), EndTime: unixTime(20)}}))
		require.NoError(t, err)
		require.True(t, swapped)
		require.ElementsMatch(t, []indexpointers.IndexPointer{
			runPointer("idx/kept-a", 2),
			runPointer("idx/kept-b", 2),
			runPointer("idx/new", 0),
		}, readToCPointers(t, bucket, tocPath))
	})

	t.Run("gives each new run of several entries the next run ID above every run ID of the ToC and records its size", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old-a", 4), runPointer("idx/old-b", 4), runPointer("idx/kept-a", 2), runPointer("idx/kept-b", 2))
		writer := newTableOfContentsWriter(t, bucket)
		entry := func(path string) TableOfContentsEntry { return runEntry(t, path) }
		inRun := func(path string, runID indexpointers.RunID, size int32) indexpointers.IndexPointer {
			pointer := runPointer(path, runID)
			pointer.RunLength, pointer.PostingKeys = size, columnKeys(t, path)
			return pointer
		}
		single := runPointer("idx/single", 0)
		single.PostingKeys = columnKeys(t, "idx/single")

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/old-a", "idx/old-b"}, []IndexRunEntries{
			{entry("idx/first-a"), entry("idx/first-b")},
			{entry("idx/single")},
			{entry("idx/second-a"), entry("idx/second-b"), entry("idx/second-c")},
		})
		require.NoError(t, err)
		require.True(t, swapped)
		require.ElementsMatch(t, []indexpointers.IndexPointer{
			runPointer("idx/kept-a", 2),
			runPointer("idx/kept-b", 2),
			inRun("idx/first-a", 5, 2),
			inRun("idx/first-b", 5, 2),
			single,
			inRun("idx/second-a", 6, 3),
			inRun("idx/second-b", 6, 3),
			inRun("idx/second-c", 6, 3),
		}, readToCPointers(t, bucket, tocPath))
	})

	t.Run("records the posting keys and shard layout of each entry of a new run", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old", 0))
		writer := newTableOfContentsWriter(t, bucket)
		keyRange := func(low, high string) postings.KeyRange {
			keys, err := postings.NewKeyRange(
				postings.Key{Kind: postings.KindLabel, ColumnName: low},
				postings.Key{Kind: postings.KindLabel, ColumnName: high},
			)
			require.NoError(t, err)
			return keys
		}
		lowKeys, highKeys := keyRange("app", "env"), keyRange("job", "zone")
		buckets := indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(16))

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/old"}, []IndexRunEntries{{
			{Path: "idx/new-a", StartTime: unixTime(10), EndTime: unixTime(20), PostingKeys: lowKeys, ShardBuckets: buckets},
			{Path: "idx/new-b", StartTime: unixTime(10), EndTime: unixTime(20), PostingKeys: highKeys, ShardBuckets: buckets},
		}})
		require.NoError(t, err)
		require.True(t, swapped)
		want := func(path string, keys postings.KeyRange) indexpointers.IndexPointer {
			pointer := runPointer(path, 1)
			pointer.RunLength, pointer.PostingKeys, pointer.ShardBuckets = 2, keys, buckets
			return pointer
		}
		require.ElementsMatch(t, []indexpointers.IndexPointer{
			want("idx/new-a", lowKeys),
			want("idx/new-b", highKeys),
		}, readToCPointers(t, bucket, tocPath))
	})

	t.Run("returns false and leaves the ToC unchanged when the ToC already holds a new run and none of the old paths", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old", 0))
		writer := newTableOfContentsWriter(t, bucket)
		run := IndexRunEntries{runEntry(t, "idx/new-a"), runEntry(t, "idx/new-b")}
		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/old"}, []IndexRunEntries{run})
		require.NoError(t, err)
		require.True(t, swapped)
		before := readRawToC(t.Context(), t, bucket, tocPath)

		swapped, err = writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/old"}, []IndexRunEntries{run})
		require.NoError(t, err)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	t.Run("returns an error, leaves the ToC unchanged and reports superseded when the ToC holds the paths of a new run inside a larger run and none of the old paths", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/new-a", 4), runPointer("idx/new-b", 4), runPointer("idx/new-c", 4))
		before := readRawToC(t.Context(), t, bucket, tocPath)
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/old"}, []IndexRunEntries{{runEntry(t, "idx/new-a"), runEntry(t, "idx/new-b")}})
		require.ErrorIs(t, err, errChangeSuperseded)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	t.Run("returns an error, leaves the ToC unchanged and reports superseded when the ToC holds the paths of a new run as runs of one and none of the old paths", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/new-a", 0), runPointer("idx/new-b", 0))
		before := readRawToC(t.Context(), t, bucket, tocPath)
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/old"}, []IndexRunEntries{{runEntry(t, "idx/new-a"), runEntry(t, "idx/new-b")}})
		require.ErrorIs(t, err, errChangeSuperseded)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	// reusedRun is a new run of idx/new-a and idx/reused. idx/reused is also an
	// old path, as when a merge writes a copy of one of its sources.
	reusedRun := func(t *testing.T) []IndexRunEntries {
		t.Helper()
		return []IndexRunEntries{{runEntry(t, "idx/new-a"), runEntry(t, "idx/reused")}}
	}
	inReusedRun := func(t *testing.T, path string, runID indexpointers.RunID) indexpointers.IndexPointer {
		t.Helper()
		pointer := runPointer(path, runID)
		pointer.RunLength, pointer.PostingKeys = 2, columnKeys(t, path)
		return pointer
	}
	reusedOldPaths := []string{"idx/old", "idx/reused"}

	t.Run("moves an index object whose path is both old and new into the new run and removes the other old paths", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old", 1), runPointer("idx/reused", 1), runPointer("idx/kept", 0))
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, reusedRun(t))
		require.NoError(t, err)
		require.True(t, swapped)
		require.ElementsMatch(t, []indexpointers.IndexPointer{
			runPointer("idx/kept", 0),
			inReusedRun(t, "idx/new-a", 2),
			inReusedRun(t, "idx/reused", 2),
		}, readToCPointers(t, bucket, tocPath))
	})

	t.Run("returns false and leaves the ToC unchanged when it repeats a swap that moved a reused path", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old", 1), runPointer("idx/reused", 1))
		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, reusedRun(t))
		require.NoError(t, err)
		require.True(t, swapped)
		before := readRawToC(t.Context(), t, bucket, tocPath)

		swapped, err = writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, reusedRun(t))
		require.NoError(t, err)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	t.Run("applies a swap that moves a reused path once and returns false when the conditional write lands and then returns an error", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		inner := objstore.NewInMemBucket()
		uploadToCPointers(t, inner, tocPath, "tenantA", runPointer("idx/old", 1), runPointer("idx/reused", 1))
		bucket := &failAfterWriteBucket{Bucket: inner}
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, reusedRun(t))
		require.NoError(t, err)
		require.False(t, swapped)
		require.Equal(t, 2, bucket.calls)
		require.ElementsMatch(t, []indexpointers.IndexPointer{
			inReusedRun(t, "idx/new-a", 2),
			inReusedRun(t, "idx/reused", 2),
		}, readToCPointers(t, inner, tocPath))
	})

	t.Run("returns an error, leaves the ToC unchanged and reports superseded when another writer removed a reused path", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old", 0), runPointer("idx/other", 0))
		before := readRawToC(t.Context(), t, bucket, tocPath)
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, reusedRun(t))
		require.ErrorIs(t, err, errChangeSuperseded)
		require.ErrorContains(t, err, "1 of 2")
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	t.Run("returns an error, leaves the ToC unchanged and reports superseded when another writer removed the other old paths of a swap with a reused path", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/reused", 0), runPointer("idx/merged", 0))
		before := readRawToC(t.Context(), t, bucket, tocPath)
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, reusedRun(t))
		require.ErrorIs(t, err, errChangeSuperseded)
		require.ErrorContains(t, err, "1 of 2")
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	t.Run("moves index objects into a new run when every old path is reused, and returns false when it repeats the swap", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/new-a", 0), runPointer("idx/reused", 0))
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/new-a", "idx/reused"}, reusedRun(t))
		require.NoError(t, err)
		require.True(t, swapped)
		require.ElementsMatch(t, []indexpointers.IndexPointer{
			inReusedRun(t, "idx/new-a", 1),
			inReusedRun(t, "idx/reused", 1),
		}, readToCPointers(t, bucket, tocPath))
		before := readRawToC(t.Context(), t, bucket, tocPath)

		swapped, err = writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/new-a", "idx/reused"}, reusedRun(t))
		require.NoError(t, err)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	t.Run("writes a reused path of a new run of one entry with no run ID, removes the other old paths, and returns false when it repeats the swap", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old", 1), runPointer("idx/reused", 1))
		writer := newTableOfContentsWriter(t, bucket)
		newRuns := []IndexRunEntries{{runEntry(t, "idx/new-a")}, {runEntry(t, "idx/reused")}}

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, newRuns)
		require.NoError(t, err)
		require.True(t, swapped)
		single := func(path string) indexpointers.IndexPointer {
			pointer := runPointer(path, 0)
			pointer.PostingKeys = columnKeys(t, path)
			return pointer
		}
		require.ElementsMatch(t, []indexpointers.IndexPointer{single("idx/new-a"), single("idx/reused")}, readToCPointers(t, bucket, tocPath))
		before := readRawToC(t.Context(), t, bucket, tocPath)

		swapped, err = writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, newRuns)
		require.NoError(t, err)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	t.Run("splits a run into runs of one entry when every old path is reused, and returns false when it repeats the swap", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := objstore.NewInMemBucket()
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/a", 3), runPointer("idx/b", 3))
		writer := newTableOfContentsWriter(t, bucket)
		newRuns := []IndexRunEntries{{runEntry(t, "idx/a")}, {runEntry(t, "idx/b")}}

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/a", "idx/b"}, newRuns)
		require.NoError(t, err)
		require.True(t, swapped)
		for _, pointer := range readToCPointers(t, bucket, tocPath) {
			require.Zero(t, pointer.RunID, "pointer %s", pointer.Path)
		}
		before := readRawToC(t.Context(), t, bucket, tocPath)

		swapped, err = writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/a", "idx/b"}, newRuns)
		require.NoError(t, err)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
	})

	t.Run("returns an error without retrying and leaves the ToC unchanged when a reused path belongs to a run whose other index objects the swap keeps", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := &countingBucket{Bucket: objstore.NewInMemBucket()}
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old", 0), runPointer("idx/reused", 3), runPointer("idx/sibling", 3))
		before := readRawToC(t.Context(), t, bucket, tocPath)
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", reusedOldPaths, reusedRun(t))
		require.ErrorIs(t, err, errPartialRun)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
		require.Equal(t, 1, bucket.Calls(), "the call must not retry")
	})

	t.Run("returns an error without retrying and leaves the ToC unchanged when the ToC keeps the path of an entry of a new run", func(t *testing.T) {
		window := unixTime(0)
		tocPath := TableOfContentsPath("tenantA", window)
		bucket := &countingBucket{Bucket: objstore.NewInMemBucket()}
		uploadToCPointers(t, bucket, tocPath, "tenantA", runPointer("idx/old", 0), runPointer("idx/new-b", 0))
		before := readRawToC(t.Context(), t, bucket, tocPath)
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(t.Context(), window, "tenantA", []string{"idx/old"}, []IndexRunEntries{{runEntry(t, "idx/new-a"), runEntry(t, "idx/new-b")}})
		require.ErrorIs(t, err, errRunPathInToC)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(t.Context(), t, bucket, tocPath))
		require.Equal(t, 1, bucket.Calls(), "the call must not retry")
	})

	t.Run("replaces the old paths with the new entry and reports written", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-1", StartUnix: 30, EndUnix: 40},
			{Tenant: "tenantB", Path: "idx/b-0", StartUnix: 11, EndUnix: 21},
			{Tenant: "tenantB", Path: "idx/b-1", StartUnix: 31, EndUnix: 41},
		})

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0", "idx/a-1"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(100), EndTime: unixTime(110)}}),
		)
		require.NoError(t, err)
		require.True(t, swapped)
		require.Equal(t, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 100, EndUnix: 110},
			{Tenant: "tenantB", Path: "idx/b-0", StartUnix: 11, EndUnix: 21},
			{Tenant: "tenantB", Path: "idx/b-1", StartUnix: 31, EndUnix: 41},
		}, readWindowToCs(ctx, t, bucket, window))
		require.Equal(t, map[changeResult]uint64{changeWritten: 1, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("leaves the ToCs of the other tenants unchanged", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-1", StartUnix: 30, EndUnix: 40},
			{Tenant: "tenantA", Path: "idx/a-2", StartUnix: 50, EndUnix: 60},
			{Tenant: "tenantB", Path: "idx/b-0", StartUnix: 11, EndUnix: 21},
			{Tenant: "tenantB", Path: "idx/b-1", StartUnix: 31, EndUnix: 41},
			{Tenant: "tenantC", Path: "idx/c-0", StartUnix: 12, EndUnix: 22},
			{Tenant: "tenantC", Path: "idx/c-1", StartUnix: 32, EndUnix: 42},
		})
		otherRowsBefore := filterRows(readWindowToCs(ctx, t, bucket, window), "tenantB", "tenantC")

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0", "idx/a-1", "idx/a-2"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-merged", StartTime: unixTime(10), EndTime: unixTime(60)}}),
		)
		require.NoError(t, err)
		require.True(t, swapped)

		after := readWindowToCs(ctx, t, bucket, window)
		require.Equal(t, []tocRow{{Tenant: "tenantA", Path: "idx/a-merged", StartUnix: 10, EndUnix: 60}}, filterRows(after, "tenantA"))
		require.Equal(t, otherRowsBefore, filterRows(after, "tenantB", "tenantC"))
	})

	t.Run("returns an error, leaves the ToC unchanged byte for byte without retrying and reports superseded when the ToC lacks one of the old paths", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		inner := objstore.NewInMemBucket()
		seedToC(t, inner, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-1", StartUnix: 30, EndUnix: 40},
			{Tenant: "tenantA", Path: "idx/a-2", StartUnix: 50, EndUnix: 60},
		})
		tocPath := TableOfContentsPath("tenantA", window)
		before := readRawToC(ctx, t, inner, tocPath)

		var logs bytes.Buffer
		bucket := &countingBucket{Bucket: inner}
		writer := NewTableOfContentsWriter(
			bucket,
			DefaultTocWriterBackoffConfig,
			DefaultTocBuilderConfig,
			log.NewLogfmtLogger(&logs),
			NewTocWriterMetrics(prometheus.NewPedanticRegistry()),
			indexobj.NewBuilderMetrics(nil),
		)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0", "idx/a-gone-1", "idx/a-1", "idx/a-gone-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(40)}}),
		)
		require.ErrorIs(t, err, errChangeSuperseded)
		require.False(t, swapped)
		require.Equal(t, 1, bucket.Calls())
		require.Equal(t, before, readRawToC(ctx, t, inner, tocPath))
		require.Contains(t, logs.String(), "ToC is missing paths to remove: 2 of 4")

		want := map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 1, changeFailed: 0, changeConflict: 0}
		require.Equal(t, want, sampleCounts(t, writer.metrics.writeAttemptSeconds, opReplace))
		require.Equal(t, want, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("returns an error, leaves the ToC unchanged and reports superseded when the ToC holds one old path twice and lacks the other", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-1", StartUnix: 30, EndUnix: 40},
		})
		tocPath := TableOfContentsPath("tenantA", window)
		before := readRawToC(ctx, t, bucket, tocPath)

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0", "idx/a-gone"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		)
		require.ErrorIs(t, err, errChangeSuperseded)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(ctx, t, bucket, tocPath))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 1, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("removes every pointer of an old path that the ToC holds more than once and applies the swap when the ToC holds every old path", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-1", StartUnix: 30, EndUnix: 40},
			{Tenant: "tenantA", Path: "idx/a-2", StartUnix: 50, EndUnix: 60},
		})

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0", "idx/a-1"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(40)}}),
		)
		require.NoError(t, err)
		require.True(t, swapped)
		require.Equal(t, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-2", StartUnix: 50, EndUnix: 60},
			{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 10, EndUnix: 40},
		}, readWindowToCs(ctx, t, bucket, window))
		require.Equal(t, map[changeResult]uint64{changeWritten: 1, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("drops the repeated pointers of a kept path when it rewrites the ToC", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-1", StartUnix: 30, EndUnix: 40},
			{Tenant: "tenantA", Path: "idx/a-1", StartUnix: 30, EndUnix: 40},
		})

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		)
		require.NoError(t, err)
		require.True(t, swapped)
		require.Equal(t, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-1", StartUnix: 30, EndUnix: 40},
			{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 10, EndUnix: 20},
		}, readWindowToCs(ctx, t, bucket, window))
	})

	t.Run("adds a new entry once when the ToC already holds its path", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 10, EndUnix: 20},
		})

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		)
		require.NoError(t, err)
		require.True(t, swapped)
		require.Equal(t, []tocRow{{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 10, EndUnix: 20}}, readWindowToCs(ctx, t, bucket, window))
	})

	t.Run("adds a new entry once when newEntries repeats a path that the ToC does not hold", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20}})

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{
				{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)},
				{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)},
			}),
		)
		require.NoError(t, err)
		require.True(t, swapped)
		require.Equal(t, []tocRow{{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 10, EndUnix: 20}}, readWindowToCs(ctx, t, bucket, window))
	})

	t.Run("returns an error, leaves the ToC unchanged and reports superseded when the ToC holds none of the old paths", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-already-rolled-up", StartUnix: 10, EndUnix: 60},
			{Tenant: "tenantB", Path: "idx/b-0", StartUnix: 11, EndUnix: 21},
		})
		before := readWindowToCs(ctx, t, bucket, window)

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0", "idx/a-1"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(60)}}),
		)
		require.ErrorIs(t, err, errChangeSuperseded)
		require.False(t, swapped)
		require.Equal(t, before, readWindowToCs(ctx, t, bucket, window))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 1, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("returns false, leaves the ToC unchanged and reports already_applied when the ToC holds every new entry and none of the old paths", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-kept", StartUnix: 30, EndUnix: 40},
			{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 10, EndUnix: 20},
		})
		tocPath := TableOfContentsPath("tenantA", window)
		before := readRawToC(ctx, t, bucket, tocPath)

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0", "idx/a-1"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		)
		require.NoError(t, err)
		require.False(t, swapped)
		require.Equal(t, before, readRawToC(ctx, t, bucket, tocPath))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 1, changeSuperseded: 0, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("returns an error and reports superseded when the ToC holds some new entries and none of the old paths", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 10, EndUnix: 20}})
		before := readWindowToCs(ctx, t, bucket, window)

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{
				{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)},
				{Path: "idx/a-other", StartTime: unixTime(10), EndTime: unixTime(20)},
			}),
		)
		require.ErrorIs(t, err, errChangeSuperseded)
		require.False(t, swapped)
		require.Equal(t, before, readWindowToCs(ctx, t, bucket, window))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 1, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("returns an error, creates no ToC and reports superseded when the ToC does not exist", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		bucket := objstore.NewInMemBucket()

		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		)
		require.ErrorIs(t, err, errChangeSuperseded)
		require.False(t, swapped)

		exists, err := bucket.Exists(ctx, TableOfContentsPath("tenantA", window))
		require.NoError(t, err)
		require.False(t, exists)
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 0, changeSuperseded: 1, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("applies the swap once and returns false when the conditional write lands and then returns an error", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		inner := objstore.NewInMemBucket()
		seedToC(t, inner, window, []tocRow{{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20}})

		bucket := &failAfterWriteBucket{Bucket: inner}
		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		)
		require.NoError(t, err)
		require.False(t, swapped)
		require.Equal(t, 2, bucket.calls)
		require.Equal(t, []tocRow{{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 10, EndUnix: 20}}, readWindowToCs(ctx, t, inner, window))

		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 1, changeSuperseded: 0, changeFailed: 1, changeConflict: 0}, sampleCounts(t, writer.metrics.writeAttemptSeconds, opReplace))
		require.Equal(t, map[changeResult]uint64{changeWritten: 0, changeAlreadyApplied: 1, changeSuperseded: 0, changeFailed: 0, changeConflict: 0}, sampleCounts(t, writer.metrics.writeSeconds, opReplace))
	})

	t.Run("retries and applies the swap when the first conditional write conflicts", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		inner := objstore.NewInMemBucket()
		seedToC(t, inner, window, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20},
			{Tenant: "tenantB", Path: "idx/b-0", StartUnix: 11, EndUnix: 21},
		})

		bucket := &conflictBucket{Bucket: inner}
		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(100), EndTime: unixTime(110)}}),
		)
		require.NoError(t, err)
		require.True(t, swapped)
		require.Equal(t, 2, bucket.calls)
		require.Equal(t, []tocRow{
			{Tenant: "tenantA", Path: "idx/a-new", StartUnix: 100, EndUnix: 110},
			{Tenant: "tenantB", Path: "idx/b-0", StartUnix: 11, EndUnix: 21},
		}, readWindowToCs(ctx, t, inner, window))
		require.Equal(t, map[changeResult]uint64{changeWritten: 1, changeAlreadyApplied: 0, changeSuperseded: 0, changeFailed: 0, changeConflict: 1}, sampleCounts(t, writer.metrics.writeAttemptSeconds, opReplace))
	})

	t.Run("returns an error after the last attempt when every write fails", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		inner := objstore.NewInMemBucket()
		seedToC(t, inner, window, []tocRow{{Tenant: "tenantA", Path: "idx/a-0", StartUnix: 10, EndUnix: 20}})

		bucket := &failingBucket{Bucket: inner}
		writer := newTableOfContentsWriterWithBackoff(t, bucket, 3)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		)
		require.ErrorIs(t, err, errWriteFailed)
		require.False(t, swapped)
		require.Equal(t, 3, bucket.Calls())
	})

	t.Run("returns an error without retrying and leaves the ToC unchanged when the ToC holds a section of another tenant", func(t *testing.T) {
		ctx := context.Background()
		window := unixTime(0)
		inner := objstore.NewInMemBucket()
		tocPath := TableOfContentsPath("tenantA", window)
		uploadToC(t, inner, tocPath, "tenantB", "idx/a-0")
		before := readToC(ctx, t, inner, tocPath)

		bucket := &countingBucket{Bucket: inner}
		writer := newTableOfContentsWriter(t, bucket)
		swapped, err := writer.ReplaceIndexPointers(ctx, window, "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)}}),
		)
		require.ErrorIs(t, err, errUnrecoverable)
		require.False(t, swapped)
		require.Equal(t, 1, bucket.Calls())
		require.Equal(t, before, readToC(ctx, t, inner, tocPath))
	})

	for _, tc := range []struct {
		name       string
		oldPaths   []string
		newEntries []TableOfContentsEntry
		wantErr    string
	}{
		{
			name: "returns false without touching storage when oldPaths and newEntries are nil",
		},
		{
			name:       "returns false without touching storage when oldPaths and newEntries are empty",
			oldPaths:   []string{},
			newEntries: []TableOfContentsEntry{},
		},
		{
			name:       "returns an error without touching storage when oldPaths is empty",
			newEntries: []TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(100), EndTime: unixTime(110)}},
			wantErr:    "no old entries",
		},
		{
			name:     "returns an error without touching storage when newEntries is empty",
			oldPaths: []string{"idx/a-old"},
			wantErr:  "no new runs",
		},
		{
			name:       "returns the TimeWindow error without touching storage when a new entry is not valid",
			oldPaths:   []string{"idx/a-0"},
			newEntries: []TableOfContentsEntry{{Path: "idx/a-new", StartTime: unixTime(20), EndTime: unixTime(10)}},
			wantErr:    "ends at",
		},
		{
			name:     "returns an error without touching storage when a new entry is in the next window",
			oldPaths: []string{"idx/a-0"},
			newEntries: []TableOfContentsEntry{{
				Path:      "idx/a-new",
				StartTime: unixTime(0).Add(MetastoreWindowSize),
				EndTime:   unixTime(0).Add(MetastoreWindowSize + time.Hour),
			}},
			wantErr: "want window",
		},
		{
			name:     "returns an error without touching storage when a valid entry and an entry of another window are new",
			oldPaths: []string{"idx/a-0"},
			newEntries: []TableOfContentsEntry{
				{Path: "idx/a-new", StartTime: unixTime(10), EndTime: unixTime(20)},
				{Path: "idx/b-new", StartTime: unixTime(0).Add(MetastoreWindowSize), EndTime: unixTime(0).Add(MetastoreWindowSize + time.Hour)},
			},
			wantErr: "idx/b-new",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := &failingBucket{Bucket: objstore.NewInMemBucket()}
			writer := newTableOfContentsWriter(t, bucket)

			swapped, err := writer.ReplaceIndexPointers(context.Background(), unixTime(0), "tenantA", tc.oldPaths, runsOfOne(tc.newEntries))
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.False(t, swapped)
			require.Zero(t, bucket.Calls())
		})
	}

	entry := func(path string) TableOfContentsEntry { return runEntry(t, path) }
	for _, tc := range []struct {
		name    string
		newRuns []IndexRunEntries
		wantErr string
	}{
		{
			name:    "returns an error without touching storage when a new run is empty",
			newRuns: []IndexRunEntries{{entry("idx/a-new")}, {}},
			wantErr: "empty new run",
		},
		{
			name:    "returns an error without touching storage when a new run holds one path twice",
			newRuns: []IndexRunEntries{{entry("idx/a-new"), entry("idx/a-new")}},
			wantErr: "idx/a-new of a new run appears more than once",
		},
		{
			name: "returns an error without touching storage when the entries of a new run have different time ranges",
			newRuns: []IndexRunEntries{{
				entry("idx/a-new"),
				{Path: "idx/b-new", StartTime: unixTime(10), EndTime: unixTime(30), PostingKeys: columnKeys(t, "idx/b-new")},
			}},
			wantErr: "entry idx/b-new of a new run spans",
		},
		{
			name: "returns an error without touching storage when the entries of a new run start at different times",
			newRuns: []IndexRunEntries{{
				entry("idx/a-new"),
				{Path: "idx/b-new", StartTime: unixTime(5), EndTime: unixTime(20), PostingKeys: columnKeys(t, "idx/b-new")},
			}},
			wantErr: "entry idx/b-new of a new run spans",
		},
		{
			name: "returns an error without touching storage when an entry of a new run has no posting key bounds",
			newRuns: []IndexRunEntries{{
				entry("idx/a-new"),
				{Path: "idx/b-new", StartTime: unixTime(10), EndTime: unixTime(20)},
			}},
			wantErr: "entry idx/b-new of a new run has no posting key bounds",
		},
		{
			name:    "returns an error without touching storage when an entry of a new run has the path of another new run of one entry",
			newRuns: []IndexRunEntries{{entry("idx/a-new"), entry("idx/b-new")}, {entry("idx/b-new")}},
			wantErr: "idx/b-new of a new run appears more than once",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := &failingBucket{Bucket: objstore.NewInMemBucket()}
			writer := newTableOfContentsWriter(t, bucket)

			swapped, err := writer.ReplaceIndexPointers(context.Background(), unixTime(0), "tenantA", []string{"idx/a-0"}, tc.newRuns)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.False(t, swapped)
			require.Zero(t, bucket.Calls())
		})
	}

	t.Run("applies the swap when the new entry lies in a window that the call names with an unaligned time", func(t *testing.T) {
		window := unixTime(0).Add(MetastoreWindowSize)
		bucket := objstore.NewInMemBucket()
		seedToC(t, bucket, window, []tocRow{{Tenant: "tenantA", Path: "idx/a-0", StartUnix: window.Unix(), EndUnix: window.Unix()}})
		writer := newTableOfContentsWriter(t, bucket)

		swapped, err := writer.ReplaceIndexPointers(context.Background(), window.Add(time.Hour), "tenantA",
			[]string{"idx/a-0"},
			runsOfOne([]TableOfContentsEntry{{Path: "idx/a-new", StartTime: window.Add(time.Hour), EndTime: window.Add(2 * time.Hour)}}),
		)
		require.NoError(t, err)
		require.True(t, swapped)
		require.Equal(t, []tocRow{{Tenant: "tenantA", Path: "idx/a-new", StartUnix: window.Add(time.Hour).Unix(), EndUnix: window.Add(2 * time.Hour).Unix()}},
			readWindowToCs(context.Background(), t, bucket, window))
	})

	t.Run("keeps the watermarks when it replaces pointers", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		seedWatermarkToC(t, bucket, []string{"indexes/a", "indexes/b"}, []watermarks.Watermark{wm(0, 99), wm(1, 5)})
		writer := newTableOfContentsWriter(t, bucket)

		replaced, err := writer.ReplaceIndexPointers(ctx, unixTime(0), wmTenant, []string{"indexes/a", "indexes/b"}, runsOfOne([]TableOfContentsEntry{
			{Path: "indexes/merged", StartTime: unixTime(10), EndTime: unixTime(20)},
		}))
		require.NoError(t, err)
		require.True(t, replaced)

		require.Equal(t, []tocRow{{Tenant: wmTenant, Path: "indexes/merged", StartUnix: 10, EndUnix: 20}}, readToC(ctx, t, bucket, wmTocPath()))
		require.ElementsMatch(t, []watermarks.Watermark{wm(0, 99), wm(1, 5)}, readWatermarks(ctx, t, bucket, wmTocPath()))
	})

	t.Run("moves the watermarks section before the index pointers when it rewrites an old-order ToC", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		seedOldOrderToC(t, bucket, []string{"indexes/a"}, []watermarks.Watermark{wm(0, 99)})
		require.Equal(t, []string{"indexpointers", "watermarks"}, sectionKinds(ctx, t, bucket, wmTocPath()))
		writer := newTableOfContentsWriter(t, bucket)

		replaced, err := writer.ReplaceIndexPointers(ctx, unixTime(0), wmTenant, []string{"indexes/a"}, runsOfOne([]TableOfContentsEntry{
			{Path: "indexes/merged", StartTime: unixTime(10), EndTime: unixTime(20)},
		}))
		require.NoError(t, err)
		require.True(t, replaced)

		require.Equal(t, []string{"watermarks", "indexpointers"}, sectionKinds(ctx, t, bucket, wmTocPath()))
		require.Equal(t, []watermarks.Watermark{wm(0, 99)}, readWatermarks(ctx, t, bucket, wmTocPath()))
	})

	t.Run("writes nothing when another writer removed an old path and the ToC holds watermarks", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		seedWatermarkToC(t, bucket, []string{"indexes/a"}, []watermarks.Watermark{wm(0, 99)})
		before := readRawToC(ctx, t, bucket, wmTocPath())
		writer := newTableOfContentsWriter(t, bucket)

		replaced, err := writer.ReplaceIndexPointers(ctx, unixTime(0), wmTenant, []string{"indexes/gone"}, runsOfOne([]TableOfContentsEntry{
			{Path: "indexes/merged", StartTime: unixTime(10), EndTime: unixTime(20)},
		}))

		require.ErrorIs(t, err, errChangeSuperseded)
		require.False(t, replaced)
		require.Equal(t, before, readRawToC(ctx, t, bucket, wmTocPath()))
	})
}

// writeTimeRanges records path in the ToC of every tenant in timeRanges.
//
// WriteEntry accepts an entry of one window only, so writeTimeRanges writes
// one entry for each window that a time range overlaps, with the time range
// cut to that window. The dataobj-builder does the same: it splits objects by
// window before it indexes them.
func writeTimeRanges(ctx context.Context, w *TableOfContentsWriter, path string, timeRanges []dataobj.TimeRange) error {
	for _, tr := range timeRanges {
		for window := tr.MinTime.UTC().Truncate(MetastoreWindowSize); !window.After(tr.MaxTime); window = window.Add(MetastoreWindowSize) {
			start, end := tr.MinTime, tr.MaxTime
			if start.Before(window) {
				start = window
			}
			if lastInstant := window.Add(MetastoreWindowSize - time.Nanosecond); end.After(lastInstant) {
				end = lastInstant
			}
			if err := w.WriteEntry(ctx, tr.Tenant, TableOfContentsEntry{
				Path:      path,
				StartTime: start,
				EndTime:   end,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

var errWriteFailed = errors.New("write failed")

// countingBucket counts bucket.GetAndReplace calls. bucket.GetAndReplace
// calls Attributes once per call, so the bucket counts and passes through the
// Attributes calls.
type countingBucket struct {
	objstore.Bucket
	callsMu sync.Mutex
	calls   int
}

func (b *countingBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	b.callsMu.Lock()
	b.calls++
	b.callsMu.Unlock()
	return b.Bucket.Attributes(ctx, name)
}

func (b *countingBucket) Calls() int {
	b.callsMu.Lock()
	defer b.callsMu.Unlock()
	return b.calls
}

// failingBucket fails every bucket.GetAndReplace call before the read and the
// write. The calls return err, or errWriteFailed if err is nil.
// bucket.GetAndReplace calls Attributes once per call first, so the bucket
// fails and counts the Attributes calls.
type failingBucket struct {
	objstore.Bucket
	err     error
	callsMu sync.Mutex
	calls   int
}

func (b *failingBucket) Attributes(context.Context, string) (objstore.ObjectAttributes, error) {
	b.callsMu.Lock()
	defer b.callsMu.Unlock()
	b.calls++
	if b.err != nil {
		return objstore.ObjectAttributes{}, b.err
	}
	return objstore.ObjectAttributes{}, errWriteFailed
}

func (b *failingBucket) Calls() int {
	b.callsMu.Lock()
	defer b.callsMu.Unlock()
	return b.calls
}

// unconditionalBucket supports no conditional upload option.
// bucket.GetAndReplace checks the supported options once per call, so calls
// counts these calls.
//
// unconditionalBucket is not safe for concurrent use.
type unconditionalBucket struct {
	objstore.Bucket
	calls int
}

func (b *unconditionalBucket) SupportedObjectUploadOptions() []objstore.ObjectUploadOptionType {
	b.calls++
	return []objstore.ObjectUploadOptionType{objstore.ContentType}
}

// failAfterWriteBucket simulates a conditional write whose response is lost.
// The upload of the first bucket.GetAndReplace call writes the object and then
// returns an error. Later calls pass through. bucket.GetAndReplace calls
// Attributes once per call, so calls counts these calls.
type failAfterWriteBucket struct {
	objstore.Bucket
	calls int
}

func (b *failAfterWriteBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	b.calls++
	return b.Bucket.Attributes(ctx, name)
}

func (b *failAfterWriteBucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	err := b.Bucket.Upload(ctx, name, r, opts...)
	if err == nil && b.calls == 1 {
		return errors.New("response lost after the write")
	}
	return err
}

// errConditionalWriteConflict is the error that the S3 bucket returns when a
// conditional write loses to another writer.
var errConditionalWriteConflict = pkgerrors.Wrap(minio.ErrorResponse{Code: "PreconditionFailed", StatusCode: http.StatusPreconditionFailed}, "upload s3 object")

// conflictBucket simulates a conditional write that loses to another writer.
// The upload of the first bucket.GetAndReplace call runs concurrentWrite, if
// set, and returns errConditionalWriteConflict without a write. Later calls
// pass through. bucket.GetAndReplace calls Attributes once per call, so calls
// counts these calls.
type conflictBucket struct {
	objstore.Bucket
	concurrentWrite func()
	calls           int
}

func (b *conflictBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	b.calls++
	return b.Bucket.Attributes(ctx, name)
}

func (b *conflictBucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	if b.calls > 1 {
		return b.Bucket.Upload(ctx, name, r, opts...)
	}
	if b.concurrentWrite != nil {
		b.concurrentWrite()
	}
	return errConditionalWriteConflict
}

// sampleCounts returns the number of observations of vec for op and each
// change result except changeCancelled.
func sampleCounts(t *testing.T, vec *prometheus.HistogramVec, op tocOp) map[changeResult]uint64 {
	t.Helper()

	counts := make(map[changeResult]uint64)
	for _, result := range []changeResult{changeWritten, changeAlreadyApplied, changeSuperseded, changeFailed, changeConflict} {
		counts[result] = sampleCount(t, vec, op, result)
	}
	return counts
}

// sampleCount returns the number of observations of vec for op and result.
func sampleCount(t *testing.T, vec *prometheus.HistogramVec, op tocOp, result changeResult) uint64 {
	t.Helper()

	var m dto.Metric
	require.NoError(t, vec.WithLabelValues(string(op), string(result)).(prometheus.Metric).Write(&m))
	return m.GetHistogram().GetSampleCount()
}

func newTableOfContentsWriter(t *testing.T, bucket objstore.Bucket) *TableOfContentsWriter {
	t.Helper()

	return NewTableOfContentsWriter(
		bucket,
		DefaultTocWriterBackoffConfig,
		DefaultTocBuilderConfig,
		log.NewNopLogger(),
		NewTocWriterMetrics(prometheus.NewPedanticRegistry()),
		indexobj.NewBuilderMetrics(nil),
	)
}

// newTableOfContentsWriterWithBackoff returns a writer that makes at most
// attempts attempts, with a short backoff to keep tests fast.
func newTableOfContentsWriterWithBackoff(t *testing.T, bucket objstore.Bucket, attempts int) *TableOfContentsWriter {
	t.Helper()

	return NewTableOfContentsWriter(
		bucket,
		backoff.Config{MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond, MaxRetries: attempts},
		DefaultTocBuilderConfig,
		log.NewNopLogger(),
		NewTocWriterMetrics(prometheus.NewPedanticRegistry()),
		indexobj.NewBuilderMetrics(nil),
	)
}

func newInMemoryBucket(t *testing.T, tenant string, window time.Time, obj *dataobj.Object) objstore.Bucket {
	t.Helper()

	var (
		bucket = objstore.NewInMemBucket()
		path   = TableOfContentsPath(tenant, window)
	)

	if obj != nil && obj.Size() > 0 {
		reader, err := obj.Reader(t.Context())
		require.NoError(t, err)
		defer reader.Close()

		require.NoError(t, bucket.Upload(t.Context(), path, reader))
	}

	return bucket
}

func unixTime(sec int64) time.Time {
	return time.Unix(sec, 0).UTC()
}

// tocRow is a flattened (tenant, path, start, end) view of a ToC for assertion convenience.
type tocRow struct {
	Tenant    string
	Path      string
	StartUnix int64
	EndUnix   int64
}

// readRawToC returns the bytes of the ToC object at path.
func readRawToC(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string) []byte {
	t.Helper()
	raw, err := readTableOfContents(ctx, bucket, path)
	require.NoError(t, err)
	return raw
}

// readToC reads all index pointers from a ToC at the given path, flattened by
// tenant and sorted by tenant and path.
func readToC(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string) []tocRow {
	t.Helper()
	obj, err := OpenTableOfContents(ctx, bucket, path)
	require.NoError(t, err)

	var rows []tocRow
	var reader indexpointers.RowReader
	defer reader.Close()
	buf := make([]indexpointers.IndexPointer, 64)
	for _, section := range obj.Sections().Filter(indexpointers.CheckSection) {
		sec, err := indexpointers.Open(ctx, section)
		require.NoError(t, err)
		reader.Reset(sec)
		require.NoError(t, reader.Open(ctx))
		for {
			n, err := reader.Read(ctx, buf)
			for i := range n {
				rows = append(rows, tocRow{
					Tenant:    section.Tenant,
					Path:      buf[i].Path,
					StartUnix: buf[i].StartTs.UTC().Unix(),
					EndUnix:   buf[i].EndTs.UTC().Unix(),
				})
			}
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			if n == 0 {
				break
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Tenant != rows[j].Tenant {
			return rows[i].Tenant < rows[j].Tenant
		}
		return rows[i].Path < rows[j].Path
	})
	return rows
}

// readWindowToCs reads the ToCs of every tenant in the window, flattened by
// tenant.
func readWindowToCs(ctx context.Context, t *testing.T, bucket objstore.Bucket, window time.Time) []tocRow {
	t.Helper()
	tenants, err := ListTableOfContentsTenants(ctx, bucket, window)
	require.NoError(t, err)

	var rows []tocRow
	for _, tenant := range tenants {
		rows = append(rows, readToC(ctx, t, bucket, TableOfContentsPath(tenant, window))...)
	}
	return rows
}

// seedToC writes one ToC per tenant in the window with the given rows. It uses
// the builder and config of the production writer.
func seedToC(t *testing.T, bucket objstore.Bucket, window time.Time, rows []tocRow) {
	t.Helper()
	rowsByTenant := make(map[string][]tocRow)
	for _, r := range rows {
		rowsByTenant[r.Tenant] = append(rowsByTenant[r.Tenant], r)
	}

	for tenant, rows := range rowsByTenant {
		b, err := indexobj.NewBuilder(tenant, DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)
		for _, r := range rows {
			require.NoError(t, b.AppendIndexPointer(indexpointers.IndexPointer{Path: r.Path, StartTs: time.Unix(r.StartUnix, 0).UTC(), EndTs: time.Unix(r.EndUnix, 0).UTC()}))
		}
		obj, closer, err := b.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { _ = closer.Close() })
		reader, err := obj.Reader(t.Context())
		require.NoError(t, err)
		require.NoError(t, bucket.Upload(t.Context(), TableOfContentsPath(tenant, window), reader))
		require.NoError(t, reader.Close())
	}
}

// uploadToC writes a ToC to path that holds one section of tenant with the
// given index paths, each from 10 to 20 seconds after the Unix epoch. The
// tenant does not have to match the path.
func uploadToC(t *testing.T, bucket objstore.Bucket, path, tenant string, indexPaths ...string) {
	t.Helper()
	b, err := indexobj.NewBuilder(tenant, DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
	require.NoError(t, err)
	for _, indexPath := range indexPaths {
		require.NoError(t, b.AppendIndexPointer(indexpointers.IndexPointer{Path: indexPath, StartTs: unixTime(10), EndTs: unixTime(20)}))
	}
	obj, closer, err := b.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	reader, err := obj.Reader(t.Context())
	require.NoError(t, err)
	require.NoError(t, bucket.Upload(t.Context(), path, reader))
	require.NoError(t, reader.Close())
}

// runEntry returns the entry of an index object of a run at path, from 10 to
// 20 seconds after the Unix epoch. Its posting key bounds hold the one column
// named path.
func runEntry(t *testing.T, path string) TableOfContentsEntry {
	t.Helper()
	return TableOfContentsEntry{Path: path, StartTime: unixTime(10), EndTime: unixTime(20), PostingKeys: columnKeys(t, path)}
}

// columnKeys returns the posting key range of the label column column.
func columnKeys(t *testing.T, column string) postings.KeyRange {
	t.Helper()
	keys, err := postings.NewKeyRange(postings.Key{Kind: postings.KindLabel, ColumnName: column}, postings.Key{Kind: postings.KindLabel, ColumnName: column})
	require.NoError(t, err)
	return keys
}

// runsOfOne returns one run for each entry.
func runsOfOne(entries []TableOfContentsEntry) []IndexRunEntries {
	var runs []IndexRunEntries
	for _, entry := range entries {
		runs = append(runs, IndexRunEntries{entry})
	}
	return runs
}

// runPointer returns a pointer to the index object at path in the run runID,
// from 10 to 20 seconds after the Unix epoch.
func runPointer(path string, runID indexpointers.RunID) indexpointers.IndexPointer {
	return indexpointers.IndexPointer{Path: path, StartTs: unixTime(10).UTC(), EndTs: unixTime(20).UTC(), RunID: runID}
}

// uploadToCPointers writes a ToC to path that holds one section of tenant with
// the given pointers.
func uploadToCPointers(t *testing.T, bucket objstore.Bucket, path, tenant string, pointers ...indexpointers.IndexPointer) {
	t.Helper()
	b, err := indexobj.NewBuilder(tenant, DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
	require.NoError(t, err)
	for _, pointer := range pointers {
		require.NoError(t, b.AppendIndexPointer(pointer))
	}
	obj, closer, err := b.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	reader, err := obj.Reader(t.Context())
	require.NoError(t, err)
	require.NoError(t, bucket.Upload(t.Context(), path, reader))
	require.NoError(t, reader.Close())
}

// filterRows returns the rows of the given tenants.
func filterRows(rows []tocRow, tenants ...string) []tocRow {
	keep := make(map[string]struct{}, len(tenants))
	for _, t := range tenants {
		keep[t] = struct{}{}
	}
	out := make([]tocRow, 0, len(rows))
	for _, r := range rows {
		if _, ok := keep[r.Tenant]; ok {
			out = append(out, r)
		}
	}
	return out
}

// readToCPointers returns every index pointer of the ToC at path, with UTC
// timestamps.
func readToCPointers(t *testing.T, bucket objstore.Bucket, path string) []indexpointers.IndexPointer {
	t.Helper()
	obj, err := OpenTableOfContents(t.Context(), bucket, path)
	require.NoError(t, err)

	var got []indexpointers.IndexPointer
	require.NoError(t, forEachTocPointer(t.Context(), obj, func(p indexpointers.IndexPointer) error {
		p.StartTs, p.EndTs = p.StartTs.UTC(), p.EndTs.UTC()
		got = append(got, p)
		return nil
	}))
	return got
}

func TestForEachTocPointer(t *testing.T) {
	t.Run("reads the same pointers when the ToC has a watermarks section", func(t *testing.T) {
		pointers := []indexpointers.IndexPointer{
			{Path: "index/path-0", StartTs: time.Unix(10, 0).UTC(), EndTs: time.Unix(20, 0).UTC()},
			{Path: "index/path-1", StartTs: time.Unix(30, 0).UTC(), EndTs: time.Unix(40, 0).UTC()},
		}

		builder, err := indexobj.NewBuilder("tenant", DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)
		require.NoError(t, builder.AppendWatermark("topic", 3, 99))
		for _, p := range pointers {
			require.NoError(t, builder.AppendIndexPointer(p))
		}

		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		defer closer.Close()
		require.Equal(t, 1, obj.Sections().Count(watermarks.CheckSection))

		var got []indexpointers.IndexPointer
		require.NoError(t, forEachTocPointer(t.Context(), obj, func(p indexpointers.IndexPointer) error {
			p.StartTs, p.EndTs = p.StartTs.UTC(), p.EndTs.UTC()
			got = append(got, p)
			return nil
		}))
		require.Equal(t, pointers, got)
	})

	t.Run("reads no pointers when the ToC has only a watermarks section", func(t *testing.T) {
		builder, err := indexobj.NewBuilder("tenant", DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
		require.NoError(t, err)
		require.NoError(t, builder.AppendWatermark("topic", 3, 99))

		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		defer closer.Close()

		require.NoError(t, forEachTocPointer(t.Context(), obj, func(indexpointers.IndexPointer) error {
			t.Fatal("unexpected pointer")
			return nil
		}))
	})

	t.Run("returns every pointer path when the ToC holds watermarks", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		writer := newTableOfContentsWriter(t, bucket)
		require.NoError(t, writeWatermarkEntry(ctx, writer, "indexes/a", 0, 99, nil))
		require.NoError(t, writeWatermarkEntry(ctx, writer, "indexes/b", 1, 5, nil))

		obj, err := OpenTableOfContents(ctx, bucket, wmTocPath())
		require.NoError(t, err)
		var paths []string
		require.NoError(t, forEachTocPointer(ctx, obj, func(p indexpointers.IndexPointer) error {
			paths = append(paths, p.Path)
			return nil
		}))
		require.ElementsMatch(t, []string{"indexes/a", "indexes/b"}, paths)
	})
}

func TestRunLengthOf(t *testing.T) {
	t.Run("returns the number of entries of a run", func(t *testing.T) {
		length, err := runLengthOf(3)
		require.NoError(t, err)
		require.Equal(t, int32(3), length)
	})

	t.Run("returns an error when the run is empty", func(t *testing.T) {
		_, err := runLengthOf(0)
		require.ErrorContains(t, err, "empty new run")
	})

	t.Run("returns an error when the run has more entries than an int32 holds", func(t *testing.T) {
		if math.MaxInt == math.MaxInt32 {
			t.Skip("an int holds no value above math.MaxInt32 on this platform")
		}
		tooLong := int64(math.MaxInt32) + 1
		_, err := runLengthOf(int(tooLong))
		require.ErrorContains(t, err, "too long")
	})
}
