package logs

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
)

func testRecord(streamID int64, ts time.Time, line string, metadata ...string) Record {
	return Record{StreamID: streamID, Timestamp: ts, Line: []byte(line), Metadata: labels.FromStrings(metadata...)}
}

func TestDuplicateTracker(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		records        []Record
		wantDuplicates int
	}{
		{
			name:    "counts no duplicates when there are no records",
			records: nil,
		},
		{
			name: "counts an adjacent identical record as a duplicate",
			records: []Record{
				testRecord(1, ts, "a", "k", "v"),
				testRecord(1, ts, "a", "k", "v"),
			},
			wantDuplicates: 1,
		},
		{
			name: "counts a duplicate separated by a different line in the same group",
			records: []Record{
				testRecord(1, ts, "a"),
				testRecord(1, ts, "b"),
				testRecord(1, ts, "a"),
			},
			wantDuplicates: 1,
		},
		{
			name: "counts each extra copy of a record as one duplicate",
			records: []Record{
				testRecord(1, ts, "a"),
				testRecord(1, ts, "a"),
				testRecord(1, ts, "a"),
			},
			wantDuplicates: 2,
		},
		{
			name: "does not count records with different metadata as duplicates",
			records: []Record{
				testRecord(1, ts, "a", "k", "1"),
				testRecord(1, ts, "a", "k", "2"),
				testRecord(1, ts, "a"),
			},
		},
		{
			name: "does not count records with different timestamps as duplicates",
			records: []Record{
				testRecord(1, ts.Add(time.Nanosecond), "a"),
				testRecord(1, ts, "a"),
			},
		},
		{
			name: "does not count records in different streams as duplicates",
			records: []Record{
				testRecord(1, ts, "a"),
				testRecord(2, ts, "a"),
			},
		},
		{
			name: "does not count a record as a duplicate after its group ends",
			records: []Record{
				testRecord(1, ts, "a"),
				testRecord(2, ts, "a"),
				testRecord(1, ts, "a"),
			},
		},
		{
			name:           "counts duplicates of records that arrived before the group was indexed",
			records:        slices.Concat(distinctRecords(1, ts, indexThreshold+10), distinctRecords(1, ts, indexThreshold+10)),
			wantDuplicates: indexThreshold + 10,
		},
		{
			name: "does not count records with different metadata in an indexed group as duplicates",
			records: append(distinctRecords(1, ts, indexThreshold),
				testRecord(1, ts, "a", "k", "1"),
				testRecord(1, ts, "a", "k", "2"),
				testRecord(1, ts, "a"),
				testRecord(1, ts, "a", "k", "2"),
			),
			wantDuplicates: 1,
		},
		{
			name: "does not count a record as a duplicate after a large group ends",
			records: slices.Concat(
				distinctRecords(1, ts, maxRetainedIndex+1),
				distinctRecords(2, ts, indexThreshold+1),
				distinctRecords(1, ts, maxRetainedIndex+1),
			),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var counter DuplicateTracker
			for _, rec := range tt.records {
				counter.IsDuplicate(rec)
			}
			require.Equal(t, tt.wantDuplicates, counter.Duplicates())
		})
	}
}

// distinctRecords returns n records of one stream and timestamp with distinct
// lines.
func distinctRecords(streamID int64, ts time.Time, n int) []Record {
	records := make([]Record, n)
	for i := range records {
		records[i] = testRecord(streamID, ts, fmt.Sprintf("line %d", i), "detected_level", "info")
	}
	return records
}

// linearDuplicateTracker is a reference for DuplicateTracker. It compares each
// record with every distinct record of its group, without hashing.
type linearDuplicateTracker struct {
	duplicates int
	streamID   int64
	timestamp  time.Time
	records    []Record
}

func (l *linearDuplicateTracker) IsDuplicate(rec Record) bool {
	if rec.StreamID != l.streamID || !rec.Timestamp.Equal(l.timestamp) {
		l.streamID, l.timestamp, l.records = rec.StreamID, rec.Timestamp, l.records[:0]
	}
	for _, o := range l.records {
		if bytes.Equal(o.Line, rec.Line) && labels.Equal(o.Metadata, rec.Metadata) {
			l.duplicates++
			return true
		}
	}
	l.records = append(l.records, rec)
	return false
}

func TestDuplicateTracker_MatchesLinearScan(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	groupSizes := []int{1, 2, 3, indexThreshold - 1, indexThreshold, indexThreshold + 1, 3 * indexThreshold, maxRetainedIndex + 100}
	metadatas := []labels.Labels{
		labels.EmptyLabels(),
		labels.FromStrings("detected_level", "info"),
		labels.FromStrings("detected_level", "warn"),
		labels.FromStrings("detected_level", "info", "trace_id", "1"),
	}

	for seed := range uint64(20) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 0))

			// Groups come from a few streams and timestamps, so a stream and
			// timestamp can return after its group ends, and two consecutive
			// groups can merge into one.
			var records []Record
			for range 40 {
				size := groupSizes[rng.IntN(len(groupSizes))]
				// The number of distinct lines decides how many records are
				// duplicates, or share a line but not metadata.
				lineCount := []int{1, 4, max(1, size/2), 2 * size}[rng.IntN(4)]
				streamID, groupTS := int64(rng.IntN(3)), ts.Add(time.Duration(rng.IntN(3))*time.Second)
				for range size {
					line := fmt.Sprintf("line %d", rng.IntN(lineCount))
					records = append(records, Record{StreamID: streamID, Timestamp: groupTS, Line: []byte(line), Metadata: metadatas[rng.IntN(len(metadatas))]})
				}
			}

			var got DuplicateTracker
			var want linearDuplicateTracker
			for i, rec := range records {
				require.Equal(t, want.IsDuplicate(rec), got.IsDuplicate(rec), "record %d", i)
			}
			require.Equal(t, want.duplicates, got.Duplicates())
		})
	}
}

func TestDuplicateTracker_IndexKeyCollisions(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	var c DuplicateTracker
	c.startGroup(testRecord(1, ts, ""))
	// add does what IsDuplicate does, for a record whose line hash is forced.
	add := func(r trackedRecord) bool {
		if c.seenInGroup(r) {
			return false
		}
		c.groupRecords = append(c.groupRecords, r)
		return true
	}
	colliding := func(line string) trackedRecord {
		r := newTrackedRecord(testRecord(1, ts, line))
		r.lineHash = 42
		return r
	}

	for _, rec := range distinctRecords(1, ts, indexThreshold) {
		require.True(t, add(newTrackedRecord(rec)))
	}
	require.True(t, add(colliding("a")))
	require.True(t, add(colliding("b")))
	require.False(t, add(colliding("a")), "a duplicate behind another record with its key")
	require.False(t, add(colliding("b")))
	require.NotEmpty(t, c.index)
}

func TestDuplicateTracker_IndexesMetadata(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// One line with many metadata values must not put every record under one
	// key, or the check is quadratic again.
	var c DuplicateTracker
	for i := range 1000 {
		require.False(t, c.IsDuplicate(testRecord(1, ts, "a", "trace_id", fmt.Sprint(i))))
	}
	require.NotEmpty(t, c.prev)
	require.Len(t, c.index, len(c.prev))
}

func TestDuplicateTracker_ReleasesLargeIndex(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name          string
		groupSize     int
		wantIndexKept bool
	}{
		{name: "keeps a small index for the next group", groupSize: indexThreshold + 1, wantIndexKept: true},
		{name: "drops a large index when the group ends", groupSize: 2 * maxRetainedIndex, wantIndexKept: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c DuplicateTracker
			for _, rec := range distinctRecords(1, ts, tt.groupSize) {
				c.IsDuplicate(rec)
			}
			require.NotEmpty(t, c.index)

			c.IsDuplicate(testRecord(2, ts, "a"))
			require.Equal(t, tt.wantIndexKept, c.index != nil)
			require.Empty(t, c.index)
			require.Empty(t, c.prev)
		})
	}
}

// BenchmarkDuplicateTracker tracks 100,000 distinct records split into groups
// of one stream and timestamp. Large groups come from streams whose timestamps
// fall on coarse boundaries.
func BenchmarkDuplicateTracker(b *testing.B) {
	const recordCount = 100_000
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	levels := []string{"info", "warn", "error", "debug", "unknown"}

	for _, groupSize := range []int{1, 2, 16, 64, 128, 1_000, 100_000} {
		records := make([]Record, recordCount)
		for i := range records {
			records[i] = Record{
				StreamID:  1,
				Timestamp: ts.Add(time.Duration(i/groupSize) * 10 * time.Second),
				Metadata:  labels.FromStrings("detected_level", levels[i%len(levels)]),
				Line:      fmt.Appendf(nil, "ts=2026-01-01T00:00:00Z level=info msg=\"synthetic line\" id=%012d pad=abcdefgh", i),
			}
		}

		b.Run(fmt.Sprintf("group_size=%d", groupSize), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var tracker DuplicateTracker
				for _, rec := range records {
					tracker.IsDuplicate(rec)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*recordCount), "ns/record")
		})
	}
}

// BenchmarkBuildTable_DropDuplicates builds a table of 50,000 records with
// duplicate dropping on. One record in 100 repeats an earlier record of its
// stream and timestamp.
func BenchmarkBuildTable_DropDuplicates(b *testing.B) {
	const recordCount = 50_000
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewPCG(1, 2))

	records := make([]Record, 0, recordCount)
	for i := range recordCount {
		line := make([]byte, 480)
		for j := range line {
			line[j] = byte('a' + rng.IntN(26))
		}
		if i%100 == 99 {
			line = records[i-1].Line
		}
		records = append(records, Record{
			StreamID:  int64(i % 400),
			Timestamp: ts.Add(time.Duration(i/400) * time.Second),
			Line:      line,
			Metadata:  labels.FromStrings("pod", fmt.Sprintf("pod-%d", rng.IntN(1000)), "trace_id", fmt.Sprintf("%016x", rng.Uint64())),
		})
		if i%100 == 99 {
			records[i].StreamID = records[i-1].StreamID
			records[i].Timestamp = records[i-1].Timestamp
			records[i].Metadata = records[i-1].Metadata
		}
	}

	input := make([]Record, len(records))
	var buf tableBuffer
	b.ReportAllocs()
	for b.Loop() {
		copy(input, records)
		_ = buildTable(&buf, 1<<20, 10000, nil, input, SortStreamASC, true)
	}
}

func TestBuildTable_DropDuplicates(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	records := func() []Record {
		return []Record{
			testRecord(1, ts, "a", "trace_id", "1"),
			testRecord(1, ts, "b", "trace_id", "2", "user", "x"),
			testRecord(1, ts, "a", "trace_id", "1"),
			testRecord(1, ts, "a", "trace_id", "3"),
			testRecord(2, ts, "a", "trace_id", "1"),
		}
	}
	want := []string{
		"1 a trace_id=1",
		"1 a trace_id=3",
		"1 b trace_id=2 user=x",
		"2 a trace_id=1",
	}

	sortOrders := map[string]SortOrder{
		"stream":    SortStreamASC,
		"timestamp": SortTimestampDESC,
		"schema":    SortSchemaASC,
	}
	for name, sortOrder := range sortOrders {
		t.Run("drops a non-adjacent duplicate and keeps each row's metadata when sorted by "+name, func(t *testing.T) {
			table := buildTable(&tableBuffer{}, pageSize, pageRows, nil, records(), sortOrder, true)
			require.ElementsMatch(t, want, readTableRows(t, table))
		})
	}

	t.Run("keeps every record when dropping is off", func(t *testing.T) {
		table := buildTable(&tableBuffer{}, pageSize, pageRows, nil, records(), SortStreamASC, false)
		require.Len(t, readTableRows(t, table), 5)
	})
}

// readTableRows returns each row of table as "<stream ID> <line> <key=value>...",
// with metadata keys in sorted order and null metadata omitted.
func readTableRows(t *testing.T, table *table) []string {
	t.Helper()

	columns := []dataset.Column{table.StreamID, table.Message}
	for _, md := range table.Metadatas {
		columns = append(columns, md)
	}
	r := dataset.NewRowReader(dataset.RowReaderOptions{Dataset: table, ProjectedColumns: columns})
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Open(context.Background()))

	rowCount := table.StreamID.Desc.RowsCount
	rows := make([]dataset.Row, rowCount)
	n, err := r.Read(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, rowCount, n)

	out := make([]string, 0, n)
	for _, row := range rows {
		fields := []string{fmt.Sprint(row.Values[0].Int64()), string(row.Values[1].Binary())}
		var metadata []string
		for i, md := range table.Metadatas {
			if v := row.Values[2+i]; !v.IsNil() {
				metadata = append(metadata, md.Desc.Tag+"="+string(v.Binary()))
			}
		}
		slices.Sort(metadata)
		out = append(out, strings.Join(append(fields, metadata...), " "))
	}
	return out
}
