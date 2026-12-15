package log

import (
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func TestUnsafeLabels_SafeCopy(t *testing.T) {
	t.Run("returns labels that do not change when the owner overwrites the memory", func(t *testing.T) {
		scratch := labels.NewScratchBuilder(0)
		var owned labels.Labels

		scratch.Add("app", "AAAA")
		scratch.Overwrite(&owned)
		got := UnsafeLabels{UnsafeData: owned}.SafeCopy()
		aliased := owned

		scratch.Reset()
		scratch.Add("app", "ZZZZ")
		scratch.Overwrite(&owned)

		require.Equal(t, `{app="ZZZZ"}`, aliased.String(), "the overwrite must change the memory that the copy was made from")
		require.Equal(t, `{app="AAAA"}`, got.String())
	})

	t.Run("returns empty labels for the zero value", func(t *testing.T) {
		require.True(t, UnsafeLabels{}.SafeCopy().IsEmpty())
	})
}
