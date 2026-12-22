package deletion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func TestSweeper_Sweep(t *testing.T) {
	notADataObject := []byte("not a data object")
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * time.Hour)

	newSweeper := func(t *testing.T, bucket objstore.Bucket) *Sweeper {
		t.Helper()
		sweeper, err := NewSweeper(bucket, log.NewNopLogger())
		require.NoError(t, err)
		return sweeper
	}
	newLoggedSweeper := func(t *testing.T, bucket objstore.Bucket) (*Sweeper, *bytes.Buffer) {
		t.Helper()
		var logs bytes.Buffer
		sweeper, err := NewSweeper(bucket, log.NewLogfmtLogger(log.NewSyncWriter(&logs)))
		require.NoError(t, err)
		return sweeper, &logs
	}
	stale := now.Add(-MinSweepInterval)
	// storeAnyReachableIndex stores a reachable index object, so that the scan
	// finds a reachable object. Sweep fails when no scanned object is
	// reachable.
	storeAnyReachableIndex := func(t *testing.T, bucket fileBucket) {
		t.Helper()
		storeReachableIndex(t, bucket, "a", "indexes/tenants/a/ff/index", []string{"objects/tenants/a/ff/not-stored"}, old)
	}

	t.Run("stores only the scanned objects that the ToCs of the tenant cannot reach", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "objects/tenants/a/00/reachable", notADataObject, old)
		bucket.put(t, "objects/tenants/a/01/unreachable", notADataObject, old)
		storeReachableIndex(t, bucket, "a", "indexes/tenants/a/aa/index", []string{"objects/tenants/a/00/reachable"}, old)

		result, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepScanned, result.Outcome)
		require.Equal(t, FileList{Tenant: "a", CreatedAt: now, Paths: []string{"objects/tenants/a/01/unreachable"}}, readFileList(t, bucket, "a"))
	})

	t.Run("stores the list and logs the missing index objects when a ToC points to an index object that no longer exists", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "objects/tenants/a/00/reachable", notADataObject, old)
		bucket.put(t, "objects/tenants/a/01/only-in-expired-index", notADataObject, old)
		storeReachableIndex(t, bucket, "a", "indexes/tenants/a/aa/index", []string{"objects/tenants/a/00/reachable"}, old)
		storeReachableIndex(t, bucket, "a", "indexes/53/expired", []string{"objects/tenants/a/01/only-in-expired-index"}, old)
		require.NoError(t, bucket.Delete(t.Context(), "index/v0/indexes/53/expired"))
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepScanned, result.Outcome)
		require.Contains(t, logs.String(), "scanned=3 reachable=2 unreachable=1 missing_index_objects=1")
		require.Equal(t, []string{"objects/tenants/a/01/only-in-expired-index"}, readFileList(t, bucket, "a").Paths)
	})

	t.Run("returns the objects that are unreachable in both the stored list and the scan as sorted deletion candidates, counts them in the summary, and logs and deletes none", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "index/v0/indexes/tenants/a/00/orphan-index", notADataObject, old)
		bucket.put(t, "objects/tenants/a/00/reachable-now", notADataObject, old)
		bucket.put(t, "objects/tenants/a/01/orphan", notADataObject, old)
		bucket.put(t, "objects/tenants/a/02/new-orphan", notADataObject, old)
		storeReachableIndex(t, bucket, "a", "indexes/tenants/a/aa/index", []string{"objects/tenants/a/00/reachable-now"}, old)
		storeFileList(t, bucket, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{
			"index/v0/indexes/tenants/a/00/orphan-index",
			"objects/tenants/a/00/reachable-now",
			"objects/tenants/a/01/orphan",
			"objects/tenants/a/09/gone",
		}})
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepScanned, result.Outcome)
		require.Equal(t, []string{"index/v0/indexes/tenants/a/00/orphan-index", "objects/tenants/a/01/orphan"}, result.Candidates)
		require.Contains(t, logs.String(), `tenant=a msg="deletion sweep stored unreachable objects" scanned=5 reachable=2 unreachable=3 missing_index_objects=0 previous_list_created_at=`+stale.Format(time.RFC3339)+" previous_list_paths=4 candidates=2 log_objects=1 index_objects=1\n")
		require.NotContains(t, logs.String(), "deletion sweep candidate")
		requireExists(t, bucket, true, "index/v0/indexes/tenants/a/00/orphan-index", "objects/tenants/a/01/orphan", "objects/tenants/a/02/new-orphan")
		require.Equal(t, FileList{Tenant: "a", CreatedAt: now, Paths: []string{
			"index/v0/indexes/tenants/a/00/orphan-index",
			"objects/tenants/a/01/orphan",
			"objects/tenants/a/02/new-orphan",
		}}, readFileList(t, bucket, "a"))
	})

	t.Run("excludes reachable compacted log and index objects and keeps a compacted index that no ToC reaches", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "objects/tenants/a/aa/compacted-log", notADataObject, old)
		bucket.put(t, "index/v0/indexes/tenants/a/bb/orphan-index", notADataObject, old)
		storeReachableIndex(t, bucket, "a", "indexes/tenants/a/bb/index", []string{"objects/tenants/a/aa/compacted-log"}, old)

		_, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, []string{"index/v0/indexes/tenants/a/bb/orphan-index"}, readFileList(t, bucket, "a").Paths)
	})

	t.Run("counts every candidate in the summary when each kind has more than five", func(t *testing.T) {
		bucket := newFileBucket(t)
		storeAnyReachableIndex(t, bucket)
		var paths []string
		for i := range 8 {
			p := fmt.Sprintf("objects/tenants/a/aa/log-%d", i)
			bucket.put(t, p, notADataObject, old)
			paths = append(paths, p)
			p = fmt.Sprintf("index/v0/indexes/tenants/a/bb/index-%d", i)
			bucket.put(t, p, notADataObject, old)
			paths = append(paths, p)
		}
		slices.Sort(paths)
		storeFileList(t, bucket, FileList{Tenant: "a", CreatedAt: stale, Paths: paths})
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, paths, result.Candidates)
		require.Contains(t, logs.String(), "candidates=16 log_objects=8 index_objects=8\n")
		require.NotContains(t, logs.String(), "deletion sweep candidate")
	})

	t.Run("returns the write error and no deletion candidates when the list cannot be stored", func(t *testing.T) {
		files := newFileBucket(t)
		storeAnyReachableIndex(t, files)
		files.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storeFileList(t, files, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{"objects/tenants/a/00/orphan"}})
		bucket := &malformedOnReplaceBucket{fileBucket: files, listPath: FileList{Tenant: "a"}.Path()}
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.ErrorIs(t, err, ErrMalformedFileList)
		require.ErrorContains(t, err, "storing file list")
		require.Empty(t, result)
		require.NotContains(t, logs.String(), "candidates=")
		require.Equal(t, stale, readFileList(t, files, "a").CreatedAt)
	})

	t.Run("returns and logs no deletion candidates and says why when no list is stored", func(t *testing.T) {
		bucket := newFileBucket(t)
		storeAnyReachableIndex(t, bucket)
		bucket.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepScanned, result.Outcome)
		require.Empty(t, result.Candidates)
		require.Contains(t, logs.String(), `msg="deletion sweep stored unreachable objects" scanned=2 reachable=1 unreachable=1 missing_index_objects=0`+"\n")
		require.NotContains(t, logs.String(), "candidates=")
		require.Contains(t, logs.String(), "no file list is stored, so this list is the first")
		require.True(t, strings.HasPrefix(logs.String(), `level=info tenant=a msg="deletion sweep running"`+"\n"))
	})

	t.Run("returns no deletion candidates and logs zero counts when the stored list shares no object with the new list", func(t *testing.T) {
		bucket := newFileBucket(t)
		storeAnyReachableIndex(t, bucket)
		bucket.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storeFileList(t, bucket, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{"objects/tenants/a/09/gone"}})
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Empty(t, result.Candidates)
		require.Contains(t, logs.String(), "candidates=0 log_objects=0 index_objects=0\n")
		require.NotContains(t, logs.String(), "deletion sweep candidate")
	})

	t.Run("returns ErrMalformedFileList without a write when the stored list is malformed at the second read", func(t *testing.T) {
		files := newFileBucket(t)
		storeAnyReachableIndex(t, files)
		files.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storeFileList(t, files, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{"objects/tenants/a/00/orphan"}})
		bucket := &onFirstListingBucket{fileBucket: files, hook: func() { upload(t, files, fileListPath("a"), []byte("not gzip")) }}

		result, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.ErrorIs(t, err, ErrMalformedFileList)
		require.Empty(t, result)
		require.Equal(t, "not gzip", readRaw(t, files, fileListPath("a")))
	})

	t.Run("returns an error and stores no list when the tenant has recent objects but no ToC reaches any object", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		bucket.put(t, "index/v0/indexes/tenants/a/00/orphan-index", notADataObject, old)
		storeFileList(t, bucket, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{"objects/tenants/a/00/orphan"}})
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.Empty(t, result)
		require.ErrorContains(t, err, `no ToC of tenant "a" reaches any of the 2 scanned objects, and none of the 0 reachable objects is among them; 0 of the index objects that the ToCs point to do not exist; the newest scanned object is 2h0m0s old, less than 168h0m0s`)
		require.NotContains(t, logs.String(), "candidates=")
		require.Equal(t, stale, readFileList(t, bucket, "a").CreatedAt)
	})

	t.Run("returns an error and stores no list when the ToCs reach only objects outside the tenant directories and the tenant has recent objects", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storeReachableIndex(t, bucket, "a", "indexes/00/uncompacted-index", []string{"objects/00/uncompacted"}, old)

		_, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.ErrorContains(t, err, `no ToC of tenant "a" reaches any of the 1 scanned objects, and none of the 2 reachable objects is among them; 0 of the index objects that the ToCs point to do not exist; the newest scanned object is 2h0m0s old, less than 168h0m0s`)
		exists, err := bucket.Exists(t.Context(), fileListPath("a"))
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("returns an error that counts the missing index objects and stores no list when the ToCs point only to deleted index objects and the tenant has recent objects", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storeReachableIndex(t, bucket, "a", "indexes/53/expired", []string{"objects/53/expired-log"}, old)
		storeReachableIndex(t, bucket, "a", "indexes/54/expired", []string{"objects/54/expired-log"}, old)
		require.NoError(t, bucket.Delete(t.Context(), "index/v0/indexes/53/expired"))
		require.NoError(t, bucket.Delete(t.Context(), "index/v0/indexes/54/expired"))

		_, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.ErrorContains(t, err, `no ToC of tenant "a" reaches any of the 1 scanned objects, and none of the 2 reachable objects is among them; 2 of the index objects that the ToCs point to do not exist; the newest scanned object is 2h0m0s old, less than 168h0m0s`)
		requireExists(t, bucket, false, fileListPath("a"))
	})

	t.Run("returns an error and stores no list when no ToC reaches any object and the newest object is one second younger than MinAllUnreachableAge", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "objects/tenants/a/00/expired", notADataObject, now.Add(-2*MinAllUnreachableAge))
		bucket.put(t, "objects/tenants/a/01/almost-expired", notADataObject, now.Add(-MinAllUnreachableAge+time.Second))

		_, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.ErrorContains(t, err, "the newest scanned object is 167h59m59s old, less than 168h0m0s")
		requireExists(t, bucket, false, fileListPath("a"))
	})

	t.Run("stores every scanned object, logs why, and returns the candidates when no ToC reaches any object and the newest object is MinAllUnreachableAge old", func(t *testing.T) {
		bucket := newFileBucket(t)
		atMinAge := now.Add(-MinAllUnreachableAge)
		bucket.put(t, "index/v0/indexes/tenants/a/00/expired-toc-index", notADataObject, now.Add(-2*MinAllUnreachableAge))
		bucket.put(t, "objects/tenants/a/01/at-min-age", notADataObject, atMinAge)
		storeReachableIndex(t, bucket, "a", "indexes/53/expired", []string{"objects/53/expired-log"}, old)
		require.NoError(t, bucket.Delete(t.Context(), "index/v0/indexes/53/expired"))
		storeFileList(t, bucket, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{"objects/tenants/a/01/at-min-age"}})
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepScanned, result.Outcome)
		require.Equal(t, []string{"objects/tenants/a/01/at-min-age"}, result.Candidates)
		require.Equal(t, []string{"index/v0/indexes/tenants/a/00/expired-toc-index", "objects/tenants/a/01/at-min-age"}, readFileList(t, bucket, "a").Paths)
		require.Contains(t, logs.String(), `msg="deletion sweep found no reachable scanned object, and stores all of them because the newest is old enough" newest_modified=`+atMinAge.Format(time.RFC3339)+" min_age=168h0m0s\n")
		require.Contains(t, logs.String(), "scanned=2 reachable=0 unreachable=2 missing_index_objects=1")
	})

	t.Run("returns an error and stores no list when the ToCs cannot be read", func(t *testing.T) {
		bucket := newFileBucket(t)
		bucket.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		upload(t, bucket, "index/v0/"+metastore.TableOfContentsPath("a", now.Truncate(metastore.MetastoreWindowSize)), notADataObject)

		_, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.ErrorContains(t, err, "finding reachable objects")
		exists, err := bucket.Exists(t.Context(), fileListPath("a"))
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("returns SweepSuperseded and no deletion candidates when a concurrent sweep stores its list first", func(t *testing.T) {
		files := newFileBucket(t)
		storeAnyReachableIndex(t, files)
		files.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storeFileList(t, files, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{"objects/tenants/a/00/orphan"}})
		newer := FileList{Tenant: "a", CreatedAt: now.Add(time.Minute), Paths: []string{"objects/tenants/a/00/newer"}}
		bucket := &conflictBucket{Bucket: files, conflicts: 1, concurrentWrite: func() { storeFileList(t, files, newer) }}
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepSuperseded, result.Outcome)
		require.Empty(t, result.Candidates)
		require.NotContains(t, logs.String(), "candidates=")
		require.Equal(t, newer, readFileList(t, files, "a"))
	})

	t.Run("returns SweepSuperseded and no deletion candidates without a write when the stored list changes during the scan", func(t *testing.T) {
		files := newFileBucket(t)
		storeAnyReachableIndex(t, files)
		files.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storeFileList(t, files, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{"objects/tenants/a/00/orphan"}})
		replacement := FileList{Tenant: "a", CreatedAt: now.Add(-time.Minute), Paths: []string{"objects/tenants/a/00/replacement"}}
		bucket := &onFirstListingBucket{fileBucket: files, hook: func() { storeFileList(t, files, replacement) }}
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepSuperseded, result.Outcome)
		require.Empty(t, result.Candidates)
		require.NotContains(t, logs.String(), "candidates=")
		require.Equal(t, replacement, readFileList(t, files, "a"))
	})

	t.Run("returns SweepSuperseded and no deletion candidates without a write when the stored list is removed during the scan", func(t *testing.T) {
		files := newFileBucket(t)
		storeAnyReachableIndex(t, files)
		files.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storeFileList(t, files, FileList{Tenant: "a", CreatedAt: stale, Paths: []string{"objects/tenants/a/00/orphan"}})
		bucket := &onFirstListingBucket{fileBucket: files, hook: func() { require.NoError(t, files.Delete(t.Context(), fileListPath("a"))) }}
		sweeper, logs := newLoggedSweeper(t, bucket)

		result, err := sweeper.Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepSuperseded, result.Outcome)
		require.Empty(t, result.Candidates)
		require.NotContains(t, logs.String(), "candidates=")
		exists, err := files.Exists(t.Context(), fileListPath("a"))
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("returns an error, logs an error, and stores no list when the stored paths are malformed", func(t *testing.T) {
		bucket := newFileBucket(t)
		storeAnyReachableIndex(t, bucket)
		bucket.put(t, "objects/tenants/a/00/orphan", notADataObject, old)
		storedData := gzipText(t, `{"version":2,"tenant":"a","created_at":"`+stale.Format(time.RFC3339)+`"}`+"\n"+`not json`+"\n")
		upload(t, bucket, fileListPath("a"), storedData)

		sweeper, logs := newLoggedSweeper(t, bucket)

		_, err := sweeper.Sweep(t.Context(), "a", now)
		require.ErrorIs(t, err, ErrMalformedFileList)
		require.Contains(t, logs.String(), `level=error tenant=a msg="deletion sweep cannot continue: stored file list is malformed, repair or delete it"`)
		require.Equal(t, string(storedData), readRaw(t, bucket, fileListPath("a")))
	})

	t.Run("skips the scan and keeps the stored list when it is newer than MinSweepInterval", func(t *testing.T) {
		files := newFileBucket(t)
		files.put(t, "objects/tenants/a/00/single-a", notADataObject, old)
		stored := FileList{Tenant: "a", CreatedAt: now.Add(-MinSweepInterval + time.Second), Paths: []string{"objects/tenants/a/00/stored"}}
		storeFileList(t, files, stored)
		bucket := &failingIterBucket{listRecordingBucket: listRecordingBucket{fileBucket: files}}

		result, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepSkipped, result.Outcome)
		require.Empty(t, result.Candidates)
		require.Empty(t, bucket.dirs)
		require.Equal(t, stored, readFileList(t, files, "a"))
	})

	t.Run("scans and replaces a stored list that is MinSweepInterval old", func(t *testing.T) {
		bucket := newFileBucket(t)
		storeAnyReachableIndex(t, bucket)
		bucket.put(t, "objects/tenants/a/00/single-a", notADataObject, old)
		storeFileList(t, bucket, FileList{Tenant: "a", CreatedAt: now.Add(-MinSweepInterval)})

		result, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.NoError(t, err)
		require.Equal(t, SweepScanned, result.Outcome)
		require.Equal(t, FileList{Tenant: "a", CreatedAt: now, Paths: []string{"objects/tenants/a/00/single-a"}}, readFileList(t, bucket, "a"))
	})

	t.Run("returns ErrMalformedFileList without a scan and keeps a stored version 1 list", func(t *testing.T) {
		files := newFileBucket(t)
		stored := gzipText(t, `{"version":1,"tenant":"a","created_at":"`+stale.Format(time.RFC3339)+`"}`+"\n"+`{"path":"objects/tenants/a/00/x"}`+"\n")
		upload(t, files, fileListPath("a"), stored)
		bucket := &listRecordingBucket{fileBucket: files}

		_, err := newSweeper(t, bucket).Sweep(t.Context(), "a", now)
		require.ErrorIs(t, err, ErrMalformedFileList)
		require.Empty(t, bucket.dirs)
		require.Equal(t, string(stored), readRaw(t, files, fileListPath("a")))
	})

	t.Run("returns ErrMalformedFileList without a scan, logs an error, and keeps a malformed stored list", func(t *testing.T) {
		files := newFileBucket(t)
		upload(t, files, fileListPath("a"), []byte("not gzip"))
		bucket := &listRecordingBucket{fileBucket: files}
		sweeper, logs := newLoggedSweeper(t, bucket)

		_, err := sweeper.Sweep(t.Context(), "a", now)
		require.ErrorIs(t, err, ErrMalformedFileList)
		require.Empty(t, bucket.dirs)
		require.Contains(t, logs.String(), `level=error tenant=a msg="deletion sweep cannot continue: stored file list is malformed, repair or delete it" path=deletion/a/files.jsonl.gz`)
		require.Equal(t, "not gzip", readRaw(t, files, fileListPath("a")))
	})
}

func TestListTenants(t *testing.T) {
	t.Run("returns the tenants of the log and index tenant directories", func(t *testing.T) {
		bucket := newFileBucket(t)
		upload(t, bucket, "objects/tenants/a/aa/compacted", []byte("x"))
		upload(t, bucket, "objects/tenants/b/aa/compacted", []byte("x"))
		upload(t, bucket, "index/v0/indexes/tenants/b/bb/compacted", []byte("x"))
		upload(t, bucket, "index/v0/indexes/tenants/c/bb/compacted", []byte("x"))
		upload(t, bucket, "objects/00/uncompacted", []byte("x"))
		upload(t, bucket, "objects/tenants/stray-file", []byte("x"))

		tenants, err := ListTenants(t.Context(), bucket, log.NewNopLogger())
		require.NoError(t, err)
		require.Equal(t, map[string]struct{}{"a": {}, "b": {}, "c": {}}, tenants)
	})

	t.Run("skips a directory name that is not a valid tenant", func(t *testing.T) {
		bucket := newFileBucket(t)
		upload(t, bucket, "objects/tenants/a/aa/compacted", []byte("x"))
		upload(t, bucket, "objects/tenants/not a tenant/aa/compacted", []byte("x"))

		tenants, err := ListTenants(t.Context(), bucket, log.NewNopLogger())
		require.NoError(t, err)
		require.Equal(t, map[string]struct{}{"a": {}}, tenants)
	})

	t.Run("returns no tenants when no tenant directory exists", func(t *testing.T) {
		tenants, err := ListTenants(t.Context(), newFileBucket(t), log.NewNopLogger())
		require.NoError(t, err)
		require.Empty(t, tenants)
	})
}

// requireExists checks that each of paths exists in bucket if want is true,
// or does not exist if want is false.
func requireExists(t *testing.T, bucket objstore.BucketReader, want bool, paths ...string) {
	t.Helper()
	for _, p := range paths {
		exists, err := bucket.Exists(t.Context(), p)
		require.NoError(t, err)
		require.Equal(t, want, exists, p)
	}
}

// storeReachableIndex stores an index object of tenant at indexPath in the
// index storage of bucket, with a stats section that references logPaths. It
// adds the index object to the ToC of tenant, so that the index object and
// logPaths are reachable. The index object was last modified at modified.
func storeReachableIndex(t *testing.T, bucket fileBucket, tenant, indexPath string, logPaths []string, modified time.Time) {
	t.Helper()
	builder, err := indexobj.NewBuilder(tenant, metastore.DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
	require.NoError(t, err)
	require.NoError(t, builder.SetLayout(streams.NewLayout(streams.DefaultShardLayout(), nil)))
	for _, p := range logPaths {
		require.NoError(t, builder.AppendStat(p, 0, 0, nil, modified, modified, 1, 1))
	}
	obj, closer, err := builder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })
	r, err := obj.Reader(t.Context())
	require.NoError(t, err)
	defer r.Close()
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	bucket.put(t, metastore.IndexStoragePrefix+"/"+indexPath, data, modified)

	toc := metastore.NewTableOfContentsWriter(metastore.NewIndexBucket(bucket), metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	require.NoError(t, toc.WriteEntry(t.Context(), tenant, metastore.TableOfContentsEntry{
		Path:      indexPath,
		StartTime: modified,
		EndTime:   modified.Add(time.Minute),
	}))
}

// malformedOnReplaceBucket gives bucket.GetAndReplace a stored object at
// listPath that is not a file list, so that every write of a file list fails.
//
// bucket.GetAndReplace reads the object version before the object. The
// bucket returns the malformed object only from a Get of listPath that follows
// an Attributes call of listPath. Other reads of the list get the stored list.
//
// malformedOnReplaceBucket is not safe for concurrent use.
type malformedOnReplaceBucket struct {
	fileBucket
	listPath  string
	replacing bool
}

func (b *malformedOnReplaceBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	b.replacing = name == b.listPath
	return b.fileBucket.Attributes(ctx, name)
}

func (b *malformedOnReplaceBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	if name == b.listPath && b.replacing {
		b.replacing = false
		return io.NopCloser(strings.NewReader("not gzip")), nil
	}
	return b.fileBucket.Get(ctx, name)
}

// failingIterBucket fails every Iter call, which the ToC walk uses to list
// the ToC windows. A sweep that skips its scan must not list them.
type failingIterBucket struct {
	listRecordingBucket
}

func (failingIterBucket) Iter(context.Context, string, func(string) error, ...objstore.IterOption) error {
	return errors.New("iter failed")
}

// onFirstListingBucket runs hook before its first IterWithAttributes call,
// which is during the scan of a sweep.
type onFirstListingBucket struct {
	fileBucket
	hook func()
	once sync.Once
}

func (b *onFirstListingBucket) IterWithAttributes(ctx context.Context, dir string, f func(objstore.IterObjectAttributes) error, options ...objstore.IterOption) error {
	b.once.Do(b.hook)
	return b.fileBucket.IterWithAttributes(ctx, dir, f, options...)
}
