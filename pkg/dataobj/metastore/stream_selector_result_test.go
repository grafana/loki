package metastore

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

func TestSelectorResult_SectionStreamsInTimeWindow(t *testing.T) {
	section := postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}

	for _, test := range []struct {
		name   string
		window requestTimeWindow
	}{
		{
			name:   "returns streams that do not share memory with the result when the window is bounded",
			window: newRequestTimeWindow(time.Unix(0, 5), time.Unix(0, 25)),
		},
		{
			name:   "returns streams that do not share memory with the result when the window is unbounded",
			window: newRequestTimeWindow(time.Unix(0, 0), time.Unix(0, 0)),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := newSelectorResult(selectorSectionMatches{{
				section:   section,
				streams:   bitmapOfStreams(1, 2),
				timeTerms: []matcherTimeTerm{{minNS: 10, maxNS: 20, keepsAllStreams: true}},
			}}, nil)
			first := result.sectionStreamsInTimeWindow(test.window)
			require.Len(t, first, 1)
			first[0].StreamBitmap.Set(1, false)

			second := result.sectionStreamsInTimeWindow(test.window)

			require.Len(t, second, 1)
			require.Equal(t, []int64{1, 2}, streamIDs(second[0]))
		})
	}
}
