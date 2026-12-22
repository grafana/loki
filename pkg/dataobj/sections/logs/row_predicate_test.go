package logs

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
)

func TestMatchTimestamp(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name     string
		ts       time.Time
		pred     TimeRangeRowPredicate
		expected bool
	}{
		{
			name: "timestamp inside range inclusive",
			ts:   now.Add(1 * time.Hour),
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: true,
				IncludeEnd:   true,
			},
			expected: true,
		},
		{
			name: "timestamp inside range exclusive",
			ts:   now.Add(1 * time.Hour),
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: false,
				IncludeEnd:   false,
			},
			expected: true,
		},
		{
			name: "timestamp before range inclusive",
			ts:   now.Add(-1 * time.Hour),
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: true,
				IncludeEnd:   true,
			},
			expected: false,
		},
		{
			name: "timestamp after range inclusive",
			ts:   now.Add(4 * time.Hour),
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: true,
				IncludeEnd:   false,
			},
			expected: false,
		},
		{
			name: "timestamp exactly at start inclusive",
			ts:   now,
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: true,
				IncludeEnd:   false,
			},
			expected: true,
		},
		{
			name: "timestamp exactly at start exclusive",
			ts:   now,
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: false,
				IncludeEnd:   false,
			},
			expected: false,
		},
		{
			name: "timestamp exactly at end inclusive",
			ts:   now.Add(3 * time.Hour),
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: false,
				IncludeEnd:   true,
			},
			expected: true,
		},
		{
			name: "timestamp exactly at end exclusive",
			ts:   now.Add(3 * time.Hour),
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: false,
				IncludeEnd:   false,
			},
			expected: false,
		},
		{
			name: "timestamp exactly at both bounds inclusive",
			ts:   now,
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now,
				IncludeStart: true,
				IncludeEnd:   true,
			},
			expected: true,
		},
		{
			name: "timestamp exactly at both bounds exclusive",
			ts:   now,
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now,
				IncludeStart: false,
				IncludeEnd:   false,
			},
			expected: false,
		},
		{
			name: "timestamp exactly at start with mixed bounds",
			ts:   now,
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: true,
				IncludeEnd:   false,
			},
			expected: true,
		},
		{
			name: "timestamp exactly at end with mixed bounds",
			ts:   now.Add(3 * time.Hour),
			pred: TimeRangeRowPredicate{
				StartTime:    now,
				EndTime:      now.Add(3 * time.Hour),
				IncludeStart: false,
				IncludeEnd:   true,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			predicate := convertLogsTimePredicate(tt.pred, nil)
			result := evaluateRecordPredicate(predicate, tt.ts)
			require.Equal(t, tt.expected, result, "matchTimestamp returned unexpected result")
		})
	}
}

func evaluateRecordPredicate(p dataset.Predicate, ts time.Time) bool {
	switch p := p.(type) {
	case dataset.AndPredicate:
		return evaluateRecordPredicate(p.Left, ts) && evaluateRecordPredicate(p.Right, ts)
	case dataset.OrPredicate:
		return evaluateRecordPredicate(p.Left, ts) || evaluateRecordPredicate(p.Right, ts)
	case dataset.NotPredicate:
		return !evaluateRecordPredicate(p.Inner, ts)
	case dataset.GreaterThanPredicate:
		return ts.After(time.Unix(0, p.Value.Int64()))
	case dataset.LessThanPredicate:
		return ts.Before(time.Unix(0, p.Value.Int64()))
	case dataset.GreaterThanOrEqualPredicate:
		return !ts.Before(time.Unix(0, p.Value.Int64()))
	case dataset.LessThanOrEqualPredicate:
		return !ts.After(time.Unix(0, p.Value.Int64()))
	case dataset.EqualPredicate:
		return ts.Equal(time.Unix(0, p.Value.Int64()))

	default:
		panic("unexpected predicate")
	}
}

func TestNewTimeRangesRowPredicate(t *testing.T) {
	at := func(sec int64) time.Time { return time.Unix(sec, 0) }
	nanos := func(sec int64) int64 { return sec * int64(time.Second) }

	t.Run("sorts the ranges and merges the ones that overlap or touch", func(t *testing.T) {
		predicate := NewTimeRangesRowPredicate([]TimeRange{
			{Start: at(30), End: at(40)},
			{Start: at(10), End: at(20)},
			{Start: at(20), End: at(25)},
			{Start: at(35), End: at(50)},
		})

		require.Equal(t, []dataset.Int64Range{
			{Start: nanos(10), End: nanos(25)},
			{Start: nanos(30), End: nanos(50)},
		}, slices.Collect(predicate.ranges.Iter()))
	})

	t.Run("drops the empty and inverted ranges", func(t *testing.T) {
		predicate := NewTimeRangesRowPredicate([]TimeRange{
			{Start: at(10), End: at(10)},
			{Start: at(30), End: at(20)},
			{Start: at(40), End: at(50)},
		})

		require.Equal(t, []dataset.Int64Range{{Start: nanos(40), End: nanos(50)}}, slices.Collect(predicate.ranges.Iter()))
	})

	t.Run("clamps times outside the int64 nanosecond range to the nearest bound", func(t *testing.T) {
		predicate := NewTimeRangesRowPredicate([]TimeRange{
			{Start: time.Time{}, End: at(10)},
			{Start: at(20), End: time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)},
		})

		require.Equal(t, []dataset.Int64Range{
			{Start: math.MinInt64, End: nanos(10)},
			{Start: nanos(20), End: math.MaxInt64},
		}, slices.Collect(predicate.ranges.Iter()))
	})

	t.Run("leaves the caller's slice unchanged", func(t *testing.T) {
		ranges := []TimeRange{{Start: at(30), End: at(40)}, {Start: at(10), End: at(35)}}
		NewTimeRangesRowPredicate(ranges)

		require.Equal(t, []TimeRange{{Start: at(30), End: at(40)}, {Start: at(10), End: at(35)}}, ranges)
	})
}
