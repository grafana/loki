package bucket

import (
	"fmt"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
)

func TestNewPrefixedBucket(t *testing.T) {
	for _, prefix := range []string{"data", "/data/", "data/index", ""} {
		t.Run(fmt.Sprintf("writes the same object name as objstore.NewPrefixedBucket for prefix %q", prefix), func(t *testing.T) {
			want := objstore.NewInMemBucket()
			require.NoError(t, objstore.NewPrefixedBucket(want, prefix).Upload(t.Context(), "obj", strings.NewReader("x")))
			got := objstore.NewInMemBucket()
			instrumented := objstore.WrapWithMetrics(got, prometheus.NewRegistry(), "test")

			require.NoError(t, NewPrefixedBucket(instrumented, prefix).Upload(t.Context(), "obj", strings.NewReader("x")))
			require.Equal(t, keys(want), keys(got))
		})
	}

	t.Run("returns an instrumented bucket when the wrapped bucket is instrumented", func(t *testing.T) {
		bkt := NewPrefixedBucket(objstore.WrapWithMetrics(objstore.NewInMemBucket(), prometheus.NewRegistry(), "test"), "data")

		_, ok := bkt.(objstore.InstrumentedBucket)
		require.True(t, ok)
	})

	t.Run("returns a bucket that is not instrumented when the wrapped bucket is not instrumented", func(t *testing.T) {
		bkt := NewPrefixedBucket(objstore.NewInMemBucket(), "data")

		_, ok := bkt.(objstore.InstrumentedBucket)
		require.False(t, ok)
	})

	t.Run("keeps the prefix in the bucket that WithExpectedErrs returns", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		bkt := NewPrefixedBucket(objstore.WrapWithMetrics(inner, prometheus.NewRegistry(), "test"), "data")

		withExpected := bkt.(objstore.InstrumentedBucket).WithExpectedErrs(func(error) bool { return true })
		require.NoError(t, withExpected.Upload(t.Context(), "obj", strings.NewReader("x")))
		require.Equal(t, []string{"data/obj"}, keys(inner))
	})
}

func keys(bkt *objstore.InMemBucket) []string {
	var names []string
	for name := range bkt.Objects() {
		names = append(names, name)
	}
	return names
}
