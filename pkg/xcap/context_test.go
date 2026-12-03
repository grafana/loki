package xcap

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContextWithoutCapture(t *testing.T) {
	pagesScanned := NewStatisticInt64("pages.scanned", AggregationTypeSum)

	t.Run("returns a context without the capture but with the region of the parent", func(t *testing.T) {
		ctx, _ := NewCapture(t.Context(), nil)
		ctx, parent := StartRegion(ctx, "parent")

		detached := ContextWithoutCapture(ctx)
		require.Nil(t, CaptureFromContext(detached))
		require.Same(t, parent, RegionFromContext(detached))
	})

	t.Run("records the observations of started regions in the parent region and adds no region to the capture", func(t *testing.T) {
		ctx, capture := NewCapture(t.Context(), nil)
		ctx, parent := StartRegion(ctx, "parent")

		detached, region := StartRegion(ContextWithoutCapture(ctx), "child")
		require.Nil(t, region)
		RegionFromContext(detached).Record(pagesScanned.Observe(2))

		require.Equal(t, []*Region{parent}, capture.Regions())
		require.Equal(t, int64(2), parent.Int64Value(pagesScanned))
	})
}
