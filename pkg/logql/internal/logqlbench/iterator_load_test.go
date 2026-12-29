package logqlbench

import (
	"iter"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// iteratorLoad is what a range iterator holds for a query, computed from the timestamps of the
// fixture.
type iteratorLoad struct {
	read     int // series with a sample between the start of the first window and the end of the last
	retained int // distinct series that entered any window
	windowed int // series in the fullest window
	overflow int // points in the fullest window that do not fit the buffer of their series
}

// computeIteratorLoad takes the ascending timestamps of each series. A window is (t-rng, t], where t
// goes from start to end by step.
//
// buffer is the number of points that the iterator makes room for when a series enters the window.
// The fullest window is the one that holds the most points, counting at least buffer for each
// series. A buffer of zero is for an iterator that keeps no points. Its fullest window is the one
// with the most series.
func computeIteratorLoad(series iter.Seq[[]int64], start, end, rng, step int64, buffer int) iteratorLoad {
	windows := make([]iteratorLoad, (end-start)/step+1)
	read, retained := 0, 0
	for timestamps := range series {
		if slices.ContainsFunc(timestamps, func(ts int64) bool { return ts > start-rng && ts <= end }) {
			read++
		}

		// The points of the current window are timestamps[first:next].
		first, next := 0, 0
		entered := false
		for i := range windows {
			t := start + int64(i)*step
			for next < len(timestamps) && timestamps[next] <= t {
				next++
			}
			for first < next && timestamps[first] <= t-rng {
				first++
			}
			if first == next {
				continue
			}
			entered = true
			windows[i].windowed++
			if buffer > 0 {
				windows[i].overflow += max(0, next-first-buffer)
			}
		}
		if entered {
			retained++
		}
	}

	points := func(l iteratorLoad) int { return l.windowed*max(1, buffer) + l.overflow }
	fullest := slices.MaxFunc(windows, func(a, b iteratorLoad) int { return points(a) - points(b) })
	fullest.read, fullest.retained = read, retained
	return fullest
}

func TestComputeIteratorLoad(t *testing.T) {
	ascending := func(from, to int64) []int64 {
		var out []int64
		for ts := from; ts <= to; ts++ {
			out = append(out, ts)
		}
		return out
	}

	for _, tc := range []struct {
		name           string
		series         [][]int64
		end, rng, step int64
		buffer         int
		want           iteratorLoad
	}{
		{
			name:   "window start is exclusive",
			series: [][]int64{{0}},
			end:    10, rng: 10, step: 10,
			want: iteratorLoad{read: 1, retained: 1, windowed: 1},
		},
		{
			name:   "sample outside every window",
			series: [][]int64{{5}},
			end:    20, rng: 2, step: 10,
			want: iteratorLoad{read: 1},
		},
		{
			name:   "samples that the query does not read",
			series: [][]int64{{-10}, {21}},
			end:    20, rng: 10, step: 10,
			want: iteratorLoad{},
		},
		{
			name:   "left the window but retained",
			series: [][]int64{{1}, {11}},
			end:    20, rng: 10, step: 10,
			want: iteratorLoad{read: 2, retained: 2, windowed: 1},
		},
		{
			name:   "points beyond the buffer",
			series: [][]int64{ascending(1, 1030)},
			end:    2000, rng: 2000, step: 2000, buffer: 1024,
			want: iteratorLoad{read: 1, retained: 1, windowed: 1, overflow: 6},
		},
		{
			// The windows end at 10 and 20. The sample at 10 is only in the first.
			name:   "sample on the edge of two windows",
			series: [][]int64{{10}, {12}, {20}},
			end:    20, rng: 10, step: 10, buffer: 1,
			want: iteratorLoad{read: 3, retained: 3, windowed: 2},
		},
		{
			// The window that ends at 10 holds 5 points in one series, and the next one 3 series.
			name:   "a long series outweighs more series",
			series: [][]int64{{1, 2, 3, 4, 5, 11}, {12}, {13}},
			end:    20, rng: 10, step: 10, buffer: 1,
			want: iteratorLoad{read: 3, retained: 3, windowed: 1, overflow: 4},
		},
		{
			name:   "only series count without a buffer",
			series: [][]int64{{1, 2, 3, 4, 5, 11}, {12}, {13}},
			end:    20, rng: 10, step: 10,
			want: iteratorLoad{read: 3, retained: 3, windowed: 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, computeIteratorLoad(slices.Values(tc.series), 0, tc.end, tc.rng, tc.step, tc.buffer))
		})
	}
}
