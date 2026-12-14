package postings_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

func TestSection_BloomLayout(t *testing.T) {
	secs, closer := buildBloomReadModesSections(t)
	defer closer()

	var bloomSections, labelSections []postings.BloomLayout
	for _, sec := range secs {
		layout := sec.BloomLayout()
		if layout.BloomRows > 0 {
			bloomSections = append(bloomSections, layout)
		} else {
			labelSections = append(labelSections, layout)
		}
	}

	t.Run("counts the bloom rows and the filter pages of a bloom section", func(t *testing.T) {
		require.Len(t, bloomSections, 1)

		layout := bloomSections[0]
		require.Equal(t, int64(7), layout.BloomRows, "2 level rows, 3 trace_id rows and 2 rows with the filter that matches every value")
		require.Equal(t, int64(4), layout.FilterPages, "one page for the small filters, and one page for each large trace_id filter")
		require.Equal(t, int64(1), layout.NamePages)
		require.Greater(t, layout.FilterBytes, int64(3*200_000), "three trace_id filters of an estimated 200,000 values")
	})

	t.Run("reports no bloom row for a section of label rows", func(t *testing.T) {
		require.Len(t, labelSections, 1)
		require.Zero(t, labelSections[0].BloomRows)
		require.Equal(t, int64(1), labelSections[0].NamePages)
	})
}
