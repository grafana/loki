package metastore

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func TestObjectMetastore_Sections_CorruptIndexObject(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	original := objstore.NewInMemBucket()
	path := addIndexObject(t, original, sectionOf("object-a"))
	key := objectKeyOf(t, original, path)
	request := SectionsRequest{
		Start:    now.Add(-time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	t.Run("lists the section of the intact index object", func(t *testing.T) {
		m, _, _ := newTestMetastore(original)

		got, err := m.Sections(ctx, request)
		require.NoError(t, err)

		require.Len(t, got.Sections, 1)
	})

	t.Run("returns without a panic when any single byte of the index object is wrong", func(t *testing.T) {
		eachCorruptedByte(t, original, key, func(offset int, bucket objstore.Bucket) {
			m, _, _ := newTestMetastore(bucket)

			require.NotPanics(t, func() { _, _ = m.Sections(ctx, request) }, "byte %d", offset)
		})
	})

	t.Run("returns without a panic when any single byte of an index object with a shard layout is wrong and the request has a hash range", func(t *testing.T) {
		observation := func(objectPath string, bucket uint32) postings.LabelObservation {
			return postings.LabelObservation{
				ObjectPath: objectPath, SectionIndex: 0, ColumnName: "app", LabelValue: "foo",
				StreamID: 1, Time: postings.At(now), ShardBucket: bucket,
			}
		}
		sharded := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, sharded.Close()) })
		shardedPath := createIndexObject(ctx, t, sharded, []postings.LabelObservation{
			observation("obj-lower", 1), observation("obj-upper", 5),
		}, streams.NewLayout(streams.MustShardLayoutFromBuckets(8), nil))
		upperHalf := request
		upperHalf.StreamHashRange = &streams.HashRange{From: 1 << 63, To: math.MaxUint64}

		m, _, _ := newTestMetastore(sharded)
		intact, err := m.Sections(ctx, upperHalf)
		require.NoError(t, err)
		require.Equal(t, []string{"obj-upper"}, objectPathsOf(intact.Sections))

		eachCorruptedByte(t, sharded, objectKeyOf(t, sharded, shardedPath), func(offset int, bucket objstore.Bucket) {
			m, _, _ := newTestMetastore(bucket)

			require.NotPanics(t, func() { _, _ = m.Sections(ctx, upperHalf) }, "byte %d", offset)
		})
	})
}

func TestRunResolver_ResolveRun_CorruptIndexObject(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	fixture := newResolverFixture(t, indexpointers.NewShardBuckets(streams.DefaultShardLayout()), func(add func(path string, build func(b *indexobj.Builder))) {
		add("obj-1", func(b *indexobj.Builder) {
			observeLabelPostings(b, "obj-1", 0, 1, labels.FromStrings("app", "foo", "env", "prod"), now.Add(-time.Hour), 1)
			observeBloomPostings(t, b, "obj-1", 0, 1, now.Add(-time.Hour), "traceID", "abcd")
		})
	})
	request := SectionsRequest{
		Start:    now.Add(-3 * time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
		Predicates: []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "traceID", "abcd"),
		},
	}
	run := fixture.entries(ctx, t, request)[:1]
	original, ok := fixture.bucket.(*objstore.InMemBucket)
	require.True(t, ok)
	key := objectKeyOf(t, original, run[0].Path)

	t.Run("resolves the intact index object", func(t *testing.T) {
		got, err := fixture.resolver.ResolveRun(ctx, request, run)
		require.NoError(t, err)

		require.NotEmpty(t, got.Sections)
	})

	t.Run("returns without a panic when any single byte of the index object is wrong", func(t *testing.T) {
		eachCorruptedByte(t, original, key, func(offset int, bucket objstore.Bucket) {
			resolver := NewRunResolver(newTestObjectMetastore(bucket), RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20}}, log.NewNopLogger(), prometheus.NewRegistry())

			require.NotPanics(t, func() { _, _ = resolver.ResolveRun(ctx, request, run) }, "byte %d", offset)
		})
	})
}

// objectKeyOf returns the key of the object in bucket that belongs to the index object at path.
func objectKeyOf(t *testing.T, bucket *objstore.InMemBucket, path string) string {
	t.Helper()

	var key string
	for name := range bucket.Objects() {
		if strings.Contains(name, path) {
			key = name
		}
	}
	require.NotEmpty(t, key)
	return key
}

// eachCorruptedByte calls visit once for each byte of the object under key. It passes a copy of the
// bucket in which that byte has all its bits flipped.
func eachCorruptedByte(t *testing.T, original *objstore.InMemBucket, key string, visit func(offset int, bucket objstore.Bucket)) {
	t.Helper()

	objects := original.Objects()
	for offset := range objects[key] {
		corrupted := objstore.NewInMemBucket()
		for name, data := range objects {
			if name == key {
				data = bytes.Clone(data)
				data[offset] ^= 0xFF
			}
			require.NoError(t, corrupted.Upload(t.Context(), name, bytes.NewReader(data)))
		}
		visit(offset, corrupted)
	}
}
