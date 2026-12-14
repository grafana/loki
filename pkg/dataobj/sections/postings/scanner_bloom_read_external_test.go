package postings_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

func TestScanner_BloomReadModes(t *testing.T) {
	ctx := t.Context()
	secs, closer := buildBloomReadModesSections(t)
	defer closer()

	var (
		object1 = postings.SectionRef{ObjectPath: "/o1", SectionIndex: 0}
		object2 = postings.SectionRef{ObjectPath: "/o2", SectionIndex: 0}
		object3 = postings.SectionRef{ObjectPath: "/o3", SectionIndex: 0}
	)

	t.Run("lazy mode finds the same hits as eager mode", func(t *testing.T) {
		cases := []struct {
			name       string
			predicates []*labels.Matcher
			want       map[postings.SectionRef]map[postings.PredicateValue]struct{}
		}{
			{
				name:       "finds the one section that holds the value",
				predicates: equalMatchers("level", "error"),
				want: map[postings.SectionRef]map[postings.PredicateValue]struct{}{
					object1: {{Name: "level", Value: "error"}: {}},
				},
			},
			{
				name:       "finds the two sections that hold the value",
				predicates: equalMatchers("level", "info"),
				want: map[postings.SectionRef]map[postings.PredicateValue]struct{}{
					object1: {{Name: "level", Value: "info"}: {}},
					object2: {{Name: "level", Value: "info"}: {}},
				},
			},
			{
				name:       "finds no section for a value that no section holds",
				predicates: equalMatchers("level", "debug"),
			},
			{
				name:       "finds no section for a column that no section holds",
				predicates: equalMatchers("pod", "a"),
			},
			{
				name:       "finds the sections of a column with the filter that matches every value",
				predicates: equalMatchers("observed_timestamp", "1"),
				want: map[postings.SectionRef]map[postings.PredicateValue]struct{}{
					object1: {{Name: "observed_timestamp", Value: "1"}: {}},
					object2: {{Name: "observed_timestamp", Value: "1"}: {}},
				},
			},
			{
				name:       "finds the hits of each of two columns",
				predicates: append(equalMatchers("level", "info"), equalMatchers("trace_id", "t2")...),
				want: map[postings.SectionRef]map[postings.PredicateValue]struct{}{
					object1: {{Name: "level", Value: "info"}: {}},
					object2: {{Name: "level", Value: "info"}: {}, {Name: "trace_id", Value: "t2"}: {}},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				eager := scanBloomReadModes(ctx, t, secs, tc.predicates, postings.BloomReadEager, nil)
				lazy := scanBloomReadModes(ctx, t, secs, tc.predicates, postings.BloomReadLazy, nil)

				requireSameHits(t, tc.want, eager.Hits)
				requireSameHits(t, tc.want, lazy.Hits)
			})
		}
	})

	t.Run("lazy mode reports the bloom row of each predicate name, including a row that fails the test", func(t *testing.T) {
		lazy := scanBloomReadModes(ctx, t, secs, equalMatchers("level", "debug"), postings.BloomReadLazy, nil)

		require.Empty(t, lazy.Hits)
		require.Equal(t, map[postings.SectionRef]map[string]struct{}{
			object1: {"level": {}},
			object2: {"level": {}},
		}, lazy.RowNames, "only the sections with a level column have a bloom row")
		require.NotContains(t, lazy.RowNames, object3)
	})

	t.Run("lazy mode counts the rows that it read and the size of their filters", func(t *testing.T) {
		lazy := scanBloomReadModes(ctx, t, secs, equalMatchers("level", "debug"), postings.BloomReadLazy, nil)

		require.Equal(t, int64(2), lazy.RowsRead, "one level row in each of two sections")
		require.Positive(t, lazy.MaxFilterBytes)
		require.GreaterOrEqual(t, lazy.FilterBytes, lazy.MaxFilterBytes)
		require.LessOrEqual(t, lazy.FilterBytes, 2*lazy.MaxFilterBytes)
	})

	t.Run("lazy mode reports the largest filter when the filters differ in size", func(t *testing.T) {
		lazy := scanBloomReadModes(ctx, t, secs, append(equalMatchers("level", "info"), equalMatchers("trace_id", "t2")...), postings.BloomReadLazy, nil)

		require.Equal(t, int64(5), lazy.RowsRead, "2 level rows and 3 trace_id rows")
		require.Greater(t, lazy.MaxFilterBytes, int64(200_000), "a trace_id filter holds an estimated 200,000 values")
		require.Greater(t, lazy.MaxFilterBytes, lazy.FilterBytes/lazy.RowsRead, "the largest filter is above the average")
		require.Less(t, lazy.MaxFilterBytes, lazy.FilterBytes, "the largest filter is not the only one")
	})

	t.Run("eager mode reports no bloom row", func(t *testing.T) {
		eager := scanBloomReadModes(ctx, t, secs, equalMatchers("level", "info"), postings.BloomReadEager, nil)

		require.NotEmpty(t, eager.Hits)
		require.Empty(t, eager.RowNames)
		require.Zero(t, eager.RowsRead)
		require.Zero(t, eager.FilterBytes)
	})

	t.Run("lazy mode reports the same stream labels as eager mode", func(t *testing.T) {
		predicates := append(equalMatchers("level", "info"), equalMatchers("env", "prod")...)

		eager := scanBloomReadModes(ctx, t, secs, predicates, postings.BloomReadEager, nil)
		lazy := scanBloomReadModes(ctx, t, secs, predicates, postings.BloomReadLazy, nil)
		require.Equal(t, eager.StreamLabels, lazy.StreamLabels)
	})

	t.Run("lazy mode downloads fewer bytes than eager mode when other columns share a page of names", func(t *testing.T) {
		var eagerBytes, lazyBytes atomic.Int64
		predicates := equalMatchers("level", "info")

		scanBloomReadModes(ctx, t, secs, predicates, postings.BloomReadEager, &eagerBytes)
		scanBloomReadModes(ctx, t, secs, predicates, postings.BloomReadLazy, &lazyBytes)

		require.Positive(t, lazyBytes.Load())
		require.Less(t, lazyBytes.Load()*10, eagerBytes.Load(), "eager %d B, lazy %d B", eagerBytes.Load(), lazyBytes.Load())
	})

	t.Run("returns an error for a bloom read mode that it does not know", func(t *testing.T) {
		for _, sec := range secs {
			_, err := postings.NewScannerReaders(sec, nil, nil, equalMatchers("level", "info"), nil, nil, nil, false, postings.WithBloomReadMode(postings.BloomReadMode(99)))
			require.EqualError(t, err, "unknown bloom read mode 99")
		}
	})

	t.Run("reports the bytes that the reader of the stream label names downloads when it has a tracker", func(t *testing.T) {
		var downloaded atomic.Int64
		tracker := postings.NewOnPagesDownloadedFunc(func(compressed, _ int64) { downloaded.Add(compressed) })

		for _, sec := range secs {
			readers, err := postings.NewScannerReaders(sec, nil, nil, equalMatchers("env", "prod"), nil, nil, nil, false, postings.WithLabelNamesStats(tracker))
			require.NoError(t, err)
			require.NoError(t, readers.Open(ctx))
			require.NoError(t, readers.Close())
		}

		require.Positive(t, downloaded.Load(), "the label section holds the env label rows")
	})
}

func TestScannerReaders_BloomOpenDuration(t *testing.T) {
	secs, closer := buildBloomReadModesSections(t)
	defer closer()

	bloomOpenDuration := func(t *testing.T, mode postings.BloomReadMode) time.Duration {
		t.Helper()

		var withBloomRows time.Duration
		for _, sec := range secs {
			readers, err := postings.NewScannerReaders(sec, nil, nil, equalMatchers("level", "info"), nil, nil, nil, false, postings.WithBloomReadMode(mode))
			require.NoError(t, err)
			require.Zero(t, readers.BloomOpenDuration(), "before Open")
			require.NoError(t, readers.Open(t.Context()))
			t.Cleanup(func() { require.NoError(t, readers.Close()) })

			if sec.BloomLayout().BloomRows > 0 {
				withBloomRows = readers.BloomOpenDuration()
			}
		}
		return withBloomRows
	}

	for _, mode := range []postings.BloomReadMode{postings.BloomReadEager, postings.BloomReadLazy} {
		t.Run("reports the time to open the bloom reader of a section with bloom rows in the "+bloomReadModeName(mode)+" mode", func(t *testing.T) {
			require.Positive(t, bloomOpenDuration(t, mode))
		})
	}
}

// buildBloomReadModesSections builds a bloom section for three data objects and a label section for
// the first one.
// The trace_id filters are large, so that they fill pages of their own. The level rows and the
// trace_id rows share one page of the name column.
func buildBloomReadModesSections(t *testing.T) ([]*postings.Section, func()) {
	t.Helper()

	const (
		pageSizeHint     = 4 << 10
		traceIDFilterEst = 200_000
	)
	b := postings.NewBuilder(nil, pageSizeHint, 0, 1<<20)

	b.ObserveLabelPosting(postings.LabelObservation{
		ObjectPath: "/o1", SectionIndex: 0, ColumnName: "env", LabelValue: "prod", StreamID: 1,
		Time: postings.At(time.Unix(0, 1).UTC()),
	})

	observe := func(object, column string, estimate uint, values ...string) {
		b.PrepareBloomColumn(object, 0, column, estimate, 0)
		for _, value := range values {
			require.NoError(t, b.ObserveBloomPosting(postings.BloomObservation{
				ObjectPath: object, SectionIndex: 0, ColumnName: column, Value: value, StreamID: 1, Timestamp: time.Unix(0, 1).UTC(),
			}))
		}
	}
	observe("/o1", "level", 10, "info", "error")
	observe("/o2", "level", 10, "info")
	observe("/o1", "trace_id", traceIDFilterEst, "t1")
	observe("/o2", "trace_id", traceIDFilterEst, "t2")
	observe("/o3", "trace_id", traceIDFilterEst, "t3")
	for _, object := range []string{"/o1", "/o2"} {
		b.PreparePassAllBloomColumn(object, 0, "observed_timestamp", 0)
	}

	return openPostingsSections(t.Context(), t, b)
}

// bloomReadModesScan is the merged scan of every section: the bloom hits, and the predicate names
// that occur as a stream label.
type bloomReadModesScan struct {
	postings.BloomHitsResult
	StreamLabels map[postings.SectionRef]map[string]struct{}
}

// scanBloomReadModes runs ScanBloomHits and PredicateLabelNameHits on every section with the given
// mode. It merges the results. When downloaded is not nil, it adds the stored bytes that the bloom
// reader downloads.
func scanBloomReadModes(ctx context.Context, t *testing.T, secs []*postings.Section, predicates []*labels.Matcher, mode postings.BloomReadMode, downloaded *atomic.Int64) bloomReadModesScan {
	t.Helper()

	var tracker postings.RowReaderStatsTracker
	if downloaded != nil {
		tracker = postings.NewOnPagesDownloadedFunc(func(compressed, _ int64) { downloaded.Add(compressed) })
	}

	merged := bloomReadModesScan{
		BloomHitsResult: postings.BloomHitsResult{
			Hits:     map[postings.SectionRef]map[postings.PredicateValue]struct{}{},
			RowNames: map[postings.SectionRef]map[string]struct{}{},
		},
		StreamLabels: map[postings.SectionRef]map[string]struct{}{},
	}
	for _, sec := range secs {
		readers, err := postings.NewScannerReaders(sec, nil, nil, predicates, nil, tracker, nil, false, postings.WithBloomReadMode(mode))
		require.NoError(t, err)
		require.NoError(t, readers.Open(ctx))
		t.Cleanup(func() { require.NoError(t, readers.Close()) })

		scanner := postings.NewScanner(sec, readers)
		result, err := scanner.ScanBloomHits(ctx)
		require.NoError(t, err)
		streamLabels, err := scanner.PredicateLabelNameHits(ctx)
		require.NoError(t, err)

		for ref, values := range result.Hits {
			merged.Hits[ref] = values
		}
		for ref, names := range streamLabels {
			merged.StreamLabels[ref] = names
		}
		for ref, names := range result.RowNames {
			merged.RowNames[ref] = names
		}
		merged.RowsRead += result.RowsRead
		merged.FilterBytes += result.FilterBytes
		merged.MaxFilterBytes = max(merged.MaxFilterBytes, result.MaxFilterBytes)
	}
	return merged
}

func equalMatchers(name, value string) []*labels.Matcher {
	return []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, name, value)}
}

func requireSameHits(t *testing.T, want, got map[postings.SectionRef]map[postings.PredicateValue]struct{}) {
	t.Helper()

	if len(want) == 0 {
		require.Empty(t, got)
		return
	}
	require.Equal(t, want, got)
}

func bloomReadModeName(mode postings.BloomReadMode) string {
	if mode == postings.BloomReadLazy {
		return "lazy"
	}
	return "eager"
}
