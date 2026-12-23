package logs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/memory"
)

func TestRowReader_NoPredicates(t *testing.T) {
	logsSection := buildTestSection(t)

	readBuf := make([]Record, 3)
	rowReader := NewRowReader(logsSection)
	require.NoError(t, rowReader.Open(context.Background()))
	n, err := rowReader.Read(context.Background(), readBuf)
	require.NoError(t, err)
	require.Equal(t, 2, n)
}

func TestRowReader_StreamIDPredicate(t *testing.T) {
	// recordsForStreams returns one record per stream ID, in the given order. Each record has a
	// distinct timestamp and a line that names its stream and position.
	recordsForStreams := func(streamIDs ...int64) []Record {
		start := time.Unix(1_700_000_000, 0)
		records := make([]Record, len(streamIDs))
		for i, id := range streamIDs {
			records[i] = Record{
				StreamID:  id,
				Timestamp: start.Add(time.Duration(i) * time.Second),
				Line:      fmt.Appendf(nil, "stream=%d row=%d", id, i),
			}
		}
		return records
	}

	// linesOfStreams returns the sorted lines of the records that belong to the given streams.
	linesOfStreams := func(records []Record, streamIDs ...int64) []string {
		var lines []string
		for _, record := range records {
			if slices.Contains(streamIDs, record.StreamID) {
				lines = append(lines, string(record.Line))
			}
		}
		slices.Sort(lines)
		return lines
	}

	// readLinesOf reads the rows of the given streams from a section and returns their sorted
	// lines. It takes no testing.T, so goroutines can call it.
	readLinesOf := func(ctx context.Context, section *Section, streamIDs ...int64) ([]string, error) {
		reader := NewRowReader(section)
		defer reader.Close()

		if err := reader.SetStreamIDs(streamIDs); err != nil {
			return nil, err
		}
		if err := reader.Open(ctx); err != nil {
			return nil, err
		}

		var lines []string
		buf := make([]Record, 4)
		for {
			n, err := reader.Read(ctx, buf)
			for _, record := range buf[:n] {
				lines = append(lines, string(record.Line))
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
		}
		slices.Sort(lines)
		return lines, nil
	}

	// readLines is readLinesOf, but it fails the test on an error.
	readLines := func(t *testing.T, section *Section, streamIDs ...int64) []string {
		t.Helper()

		lines, err := readLinesOf(t.Context(), section, streamIDs...)
		require.NoError(t, err)
		return lines
	}

	t.Run("returns the row of the matched stream", func(t *testing.T) {
		logsSection := buildTestSection(t)

		readBuf := make([]Record, 3)
		rowReader := NewRowReader(logsSection)

		err := rowReader.SetStreamIDs([]int64{1})
		require.NoError(t, err)
		require.NoError(t, rowReader.Open(t.Context()))
		n, err := rowReader.Read(t.Context(), readBuf)
		require.NoError(t, err)
		require.Equal(t, 1, n)
	})

	t.Run("returns every row of the matched streams and none of the streams between them when each stream's rows are contiguous", func(t *testing.T) {
		records := recordsForStreams(1, 1, 1, 2, 2, 2, 3, 3, 3, 4, 4, 4, 5, 5, 5)
		section := buildSectionFromRecords(t, SortStreamASC, records)

		require.Equal(t, linesOfStreams(records, 2, 4), readLines(t, section, 2, 4))
	})

	t.Run("returns every row of the matched streams when stream IDs interleave", func(t *testing.T) {
		records := recordsForStreams(1, 2, 3, 4, 1, 2, 3, 4, 1, 2, 3, 4)
		section := buildSectionFromRecords(t, SortTimestampDESC, records)

		require.Equal(t, linesOfStreams(records, 2, 3), readLines(t, section, 2, 3))
	})

	t.Run("returns no row when no stream of the section matches", func(t *testing.T) {
		records := recordsForStreams(1, 1, 1, 2, 2, 2)
		section := buildSectionFromRecords(t, SortStreamASC, records)

		require.Empty(t, readLines(t, section, 99))
	})

	t.Run("returns the same rows for sections sorted by stream and by timestamp", func(t *testing.T) {
		records := recordsForStreams(1, 2, 3, 1, 2, 3, 1, 1, 2, 3, 3, 3)
		byStream := buildSectionFromRecords(t, SortStreamASC, records)
		byTimestamp := buildSectionFromRecords(t, SortTimestampDESC, records)

		want := linesOfStreams(records, 1, 3)
		require.Equal(t, want, readLines(t, byStream, 1, 3))
		require.Equal(t, want, readLines(t, byTimestamp, 1, 3))
	})

	t.Run("gives every reader of one section the full result when many goroutines read it at once", func(t *testing.T) {
		records := recordsForStreams(1, 1, 1, 2, 2, 2, 3, 3, 3, 4, 4, 4)
		section := buildSectionFromRecords(t, SortStreamASC, records)
		want := linesOfStreams(records, 2, 3)

		const readers = 8
		var (
			wg      sync.WaitGroup
			results = make([][]string, readers)
			errs    = make([]error, readers)
		)
		for i := range readers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = readLinesOf(t.Context(), section, 2, 3)
			}()
		}
		wg.Wait()

		for i := range readers {
			require.NoError(t, errs[i])
			require.Equal(t, want, results[i], "reader %d", i)
		}
	})
}

func TestRowReader_ReadBeforeOpen(t *testing.T) {
	logsSection := buildTestSection(t)
	rowReader := NewRowReader(logsSection)

	readBuf := make([]Record, 1)
	n, err := rowReader.Read(context.Background(), readBuf)
	require.Zero(t, n)
	require.ErrorContains(t, err, "row reader not opened")
}

func TestRowReader_SetProjectedColumns(t *testing.T) {
	section := buildTestProjectionSection(t)

	t.Run("the Record carries only the projected metadata", func(t *testing.T) {
		// Stream 1 carries both metadata keys, so the projection decides which of them, and
		// the line, come back in the Record.
		for _, tc := range []struct {
			name         string
			types        []ColumnType
			metadata     []string
			wantMetadata string
			wantLine     string
		}{
			{
				name:         "stream ID and timestamp only",
				types:        []ColumnType{ColumnTypeStreamID, ColumnTypeTimestamp},
				wantMetadata: "{}",
			},
			{
				name:         "all metadata without the message",
				types:        []ColumnType{ColumnTypeStreamID, ColumnTypeTimestamp, ColumnTypeMetadata},
				wantMetadata: `{env="prod", trace_id="t1"}`,
			},
			{
				name:         "one metadata column by name",
				types:        []ColumnType{ColumnTypeStreamID, ColumnTypeTimestamp},
				metadata:     []string{"trace_id"},
				wantMetadata: `{trace_id="t1"}`,
			},
			{
				name:         "a named metadata column the section does not hold",
				types:        []ColumnType{ColumnTypeStreamID, ColumnTypeTimestamp},
				metadata:     []string{"missing"},
				wantMetadata: "{}",
			},
			{
				name:         "the message with no metadata",
				types:        []ColumnType{ColumnTypeStreamID, ColumnTypeTimestamp, ColumnTypeMessage},
				wantMetadata: "{}",
				wantLine:     "line-1",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := NewRowReader(section)
				require.NoError(t, reader.SetProjectedColumns(tc.types, tc.metadata))
				require.NoError(t, reader.SetStreamIDs([]int64{1}))
				require.NoError(t, reader.Open(context.Background()))
				t.Cleanup(func() { require.NoError(t, reader.Close()) })

				got := readAllRecords(t, reader)
				require.Len(t, got, 1)
				require.Equal(t, int64(1), got[0].StreamID)
				require.Equal(t, tc.wantMetadata, got[0].Metadata.String())
				require.Equal(t, tc.wantLine, string(got[0].Line))
			})
		}
	})

	t.Run("a field whose column is not read is zeroed, not left stale", func(t *testing.T) {
		// A caller reuses its Record buffer across reads, so a leftover value would pass for
		// a real one.
		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID, ColumnTypeMessage}, nil))
		require.NoError(t, reader.Open(context.Background()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		buf := make([]Record, 1)
		buf[0] = Record{
			StreamID:  42,
			Timestamp: unixSecond(999),
			Metadata:  labels.FromStrings("stale", "yes"),
			Line:      []byte("stale line"),
		}

		n, err := reader.Read(context.Background(), buf)
		require.NoError(t, err)
		require.Equal(t, 1, n)

		require.Equal(t, int64(1), buf[0].StreamID)
		require.Equal(t, "line-1", string(buf[0].Line))
		require.True(t, buf[0].Timestamp.IsZero(), "an unprojected timestamp must be zeroed, got %s", buf[0].Timestamp)
		require.Equal(t, labels.EmptyLabels(), buf[0].Metadata)
	})

	t.Run("a column a predicate needs is read and not decoded when it is not projected", func(t *testing.T) {
		// The projection lists neither the timestamp nor the metadata keys these predicates
		// filter on, so each must still be evaluated against its own column instead of
		// collapsing to a constant. The message is projected because the assertions read it.
		for _, tc := range []struct {
			name      string
			predicate RowPredicate
			wantLines []string
		}{
			{
				name: "time range",
				predicate: TimeRangeRowPredicate{
					StartTime:    unixSecond(15),
					EndTime:      unixSecond(25),
					IncludeStart: true,
				},
				wantLines: []string{"line-2"},
			},
			{
				name:      "metadata equality",
				predicate: MetadataMatcherRowPredicate{Key: "trace_id", Value: "t2"},
				wantLines: []string{"line-2"},
			},
			{
				name: "metadata filter",
				predicate: MetadataFilterRowPredicate{Key: "env", Keep: func(_, value string) bool {
					return value == "dev"
				}},
				wantLines: []string{"line-3"},
			},
			{
				name: "message filter",
				predicate: LogMessageFilterRowPredicate{Keep: func(line []byte) bool {
					return string(line) == "line-3"
				}},
				wantLines: []string{"line-3"},
			},
			{
				name: "message filter described as literal line filters",
				predicate: LogMessageFilterRowPredicate{
					Keep: func(line []byte) bool {
						return bytes.Contains(line, []byte("line-")) && !bytes.Contains(line, []byte("2"))
					},
					Contains: []LogMessageContains{{Pattern: []byte("line-")}, {Pattern: []byte("2"), Negate: true}},
				},
				wantLines: []string{"line-1", "line-3"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := NewRowReader(section)
				require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID, ColumnTypeMessage}, nil))
				require.NoError(t, reader.SetPredicates([]RowPredicate{tc.predicate}))
				require.NoError(t, reader.Open(context.Background()))
				t.Cleanup(func() { require.NoError(t, reader.Close()) })

				var lines []string
				for _, rec := range readAllRecords(t, reader) {
					lines = append(lines, string(rec.Line))
					require.True(t, rec.Timestamp.IsZero(), "an unprojected timestamp must not be decoded, got %s", rec.Timestamp)
					require.Equal(t, labels.EmptyLabels(), rec.Metadata)
				}
				require.Equal(t, tc.wantLines, lines)
			})
		}
	})

	t.Run("leaving the stream ID out of the projection does not drop rows", func(t *testing.T) {
		// A projection selects columns; it must never filter. With no stream match and no
		// predicates nothing narrows this read, so every record comes back.
		for _, tc := range []struct {
			name  string
			types []ColumnType
		}{
			{"message only", []ColumnType{ColumnTypeMessage}},
			{"timestamp only", []ColumnType{ColumnTypeTimestamp}},
			{"timestamp and message", []ColumnType{ColumnTypeTimestamp, ColumnTypeMessage}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := NewRowReader(section)
				require.NoError(t, reader.SetProjectedColumns(tc.types, nil))
				require.NoError(t, reader.Open(context.Background()))
				t.Cleanup(func() { require.NoError(t, reader.Close()) })

				require.Len(t, readAllRecords(t, reader), 3)
			})
		}
	})

	t.Run("a stream match filters on the stream ID even when the projection omits it", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeMessage}, nil))
		require.NoError(t, reader.SetStreamIDs([]int64{2}))
		require.NoError(t, reader.Open(context.Background()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		got := readAllRecords(t, reader)
		require.Len(t, got, 2)

		var lines []string
		for _, rec := range got {
			lines = append(lines, string(rec.Line))
			require.Zero(t, rec.StreamID, "the stream ID is read for the match and not decoded")
		}
		require.ElementsMatch(t, []string{"line-2", "line-3"}, lines)
	})

	t.Run("a message predicate filters on the line even when the projection omits it", func(t *testing.T) {
		keep := func(line []byte) bool { return string(line) != "line-2" }

		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID}, nil))
		require.NoError(t, reader.SetStreamIDs([]int64{1, 2}))
		require.NoError(t, reader.SetPredicates([]RowPredicate{LogMessageFilterRowPredicate{Keep: keep}}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		got := readAllRecords(t, reader)
		require.Len(t, got, 2)
		for _, rec := range got {
			require.Empty(t, rec.Line)
		}
		require.Equal(t, int64(1), got[0].StreamID)
		require.Equal(t, int64(2), got[1].StreamID)
	})

	t.Run("a projection that selects nothing is rejected", func(t *testing.T) {
		err := NewRowReader(section).SetProjectedColumns(nil, nil)
		require.ErrorContains(t, err, "must select at least one column")
	})

	t.Run("a projection of only columns the section lacks fails on Open", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns(nil, []string{"not_in_this_section"}))
		require.ErrorContains(t, reader.Open(context.Background()), "none of the projected columns")
	})

	t.Run("the projection cannot be changed once reading has started", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.Open(context.Background()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		require.ErrorContains(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID}, nil), "cannot change projected columns")
	})
}

func TestRowReader_SetPredicates(t *testing.T) {
	section := buildTestProjectionSection(t)

	t.Run("a metadata predicate on a column the section does not hold is reduced against the empty value", func(t *testing.T) {
		// Every row of such a section reads as an empty value for the key, so the predicate
		// is reduced against "" rather than dropping the section outright.
		for _, tc := range []struct {
			name      string
			predicate RowPredicate
			wantRows  int
		}{
			{
				name:      "equality with a value matches nothing",
				predicate: MetadataMatcherRowPredicate{Key: "absent", Value: "v"},
				wantRows:  0,
			},
			{
				name:      "equality with the empty value matches every row",
				predicate: MetadataMatcherRowPredicate{Key: "absent", Value: ""},
				wantRows:  3,
			},
			{
				name: "a filter that accepts the empty value matches every row",
				predicate: MetadataFilterRowPredicate{Key: "absent", Keep: func(_, value string) bool {
					return value != "v"
				}},
				wantRows: 3,
			},
			{
				name: "a filter that rejects the empty value matches nothing",
				predicate: MetadataFilterRowPredicate{Key: "absent", Keep: func(_, value string) bool {
					return value == "v"
				}},
				wantRows: 0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := NewRowReader(section)
				require.NoError(t, reader.SetPredicates([]RowPredicate{tc.predicate}))
				require.NoError(t, reader.Open(context.Background()))
				t.Cleanup(func() { require.NoError(t, reader.Close()) })

				require.Len(t, readAllRecords(t, reader), tc.wantRows)
			})
		}
	})

	t.Run("a time ranges predicate keeps the rows inside the ranges", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetPredicates([]RowPredicate{NewTimeRangesRowPredicate([]TimeRange{
			{Start: unixSecond(10), End: unixSecond(15)},
			{Start: unixSecond(25), End: unixSecond(31)},
		})}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Equal(t, []string{"line-1", "line-3"}, recordLines(readAllRecords(t, reader)))
	})

	t.Run("a time ranges predicate keeps a row at a range start and drops a row at a range end", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetPredicates([]RowPredicate{NewTimeRangesRowPredicate([]TimeRange{
			{Start: unixSecond(20), End: unixSecond(30)},
		})}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Equal(t, []string{"line-2"}, recordLines(readAllRecords(t, reader)))
	})

	t.Run("a time ranges predicate with no range keeps no row", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetPredicates([]RowPredicate{NewTimeRangesRowPredicate(nil)}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Empty(t, readAllRecords(t, reader))
	})

	t.Run("a time ranges predicate and a metadata predicate keep the rows that satisfy both", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetPredicates([]RowPredicate{
			NewTimeRangesRowPredicate([]TimeRange{{Start: unixSecond(15), End: unixSecond(35)}}),
			MetadataMatcherRowPredicate{Key: "env", Value: "prod"},
		}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Equal(t, []string{"line-2"}, recordLines(readAllRecords(t, reader)))
	})

	t.Run("a time ranges predicate keeps the same rows as an or of time range predicates", func(t *testing.T) {
		records := randomRecords(rand.New(rand.NewSource(1)), 3000)
		randomSection := buildSectionFromRecords(t, SortStreamASC, records)

		for seed := int64(1); seed <= 10; seed++ {
			rng := rand.New(rand.NewSource(seed))

			ranges := make([]TimeRange, 1+rng.Intn(30))
			var oracle RowPredicate
			for i := range ranges {
				start := time.Unix(rng.Int63n(3600), rng.Int63n(1_000_000))
				ranges[i] = TimeRange{Start: start, End: start.Add(time.Duration(rng.Int63n(int64(5 * time.Minute))))}

				inRange := TimeRangeRowPredicate{StartTime: ranges[i].Start, EndTime: ranges[i].End, IncludeStart: true}
				if oracle == nil {
					oracle = inRange
				} else {
					oracle = OrRowPredicate{Left: oracle, Right: inRange}
				}
			}

			want := readWithPredicate(t, randomSection, oracle)
			got := readWithPredicate(t, randomSection, NewTimeRangesRowPredicate(ranges))
			require.NotEmpty(t, want, "seed %d", seed)
			requireSameRecords(t, want, got)

			reader := NewRowReader(randomSection)
			require.NoError(t, reader.SetPredicates([]RowPredicate{NewTimeRangesRowPredicate(ranges)}))
			require.NoError(t, reader.Open(t.Context()))
			batched := readAllBatchRecords(t, reader, 100)
			require.NoError(t, reader.Close())
			requireSameRecords(t, want, batched)
		}
	})

	t.Run("a composite whose operands reduce to constants is folded away", func(t *testing.T) {
		// Those constants come from the reduction above. Folding must collapse them, so the
		// composite never reaches the dataset reader naming no column: that either fails the
		// read or, under a negation, panics.
		absentKeeps := MetadataMatcherRowPredicate{Key: "absentA", Value: ""}  // keeps every row
		absentDrops := MetadataMatcherRowPredicate{Key: "absentB", Value: "v"} // drops every row
		realEnvDev := MetadataMatcherRowPredicate{Key: "env", Value: "dev"}    // matches line-3

		for _, tc := range []struct {
			name      string
			predicate RowPredicate
			wantLines []string
		}{
			{"and of two keep-all constants", AndRowPredicate{Left: absentKeeps, Right: absentKeeps}, []string{"line-1", "line-2", "line-3"}},
			{"and of a keep-all constant and a real predicate", AndRowPredicate{Left: absentKeeps, Right: realEnvDev}, []string{"line-3"}},
			{"and of a drop-all constant and a real predicate", AndRowPredicate{Left: absentDrops, Right: realEnvDev}, nil},
			{"or of a drop-all constant and a real predicate", OrRowPredicate{Left: absentDrops, Right: realEnvDev}, []string{"line-3"}},
			{"or of a keep-all constant and a real predicate", OrRowPredicate{Left: absentKeeps, Right: realEnvDev}, []string{"line-1", "line-2", "line-3"}},
			{"not of a keep-all constant", NotRowPredicate{Inner: absentKeeps}, nil},
			{"not of a drop-all constant", NotRowPredicate{Inner: absentDrops}, []string{"line-1", "line-2", "line-3"}},
			{"not of a real predicate", NotRowPredicate{Inner: realEnvDev}, []string{"line-1", "line-2"}},
			{"nil branch folds like keep-all", AndRowPredicate{Left: nil, Right: realEnvDev}, []string{"line-3"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := NewRowReader(section)
				require.NoError(t, reader.SetPredicates([]RowPredicate{tc.predicate}))
				require.NoError(t, reader.Open(context.Background()))
				t.Cleanup(func() { require.NoError(t, reader.Close()) })

				var lines []string
				for _, rec := range readAllRecords(t, reader) {
					lines = append(lines, string(rec.Line))
				}
				require.ElementsMatch(t, tc.wantLines, lines)
			})
		}
	})

	t.Run("a time range keeps the rows on an inclusive bound and drops the rows on an exclusive bound", func(t *testing.T) {
		for _, tc := range []struct {
			name                     string
			start, end               int64
			includeStart, includeEnd bool
			wantLines                []string
		}{
			{"with an inclusive start", 10, 30, true, false, []string{"line-1", "line-2"}},
			{"with an exclusive start and end", 10, 30, false, false, []string{"line-2"}},
			{"with an inclusive end", 10, 30, false, true, []string{"line-2", "line-3"}},
			{"with an inclusive start and end", 10, 30, true, true, []string{"line-1", "line-2", "line-3"}},
			{"with an inclusive point range", 20, 20, true, true, []string{"line-2"}},
			{"with an exclusive start on a point range", 20, 20, false, true, nil},
			{"with an exclusive end on a point range", 20, 20, true, false, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reader := NewRowReader(section)
				require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID, ColumnTypeMessage}, nil))
				require.NoError(t, reader.SetPredicates([]RowPredicate{TimeRangeRowPredicate{
					StartTime:    unixSecond(tc.start),
					EndTime:      unixSecond(tc.end),
					IncludeStart: tc.includeStart,
					IncludeEnd:   tc.includeEnd,
				}}))
				require.NoError(t, reader.Open(t.Context()))
				t.Cleanup(func() { require.NoError(t, reader.Close()) })

				var lines []string
				for _, rec := range readAllRecords(t, reader) {
					lines = append(lines, string(rec.Line))
				}
				require.ElementsMatch(t, tc.wantLines, lines)
			})
		}
	})

	t.Run("a message predicate listed last runs only on the rows the earlier predicates keep", func(t *testing.T) {
		var seen []string
		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID, ColumnTypeMessage}, []string{"trace_id"}))
		require.NoError(t, reader.SetPredicates([]RowPredicate{
			TimeRangeRowPredicate{StartTime: unixSecond(15), EndTime: unixSecond(35), IncludeStart: true},
			MetadataMatcherRowPredicate{Key: "env", Value: "prod"},
			LogMessageFilterRowPredicate{Keep: func(line []byte) bool {
				seen = append(seen, string(line))
				return true
			}},
		}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		records := readAllRecords(t, reader)
		require.Len(t, records, 1)
		require.Equal(t, int64(2), records[0].StreamID)
		require.Equal(t, "line-2", string(records[0].Line))
		require.Equal(t, "t2", records[0].Metadata.Get("trace_id"))
		require.Equal(t, []string{"line-2"}, seen)
	})

	t.Run("a message predicate listed last runs only on the rows of the matched streams", func(t *testing.T) {
		var seen []string
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamIDs([]int64{2}))
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID, ColumnTypeMessage}, nil))
		require.NoError(t, reader.SetPredicates([]RowPredicate{
			LogMessageFilterRowPredicate{Keep: func(line []byte) bool {
				seen = append(seen, string(line))
				return true
			}},
		}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Len(t, readAllRecords(t, reader), 2)
		require.ElementsMatch(t, []string{"line-2", "line-3"}, seen)
	})

	t.Run("a message predicate listed first runs on every row, because the reader applies predicates in order", func(t *testing.T) {
		var seen []string
		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID, ColumnTypeMessage}, nil))
		require.NoError(t, reader.SetPredicates([]RowPredicate{
			LogMessageFilterRowPredicate{Keep: func(line []byte) bool {
				seen = append(seen, string(line))
				return true
			}},
			MetadataMatcherRowPredicate{Key: "env", Value: "prod"},
		}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Len(t, readAllRecords(t, reader), 2)
		require.ElementsMatch(t, []string{"line-1", "line-2", "line-3"}, seen)
	})

	t.Run("a message predicate that drops every row ends the read with no record", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetPredicates([]RowPredicate{
			LogMessageFilterRowPredicate{Keep: func([]byte) bool { return false }},
		}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Empty(t, readAllRecords(t, reader))
	})

	t.Run("a message predicate sees an empty line and a line that is not UTF-8 byte for byte", func(t *testing.T) {
		notUTF8 := []byte{0xff, 0xfe, 'a'}
		lineSection := buildSectionFromRecords(t, SortStreamASC, []Record{
			{StreamID: 1, Timestamp: unixSecond(10), Line: []byte{}},
			{StreamID: 1, Timestamp: unixSecond(20), Line: notUTF8},
			{StreamID: 1, Timestamp: unixSecond(30), Line: []byte("plain")},
		})

		var seen [][]byte
		reader := NewRowReader(lineSection)
		require.NoError(t, reader.SetPredicates([]RowPredicate{
			LogMessageFilterRowPredicate{Keep: func(line []byte) bool {
				seen = append(seen, slices.Clone(line))
				return len(line) == 0 || string(line) == "plain"
			}},
		}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		var kept []string
		for _, record := range readAllRecords(t, reader) {
			kept = append(kept, string(record.Line))
		}
		require.ElementsMatch(t, []string{"", "plain"}, kept)
		require.ElementsMatch(t, [][]byte{{}, notUTF8, []byte("plain")}, seen)
	})

	t.Run("literal line filters on OnPair messages return in record batches the lines that Keep keeps", func(t *testing.T) {
		logsBuilder := NewBuilder(nil, BuilderOptions{
			PageSizeHint:    1024,
			PageMaxRowCount: 2,
			SortOrder:       SortStreamASC,
			MessageEncoding: MessageEncodingOnPair,
		})
		for i, line := range []string{"GET /api 200", "", "POST /api 500", "GET /metrics 200", "GET /api 500", "", "PUT /api 204"} {
			logsBuilder.Append(Record{StreamID: int64(1 + i%2), Timestamp: unixSecond(int64(10 * (i + 1))), Line: []byte(line)})
		}
		b := dataobj.NewBuilder(nil)
		require.NoError(t, b.Append(logsBuilder))
		obj, closer, err := b.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		var onPairSection *Section
		for _, sec := range obj.Sections() {
			onPairSection, err = Open(t.Context(), sec)
			require.NoError(t, err)
		}
		require.NotNil(t, onPairSection)
		stats, err := ReadStats(t.Context(), onPairSection)
		require.NoError(t, err)
		var messagePages int
		for _, column := range stats.Columns {
			if column.Type != ColumnTypeMessage.String() {
				continue
			}
			for _, page := range column.Pages {
				require.Equal(t, "ENCODING_TYPE_ONPAIR", page.Encoding)
				messagePages++
			}
		}
		require.Greater(t, messagePages, 1)

		readLines := func(t *testing.T, predicates []RowPredicate, batchSize int) []string {
			t.Helper()
			reader := NewRowReader(onPairSection)
			require.NoError(t, reader.SetPredicates(predicates))
			require.NoError(t, reader.Open(t.Context()))
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			return recordLines(readAllBatchRecords(t, reader, batchSize))
		}
		all := readLines(t, nil, 100)
		require.Len(t, all, 7)
		for _, tc := range []struct {
			name     string
			contains []LogMessageContains
		}{
			{"a positive pattern", []LogMessageContains{{Pattern: []byte("/api")}}},
			{"a negated pattern", []LogMessageContains{{Pattern: []byte("500"), Negate: true}}},
			{"a positive and a negated pattern", []LogMessageContains{{Pattern: []byte("GET")}, {Pattern: []byte("500"), Negate: true}}},
		} {
			keep := func(line []byte) bool {
				for _, filter := range tc.contains {
					if bytes.Contains(line, filter.Pattern) == filter.Negate {
						return false
					}
				}
				return true
			}
			var want []string
			for _, line := range all {
				if keep([]byte(line)) {
					want = append(want, line)
				}
			}
			require.NotEmpty(t, want)
			for _, batchSize := range []int{1, 2, 3, 100} {
				t.Run(fmt.Sprintf("keeps the same lines as Keep for %s with batches of %d rows", tc.name, batchSize), func(t *testing.T) {
					predicate := LogMessageFilterRowPredicate{Keep: keep, Contains: tc.contains}
					require.Equal(t, want, readLines(t, []RowPredicate{predicate}, batchSize))
				})
			}
		}
	})

	t.Run("predicates cannot be changed once reading has started", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.Open(context.Background()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		require.ErrorContains(t, reader.SetPredicates(nil), "cannot change predicate")
	})
}

func TestRowReader_SetStreamIDs(t *testing.T) {
	section := buildTestProjectionSection(t)
	ranges := StreamRowRanges{{StreamID: 1, SectionStartRow: 0, SectionEndRow: 1}}

	t.Run("fails when the stream IDs are already set", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamIDs([]int64{1}))

		require.EqualError(t, reader.SetStreamIDs([]int64{2}), "stream IDs are already set")
	})

	t.Run("fails when ids is empty", func(t *testing.T) {
		reader := NewRowReader(section)

		require.EqualError(t, reader.SetStreamIDs(nil), "stream IDs must not be empty")
		require.EqualError(t, reader.SetStreamIDs([]int64{}), "stream IDs must not be empty")
	})

	t.Run("fails when the reader has stream row ranges", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamRowRanges(ranges))

		require.EqualError(t, reader.SetStreamIDs([]int64{1}), "cannot set stream IDs after setting stream row ranges")
	})

	t.Run("fails when reading has started", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.EqualError(t, reader.SetStreamIDs([]int64{1}), "cannot change stream IDs after reading has started")
	})
}

func TestRowReader_SetStreamRowRanges(t *testing.T) {
	section := buildTestProjectionSection(t)
	ranges := StreamRowRanges{{StreamID: 1, SectionStartRow: 0, SectionEndRow: 1}, {StreamID: 2, SectionStartRow: 1, SectionEndRow: 3}}

	t.Run("a projection without the stream ID reads the rows of the ranges and sets no stream ID", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeTimestamp}, nil))
		require.NoError(t, reader.SetStreamRowRanges(StreamRowRanges{{StreamID: 2, SectionStartRow: 1, SectionEndRow: 3}}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		var alloc memory.Allocator
		batch, err := reader.ReadRecordBatch(t.Context(), &alloc, 100)
		require.NoError(t, err)

		require.Nil(t, batch.StreamID)
		require.Equal(t, []int64{30e9, 20e9}, batch.Timestamp.Values())
	})

	t.Run("Open fails when the stream ID is the only column of the projection", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID}, nil))
		require.NoError(t, reader.SetStreamRowRanges(ranges))

		require.EqualError(t, reader.Open(t.Context()), "initializing row reader: stream row ranges need a second projected column besides the stream ID")
	})

	t.Run("binds the predicates to their columns and sets the stream ID when no column is projected", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamRowRanges(StreamRowRanges{{StreamID: 2, SectionStartRow: 1, SectionEndRow: 3}}))
		require.NoError(t, reader.SetPredicates([]RowPredicate{LogMessageFilterRowPredicate{Keep: func(line []byte) bool { return string(line) != "line-2" }}}))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		var alloc memory.Allocator
		batch, err := reader.ReadRecordBatch(t.Context(), &alloc, 100)
		require.NoError(t, err)

		require.Equal(t, 1, batch.Rows)
		require.Equal(t, []int64{2}, batch.StreamID.Values())
		require.Equal(t, "line-3", string(batch.Message.Get(0)))
	})

	t.Run("fails when the stream row ranges are already set", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamRowRanges(ranges))

		require.EqualError(t, reader.SetStreamRowRanges(ranges), "stream row ranges are already set")
	})

	t.Run("fails when the reader has stream IDs", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamIDs([]int64{1}))

		require.EqualError(t, reader.SetStreamRowRanges(ranges), "cannot set stream row ranges after setting stream IDs")
	})

	t.Run("fails when reading has started", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.EqualError(t, reader.SetStreamRowRanges(ranges), "cannot change stream row ranges after reading has started")
	})

	t.Run("fails Read when stream row ranges are set", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamRowRanges(ranges))
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		_, err := reader.Read(t.Context(), make([]Record, 3))
		require.EqualError(t, err, "reading rows does not support stream row ranges, use ReadRecordBatch")
	})

	for _, tc := range []struct {
		name    string
		ranges  StreamRowRanges
		wantErr string
	}{
		{"fails when ranges is empty", nil, "stream row ranges must not be empty"},
		{"fails when a range holds no row", StreamRowRanges{{StreamID: 1, SectionStartRow: 2, SectionEndRow: 2}}, "invalid stream row range [2, 2)"},
		{"fails when a range starts below row 0", StreamRowRanges{{StreamID: 1, SectionStartRow: -1, SectionEndRow: 2}}, "invalid stream row range [-1, 2)"},
		{"fails when a range overlaps the range before it", StreamRowRanges{{StreamID: 1, SectionStartRow: 0, SectionEndRow: 2}, {StreamID: 2, SectionStartRow: 1, SectionEndRow: 3}}, "stream row range [1, 3) is not after the range before it"},
		{"fails when the ranges are not sorted by row", StreamRowRanges{{StreamID: 1, SectionStartRow: 2, SectionEndRow: 3}, {StreamID: 2, SectionStartRow: 0, SectionEndRow: 1}}, "stream row range [0, 1) is not after the range before it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := NewRowReader(section)

			require.EqualError(t, reader.SetStreamRowRanges(tc.ranges), tc.wantErr)
		})
	}
}

func TestTranslateLogsPredicate(t *testing.T) {
	t.Run("a message predicate reads a nil message value as an empty line", func(t *testing.T) {
		section := buildTestProjectionSection(t)
		dset, err := section.makeDataset()
		require.NoError(t, err)

		var seen [][]byte
		predicate := translateLogsPredicate(
			LogMessageFilterRowPredicate{Keep: func(line []byte) bool {
				seen = append(seen, line)
				return len(line) == 0
			}},
			dset.Columns(), section.Columns(),
		)

		funcPredicate, ok := predicate.(dataset.FuncPredicate)
		require.True(t, ok, "want a function predicate, got %T", predicate)
		var keep bool
		require.NotPanics(t, func() { keep = funcPredicate.Keep(funcPredicate.Column, dataset.Value{}) })
		require.True(t, keep)
		require.Len(t, seen, 1)
		require.Empty(t, seen[0])
	})

	t.Run("a message predicate passes the lines of an array to its batch form", func(t *testing.T) {
		section := buildTestProjectionSection(t)
		dset, err := section.makeDataset()
		require.NoError(t, err)

		predicate := translateLogsPredicate(
			LogMessageFilterRowPredicate{
				Keep:      func(line []byte) bool { return len(line) > 0 },
				KeepBatch: keepBatchOf(func(line []byte) bool { return len(line) > 0 }),
			},
			dset.Columns(), section.Columns(),
		)

		funcPredicate, ok := predicate.(dataset.FuncPredicate)
		require.True(t, ok, "want a function predicate, got %T", predicate)
		require.NotNil(t, funcPredicate.KeepBatch)

		values := columnar.NewUTF8([]byte("abcde"), []int32{0, 3, 3, 5}, memory.Bitmap{})
		require.Equal(t, []int32{0, 2}, funcPredicate.KeepBatch(funcPredicate.Column, values, nil))
	})

	t.Run("a message predicate without a batch form translates to a predicate without one", func(t *testing.T) {
		section := buildTestProjectionSection(t)
		dset, err := section.makeDataset()
		require.NoError(t, err)

		predicate := translateLogsPredicate(
			LogMessageFilterRowPredicate{Keep: func([]byte) bool { return true }},
			dset.Columns(), section.Columns(),
		)

		funcPredicate, ok := predicate.(dataset.FuncPredicate)
		require.True(t, ok, "want a function predicate, got %T", predicate)
		require.Nil(t, funcPredicate.KeepBatch)
	})

	t.Run("time ranges translate to an in int64 ranges predicate on the timestamp column", func(t *testing.T) {
		section := buildTestProjectionSection(t)
		dset, err := section.makeDataset()
		require.NoError(t, err)

		predicate := translateLogsPredicate(
			NewTimeRangesRowPredicate([]TimeRange{{Start: unixSecond(10), End: unixSecond(20)}}),
			dset.Columns(), section.Columns(),
		)

		inInt64Ranges, ok := predicate.(dataset.InInt64RangesPredicate)
		require.True(t, ok, "want an in int64 ranges predicate, got %T", predicate)
		require.Equal(t, []dataset.Int64Range{{Start: 10e9, End: 20e9}}, slices.Collect(inInt64Ranges.Ranges.Iter()))

		timestampIdx := slices.IndexFunc(section.Columns(), func(c *Column) bool { return c.Type == ColumnTypeTimestamp })
		require.GreaterOrEqual(t, timestampIdx, 0)
		require.Equal(t, dset.Columns()[timestampIdx], inInt64Ranges.Column)
	})

	t.Run("time ranges translate to a false predicate when the section has no timestamp column", func(t *testing.T) {
		predicate := translateLogsPredicate(
			NewTimeRangesRowPredicate([]TimeRange{{Start: unixSecond(10), End: unixSecond(20)}}),
			nil, nil,
		)

		keep, isConst := dataset.IsConstPredicate(predicate)
		require.True(t, isConst, "want a constant predicate, got %T", predicate)
		require.False(t, keep)
	})

	t.Run("no time range translates to a false predicate", func(t *testing.T) {
		section := buildTestProjectionSection(t)
		dset, err := section.makeDataset()
		require.NoError(t, err)

		predicate := translateLogsPredicate(NewTimeRangesRowPredicate(nil), dset.Columns(), section.Columns())

		keep, isConst := dataset.IsConstPredicate(predicate)
		require.True(t, isConst, "want a constant predicate, got %T", predicate)
		require.False(t, keep)
	})

	t.Run("a message predicate on a section with no message column reduces against the empty line", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			keep     func(line []byte) bool
			wantKeep bool
		}{
			{"a filter that accepts the empty line keeps every row", func(line []byte) bool { return string(line) != "x" }, true},
			{"a filter that rejects the empty line drops every row", func(line []byte) bool { return string(line) == "x" }, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				predicate := translateLogsPredicate(LogMessageFilterRowPredicate{Keep: tc.keep}, nil, nil)

				keep, isConst := dataset.IsConstPredicate(predicate)
				require.True(t, isConst, "want a constant predicate, got %T", predicate)
				require.Equal(t, tc.wantKeep, keep)
			})
		}
	})
}

func TestRowReader_Reset(t *testing.T) {
	section := buildTestProjectionSection(t)

	t.Run("the column projection is cleared, so every column is read again", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetProjectedColumns([]ColumnType{ColumnTypeStreamID}, nil))
		reader.Reset(section)
		require.NoError(t, reader.Open(context.Background()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		got := readAllRecords(t, reader)
		require.Len(t, got, 3)
		require.Equal(t, "line-1", string(got[0].Line))
		require.Equal(t, `{env="prod", trace_id="t1"}`, got[0].Metadata.String())
	})

	t.Run("the predicates are cleared, so no row is filtered out", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetPredicates([]RowPredicate{
			MetadataMatcherRowPredicate{Key: "env", Value: "dev"},
		}))
		reader.Reset(section)
		require.NoError(t, reader.Open(context.Background()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Len(t, readAllRecords(t, reader), 3)
	})

	t.Run("the stream match is cleared, so every stream is read again", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamIDs([]int64{1}))
		reader.Reset(section)
		require.NoError(t, reader.Open(context.Background()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Len(t, readAllRecords(t, reader), 3)
	})

	t.Run("the stream row ranges are cleared, so every row is read again", func(t *testing.T) {
		reader := NewRowReader(section)
		require.NoError(t, reader.SetStreamRowRanges(StreamRowRanges{{StreamID: 1, SectionStartRow: 0, SectionEndRow: 1}}))
		reader.Reset(section)
		require.NoError(t, reader.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		require.Len(t, readAllRecords(t, reader), 3)
	})
}

// keepBatchOf returns a KeepBatch function that applies keep to each line.
func keepBatchOf(keep func(line []byte) bool) func(data []byte, offsets []int32, dstIndexes []int32) []int32 {
	return func(data []byte, offsets []int32, dstIndexes []int32) []int32 {
		for i := range len(offsets) - 1 {
			if keep(data[offsets[i]:offsets[i+1]]) {
				dstIndexes = append(dstIndexes, int32(i))
			}
		}
		return dstIndexes
	}
}

func unixSecond(sec int64) time.Time { return time.Unix(sec, 0).UTC() }

// readAllRecords drains reader into a slice, copying each record because the reader reuses
// its decode buffers across reads.
func readAllRecords(t *testing.T, reader *RowReader) []Record {
	t.Helper()

	var out []Record
	buf := make([]Record, 2)
	for {
		n, err := reader.Read(context.Background(), buf)
		for i := range buf[:n] {
			out = append(out, buf[i].Copy())
		}
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err)
	}
}

// buildTestProjectionSection returns a section holding three records across two streams, with
// two metadata keys and distinct lines and timestamps, so a test can tell which columns a
// read actually decoded.
func buildTestProjectionSection(t *testing.T) *Section {
	logsBuilder := NewBuilder(nil, BuilderOptions{
		SortOrder: SortStreamASC,
	})
	logsBuilder.Append(Record{
		StreamID:  1,
		Timestamp: unixSecond(10),
		Metadata:  labels.FromStrings("trace_id", "t1", "env", "prod"),
		Line:      []byte("line-1"),
	})
	logsBuilder.Append(Record{
		StreamID:  2,
		Timestamp: unixSecond(20),
		Metadata:  labels.FromStrings("trace_id", "t2", "env", "prod"),
		Line:      []byte("line-2"),
	})
	logsBuilder.Append(Record{
		StreamID:  2,
		Timestamp: unixSecond(30),
		Metadata:  labels.FromStrings("trace_id", "t3", "env", "dev"),
		Line:      []byte("line-3"),
	})

	b := dataobj.NewBuilder(nil)
	require.NoError(t, b.Append(logsBuilder))

	obj, closer, err := b.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { closer.Close() })

	var section *Section
	for _, sec := range obj.Sections() {
		section, err = Open(context.Background(), sec)
		require.NoError(t, err)
	}
	return section
}

func buildTestSection(t *testing.T) *Section {
	return buildSectionFromRecords(t, SortStreamASC, []Record{
		{
			StreamID:  1,
			Timestamp: time.Now(),
			Line:      []byte("test"),
		},
		{
			StreamID:  2,
			Timestamp: time.Now(),
			Line:      []byte("test2"),
		},
	})
}

func buildSectionFromRecords(t *testing.T, sortOrder SortOrder, records []Record) *Section {
	logsBuilder := NewBuilder(nil, BuilderOptions{
		SortOrder: sortOrder,
	})
	for _, record := range records {
		logsBuilder.Append(record)
	}

	b := dataobj.NewBuilder(nil)
	require.NoError(t, b.Append(logsBuilder))

	obj, closer, err := b.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { closer.Close() })

	var logsSection *Section
	for _, section := range obj.Sections() {
		logsSection, err = Open(t.Context(), section)
		require.NoError(t, err)
	}
	return logsSection
}

func recordLines(records []Record) []string {
	lines := make([]string, len(records))
	for i, record := range records {
		lines[i] = string(record.Line)
	}
	return lines
}

func readWithPredicate(t *testing.T, section *Section, predicate RowPredicate) []Record {
	t.Helper()

	reader := NewRowReader(section)
	require.NoError(t, reader.SetPredicates([]RowPredicate{predicate}))
	require.NoError(t, reader.Open(t.Context()))
	t.Cleanup(func() { require.NoError(t, reader.Close()) })

	return readAllRecords(t, reader)
}
