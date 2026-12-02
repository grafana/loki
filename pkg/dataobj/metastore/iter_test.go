package metastore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/scalar"
	"github.com/grafana/dskit/user"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

const (
	iterTenant = "tenant-1"

	// iterBatchSize is the number of pointers that forEachIndexPointer reads at a
	// time. numPointers spans three batches.
	iterBatchSize = 1024
	numPointers   = 2500
)

func TestForEachIndexPointer(t *testing.T) {
	t.Run("returns every pointer of a section that spans several batches", func(t *testing.T) {
		want := newPointers(t, numPointers, func(int) bool { return false })
		obj := buildPointersObject(t, pointersSection{tenant: iterTenant, pointers: want})

		require.Equal(t, want, readAllPointers(t, obj))
	})

	t.Run("does not carry optional fields over from the previous batch", func(t *testing.T) {
		want := newPointers(t, numPointers, func(i int) bool { return i < iterBatchSize })
		obj := buildPointersObject(t, pointersSection{tenant: iterTenant, pointers: want})

		require.Equal(t, want, readAllPointers(t, obj))
	})

	t.Run("returns pointers that stay valid after the allocator reuses its memory", func(t *testing.T) {
		want := newPointers(t, numPointers, func(int) bool { return true })
		obj := buildPointersObject(t, pointersSection{tenant: iterTenant, pointers: want})

		require.Equal(t, want, readAllPointers(t, obj))
	})

	t.Run("returns only the pointers that overlap the time range, bounds included", func(t *testing.T) {
		all := newPointers(t, numPointers, func(int) bool { return false })
		obj := buildPointersObject(t, pointersSection{tenant: iterTenant, pointers: all})

		first, last := 49, 100
		got := readPointers(t, obj, iterTenant, all[first].EndTs.Unix(), all[last].StartTs.Unix())

		require.Equal(t, all[first:last+1], got)
	})

	t.Run("returns the pointers of every section of the tenant", func(t *testing.T) {
		all := newPointers(t, numPointers, func(i int) bool { return i%2 == 0 })
		obj := buildPointersObject(t,
			pointersSection{tenant: iterTenant, pointers: all[:1200]},
			pointersSection{tenant: iterTenant, pointers: all[1200:]},
		)

		require.Equal(t, all, readAllPointers(t, obj))
	})

	t.Run("skips the sections of other tenants", func(t *testing.T) {
		all := newPointers(t, numPointers, func(int) bool { return false })
		other := newPointers(t, 10, func(int) bool { return true })
		obj := buildPointersObject(t,
			pointersSection{tenant: "tenant-2", pointers: other},
			pointersSection{tenant: iterTenant, pointers: all},
		)

		require.Equal(t, all, readAllPointers(t, obj))
		require.Equal(t, other, readPointers(t, obj, "tenant-2", 0, 2*numPointers))
	})

	t.Run("returns an error and no pointer when the context has no tenant", func(t *testing.T) {
		obj := buildPointersObject(t, pointersSection{
			tenant:   iterTenant,
			pointers: newPointers(t, 10, func(int) bool { return false }),
		})

		var calls int
		err := forEachIndexPointer(t.Context(), obj, timestamp(0), timestamp(2*numPointers), func(indexpointers.IndexPointer) {
			calls++
		})
		require.EqualError(t, err, "extracting org ID: no org id")
		require.Zero(t, calls)
	})

	t.Run("returns the error of a read that fails", func(t *testing.T) {
		obj := buildPointersObject(t, pointersSection{
			tenant:   iterTenant,
			pointers: newPointers(t, numPointers, func(int) bool { return false }),
		})

		ctx, cancel := context.WithCancel(user.InjectOrgID(t.Context(), iterTenant))
		t.Cleanup(cancel)

		var calls int
		err := forEachIndexPointer(ctx, obj, timestamp(0), timestamp(2*numPointers), func(indexpointers.IndexPointer) {
			calls++
			cancel()
		})
		require.EqualError(t, err, "reading recordBatch: reading record batch: context canceled")
		require.GreaterOrEqual(t, calls, 1)
		require.LessOrEqual(t, calls, iterBatchSize)
	})
}

// newPointers returns count pointers with growing timestamps. A pointer has the
// optional fields when optional returns true for its index. The run ID and the
// posting keys depend on the index, so no two pointers share them.
func newPointers(t *testing.T, count int, optional func(i int) bool) []indexpointers.IndexPointer {
	t.Helper()

	buckets := indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(64))
	pointers := make([]indexpointers.IndexPointer, count)
	for i := range pointers {
		pointers[i] = indexpointers.IndexPointer{
			Path:    fmt.Sprintf("indexes/%05d", i),
			StartTs: time.Unix(int64(2*i), 0).UTC(),
			EndTs:   time.Unix(int64(2*i+1), 0).UTC(),
		}
		if !optional(i) {
			continue
		}

		keys, err := postings.NewKeyRange(
			postings.Key{Kind: postings.KindLabel, ColumnName: "app", LabelValue: fmt.Sprintf("a-%05d", i)},
			postings.Key{Kind: postings.KindLabel, ColumnName: "app", LabelValue: fmt.Sprintf("b-%05d", i)},
		)
		require.NoError(t, err)
		pointers[i].RunID = indexpointers.RunID(i + 1)
		pointers[i].RunLength = int32(i%3 + 1)
		pointers[i].ShardBuckets = buckets
		pointers[i].PostingKeys = keys
	}
	return pointers
}

// pointersSection is an index pointers section of a tenant.
type pointersSection struct {
	tenant   string
	pointers []indexpointers.IndexPointer
}

// buildPointersObject returns an object with one index pointers section for each
// of the sections, in order.
func buildPointersObject(t *testing.T, sections ...pointersSection) *dataobj.Object {
	t.Helper()

	objBuilder := dataobj.NewBuilder(nil)
	for _, section := range sections {
		builder := indexpointers.NewBuilder(nil, 1<<20, 0)
		builder.SetTenant(section.tenant)
		for _, pointer := range section.pointers {
			builder.Append(pointer)
		}
		require.NoError(t, objBuilder.Append(builder))
	}

	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })
	return obj
}

// readAllPointers returns the pointers of iterTenant that overlap the whole
// time span of newPointers.
func readAllPointers(t *testing.T, obj *dataobj.Object) []indexpointers.IndexPointer {
	t.Helper()

	return readPointers(t, obj, iterTenant, 0, 2*numPointers)
}

// readPointers returns the pointers that forEachIndexPointer reports for obj and
// tenant, between startSec and endSec. It sets their timestamps to UTC and keeps
// every pointer until the iteration ends.
func readPointers(t *testing.T, obj *dataobj.Object, tenant string, startSec, endSec int64) []indexpointers.IndexPointer {
	t.Helper()

	var got []indexpointers.IndexPointer
	ctx := user.InjectOrgID(t.Context(), tenant)
	err := forEachIndexPointer(ctx, obj, timestamp(startSec), timestamp(endSec), func(pointer indexpointers.IndexPointer) {
		pointer.StartTs = pointer.StartTs.UTC()
		pointer.EndTs = pointer.EndTs.UTC()
		got = append(got, pointer)
	})
	require.NoError(t, err)
	return got
}

func timestamp(sec int64) *scalar.Timestamp {
	return scalar.NewTimestampScalar(arrow.Timestamp(time.Unix(sec, 0).UnixNano()), &arrow.TimestampType{Unit: arrow.Nanosecond})
}
