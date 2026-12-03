package xcap

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContextWithoutCapture(t *testing.T) {
	pagesScanned := NewStatisticInt64("pages.scanned", AggregationTypeSum)

	t.Run("returns a context without the capture and the region of the parent", func(t *testing.T) {
		ctx, _ := NewCapture(t.Context(), nil)
		ctx, _ = StartRegion(ctx, "parent")

		detached := ContextWithoutCapture(ctx)
		require.Nil(t, CaptureFromContext(detached))
		require.Nil(t, RegionFromContext(detached))
	})

	t.Run("adds no region to the parent capture when work starts regions", func(t *testing.T) {
		ctx, capture := NewCapture(t.Context(), nil)
		ctx, _ = StartRegion(ctx, "parent")

		detached, region := StartRegion(ContextWithoutCapture(ctx), "child")
		require.Nil(t, region)
		RegionFromContext(detached).Record(pagesScanned.Observe(1))

		require.Len(t, capture.Regions(), 1)
		require.Nil(t, capture.Value(pagesScanned))
	})
}
