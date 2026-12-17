package logsobj

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/result"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/validation"
)

var testBuilderConfig = BuilderBaseConfig{
	TargetPageSize:    2048,
	TargetObjectSize:  1 << 20, // 1 MiB
	TargetSectionSize: 8 << 10, // 8 KiB
}

const testTenant = "t1"

func TestBuilder(t *testing.T) {
	testStreams := []logproto.Stream{
		{
			Labels: `{cluster="test",app="foo"}`,
			Entries: []push.Entry{
				{
					Timestamp: time.Unix(10, 0).UTC(),
					Line:      "hello",
					StructuredMetadata: push.LabelsAdapter{
						{Name: "trace_id", Value: "123"},
					},
				},
				{
					Timestamp: time.Unix(5, 0).UTC(),
					Line:      "hello again",
					StructuredMetadata: push.LabelsAdapter{
						{Name: "trace_id", Value: "456"},
						{Name: "span_id", Value: "789"},
					},
				},
			},
		},
		{
			Labels: `{cluster="test",app="bar"}`,
			Entries: []push.Entry{
				{
					Timestamp: time.Unix(15, 0).UTC(),
					Line:      "world",
					StructuredMetadata: push.LabelsAdapter{
						{Name: "trace_id", Value: "abc"},
					},
				},
				{
					Timestamp: time.Unix(20, 0).UTC(),
					Line:      "world again",
					StructuredMetadata: push.LabelsAdapter{
						{Name: "trace_id", Value: "def"},
						{Name: "span_id", Value: "ghi"},
					},
				},
			},
		},
	}

	t.Run("Build", func(t *testing.T) {
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)

		for _, entry := range testStreams {
			require.NoError(t, builder.Append(entry, time.Now()))
		}
		obj, closer, err := builder.flushWithoutLayout()
		require.NoError(t, err)
		defer closer.Close()

		require.Equal(t, 1, obj.Sections().Count(streams.CheckSection))
		require.Equal(t, 1, obj.Sections().Count(logs.CheckSection))

		for _, sec := range obj.Sections().Filter(streams.CheckSection) {
			streamSec, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamSec) {
				stream, err := res.Value()
				require.NoError(t, err)
				require.Equal(t, int64(streams.DefaultShardLayout().BucketFromLabels(stream.Labels)), stream.ShardBucket)
				require.GreaterOrEqual(t, stream.ShardBucket, int64(0))
				require.Less(t, stream.ShardBucket, int64(streams.DefaultShardLayout().Buckets()))
			}
		}
	})
}

func TestNewBuilder(t *testing.T) {
	t.Run("returns an error when the overrides are nil", func(t *testing.T) {
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), nil)
		require.EqualError(t, err, "tenant overrides must not be nil")
		require.Nil(t, builder)
	})

	t.Run("returns an error when the tenant is empty", func(t *testing.T) {
		builder, err := NewBuilder("", testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.EqualError(t, err, "tenant must not be empty")
		require.Nil(t, builder)
	})

	flush := func(t *testing.T, opts ...dataobj.BuilderOption) *dataobj.Object {
		t.Helper()
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{}, opts...)
		require.NoError(t, err)
		require.NoError(t, builder.Append(logproto.Stream{
			Labels:  `{app="foo"}`,
			Entries: []push.Entry{{Timestamp: time.Unix(10, 0).UTC(), Line: "hello"}},
		}, time.Now()))
		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		return obj
	}

	t.Run("builds objects that record level 0 when it has no options", func(t *testing.T) {
		info, ok := flush(t).SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.Uncompacted, info)
	})

	t.Run("builds objects with the size-leveled compaction of the options", func(t *testing.T) {
		info, ok := flush(t, dataobj.WithSizeLeveledCompaction(dataobj.SizeLeveledCompaction{Level: 1})).SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.SizeLeveledCompaction{Level: 1}, info)
	})
}

// TestBuilder_Append ensures that appending to the buffer eventually reports
// that the buffer is full.
func TestBuilder_Append(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
	require.NoError(t, err)

	tenant := testTenant

	for {
		require.NoError(t, ctx.Err())

		// Append until the builder reports that it is full.
		if builder.EstimatedCompressedSizeExceedsTarget() {
			break
		}

		require.NoError(t, builder.Append(logproto.Stream{
			Labels: `{cluster="test",app="foo"}`,
			Entries: []push.Entry{{
				Timestamp: time.Now().UTC(),
				Line:      strings.Repeat("a", 1024),
			}},
		}, time.Now()))
	}

	obj, closer, err := builder.flushWithoutLayout()
	require.NoError(t, err)
	defer closer.Close()

	// When a section builder is reset, which happens on flush, the
	// tenant is reset too. We must check that the tenant is added back
	// to the section builder otherwise tenant will be absent from successive
	// sections.
	secs := obj.Sections()
	require.Equal(t, 1, secs.Count(streams.CheckSection))
	require.Greater(t, secs.Count(logs.CheckSection), 1)
	for _, section := range secs.Filter(logs.CheckSection) {
		require.Equal(t, tenant, section.Tenant)
	}
}

func TestBuilder_AppendRecord(t *testing.T) {
	t.Run("reports full and sets the tenant on every logs section", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)

		tenant := testTenant

		lbs, err := syntax.ParseLabels(`{cluster="test",app="foo"}`)
		require.NoError(t, err)

		for {
			require.NoError(t, ctx.Err())

			// Append until the builder reports that it is full.
			if builder.EstimatedCompressedSizeExceedsTarget() {
				break
			}

			require.NoError(t, builder.AppendRecord(lbs, logs.Record{
				Timestamp: time.Now().UTC(),
				Line:      bytes.Repeat([]byte("a"), 1024),
			}, time.Now()))
		}

		obj, closer, err := builder.flushWithoutLayout()
		require.NoError(t, err)
		defer closer.Close()

		// When a section builder is reset, which happens on flush, the
		// tenant is reset too. We must check that the tenant is added back
		// to the section builder otherwise tenant will be absent from successive
		// sections.
		secs := obj.Sections()
		require.Equal(t, 1, secs.Count(streams.CheckSection))
		require.Greater(t, secs.Count(logs.CheckSection), 1)
		for _, section := range secs.Filter(logs.CheckSection) {
			require.Equal(t, tenant, section.Tenant)
		}
	})

	t.Run("records the rows, size and time range of each stream", func(t *testing.T) {
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)

		base := time.Unix(100, 0).UTC()
		x := labels.FromStrings("app", "x")
		y := labels.FromStrings("app", "y")
		type stats struct {
			rows     int
			size     int64
			min, max time.Time
		}
		want := make(map[string]stats)
		for _, step := range []struct {
			ls   labels.Labels
			ts   time.Time
			line string
		}{
			{x, base.Add(2 * time.Second), "x-middle"},
			{x, base, "x-first"},
			{y, base.Add(time.Second), "y-only"},
			{x, base.Add(5 * time.Second), "x-last"},
		} {
			rec := logs.Record{Timestamp: step.ts, Line: []byte(step.line)}
			require.NoError(t, builder.AppendRecord(step.ls, rec, step.ts))

			app := step.ls.Get("app")
			s := want[app]
			if s.rows == 0 || step.ts.Before(s.min) {
				s.min = step.ts
			}
			if s.rows == 0 || step.ts.After(s.max) {
				s.max = step.ts
			}
			s.rows++
			s.size += rec.UncompressedSize()
			want[app] = s
		}

		obj, closer, err := builder.flushWithoutLayout()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		got := make(map[string]stats)
		for _, sec := range obj.Sections().Filter(streams.CheckSection) {
			streamSec, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamSec) {
				val, err := res.Value()
				require.NoError(t, err)
				got[val.Labels.Get("app")] = stats{
					rows: val.Rows,
					size: val.UncompressedSize,
					min:  val.MinTimestamp.UTC(),
					max:  val.MaxTimestamp.UTC(),
				}
			}
		}
		require.Equal(t, want, got)
	})
}

func TestBuilder_TimeRange(t *testing.T) {
	newBuilder := func(t *testing.T) *Builder {
		t.Helper()
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		return builder
	}
	appendAt := func(t *testing.T, builder *Builder, ls labels.Labels, ts time.Time) {
		t.Helper()
		require.NoError(t, builder.AppendRecord(ls, logs.Record{Timestamp: ts, Line: []byte("line")}, ts))
	}

	t.Run("returns the tenant and a zero range on an empty builder", func(t *testing.T) {
		require.Equal(t, dataobj.TimeRange{Tenant: testTenant}, newBuilder(t).TimeRange())
	})

	t.Run("spans the entries of every stream", func(t *testing.T) {
		builder := newBuilder(t)
		appendAt(t, builder, labels.FromStrings("app", "x"), time.Unix(200, 0).UTC())
		appendAt(t, builder, labels.FromStrings("app", "y"), time.Unix(100, 0).UTC())
		appendAt(t, builder, labels.FromStrings("app", "x"), time.Unix(300, 0).UTC())

		require.Equal(t, dataobj.TimeRange{
			Tenant:  testTenant,
			MinTime: time.Unix(100, 0).UTC(),
			MaxTime: time.Unix(300, 0).UTC(),
		}, builder.TimeRange())
	})

	t.Run("returns a zero range after a flush", func(t *testing.T) {
		builder := newBuilder(t)
		appendAt(t, builder, labels.FromStrings("app", "x"), time.Unix(200, 0).UTC())
		_, closer, err := builder.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		require.Equal(t, dataobj.TimeRange{Tenant: testTenant}, builder.TimeRange())
	})
}

func TestBuilder_DropDuplicates(t *testing.T) {
	const tenant = "t1"
	ts := time.Unix(100, 0).UTC()

	// The sort assigns stream IDs in sort key order. appendedFirst sorts after
	// appendedSecond, so the sort swaps their IDs.
	sortKey := func(ls labels.Labels) streams.SortKey {
		key, err := streamSortKey(ls, nil, streams.DefaultShardLayout())
		require.NoError(t, err)
		return key
	}
	appendedFirst, appendedSecond := labels.FromStrings("app", "x"), labels.FromStrings("app", "y")
	if streams.CompareSortKey(sortKey(appendedFirst), sortKey(appendedSecond)) < 0 {
		appendedFirst, appendedSecond = appendedSecond, appendedFirst
	}

	firstDuplicate := logs.Record{
		Timestamp: ts,
		Metadata:  labels.FromStrings("trace_id", "123"),
		Line:      []byte("first stream duplicate"),
	}
	secondDuplicate := logs.Record{
		Timestamp: ts,
		Line:      []byte("second stream duplicate, with a longer line"),
	}
	secondUnique := logs.Record{
		Timestamp: ts.Add(time.Second),
		Line:      []byte("second stream unique"),
	}

	type stats struct {
		rows int
		size int64
	}
	statsOf := func(recs ...logs.Record) stats {
		s := stats{rows: len(recs)}
		for _, rec := range recs {
			s.size += rec.UncompressedSize()
		}
		return s
	}

	newBuilder := func(t *testing.T, dropDuplicates bool) *Builder {
		cfg := testBuilderConfig
		cfg.DropDuplicates = dropDuplicates
		builder, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		return builder
	}

	appendRecords := func(t *testing.T, builder *Builder, ls labels.Labels, recs ...logs.Record) {
		for _, rec := range recs {
			require.NoError(t, builder.AppendRecord(ls, rec.Copy(), rec.Timestamp))
		}
	}

	// appendDuplicates appends firstDuplicate twice to appendedFirst, and
	// secondDuplicate three times plus secondUnique to appendedSecond. The
	// streams alternate, so each stream is appended to more than once.
	appendDuplicates := func(t *testing.T, builder *Builder) {
		appendRecords(t, builder, appendedFirst, firstDuplicate)
		appendRecords(t, builder, appendedSecond, secondDuplicate, secondUnique)
		appendRecords(t, builder, appendedFirst, firstDuplicate)
		appendRecords(t, builder, appendedSecond, secondDuplicate, secondDuplicate)
	}

	// appendSplitDuplicates appends firstDuplicate, then enough unique records
	// to exceed TargetSectionSize, then firstDuplicate again, all to
	// appendedFirst. It returns the records that a drop of duplicates keeps.
	appendSplitDuplicates := func(t *testing.T, builder *Builder) []logs.Record {
		kept := []logs.Record{firstDuplicate}
		appendRecords(t, builder, appendedFirst, firstDuplicate)
		for i := range int(testBuilderConfig.TargetSectionSize)/1024 + 1 {
			rec := logs.Record{Timestamp: ts.Add(time.Duration(i+1) * time.Second), Line: bytes.Repeat([]byte("a"), 1024)}
			appendRecords(t, builder, appendedFirst, rec)
			kept = append(kept, rec)
		}
		appendRecords(t, builder, appendedFirst, firstDuplicate)
		return kept
	}

	flushAndSort := func(t *testing.T, builder *Builder) *dataobj.Object {
		obj, closer, err := builder.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		return obj
	}

	readStreams := func(t *testing.T, obj *dataobj.Object) map[string]streams.Stream {
		got := make(map[string]streams.Stream)
		for _, sec := range obj.Sections().Filter(streams.CheckSection) {
			streamSec, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamSec) {
				val, err := res.Value()
				require.NoError(t, err)
				got[val.Labels.String()] = val
			}
		}
		return got
	}

	readStats := func(t *testing.T, obj *dataobj.Object) map[string]stats {
		got := make(map[string]stats)
		for key, stream := range readStreams(t, obj) {
			got[key] = stats{rows: stream.Rows, size: stream.UncompressedSize}
		}
		return got
	}

	t.Run("FlushAndSort excludes dropped duplicates from the stats of each stream", func(t *testing.T) {
		builder := newBuilder(t, true)
		appendDuplicates(t, builder)

		obj := flushAndSort(t, builder)

		require.ElementsMatch(t, []string{
			string(firstDuplicate.Line),
			string(secondDuplicate.Line),
			string(secondUnique.Line),
		}, recordLines(t, obj, tenant))

		got := readStreams(t, obj)
		require.Equal(t, int64(2), got[appendedFirst.String()].ID, "the sort must swap the stream IDs")
		require.Equal(t, map[string]stats{
			appendedFirst.String():  statsOf(firstDuplicate),
			appendedSecond.String(): statsOf(secondDuplicate, secondUnique),
		}, readStats(t, obj))
		require.Equal(t, ts, got[appendedFirst.String()].MinTimestamp.UTC())
		require.Equal(t, ts, got[appendedFirst.String()].MaxTimestamp.UTC())
		require.Equal(t, ts, got[appendedSecond.String()].MinTimestamp.UTC())
		require.Equal(t, secondUnique.Timestamp, got[appendedSecond.String()].MaxTimestamp.UTC())
	})

	t.Run("FlushAndSort excludes a duplicate split across logs sections from the stream stats", func(t *testing.T) {
		unsorted := newBuilder(t, true)
		appendSplitDuplicates(t, unsorted)
		unsortedObj, closer, err := unsorted.flushWithoutLayout()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		var sectionsWithDuplicate int
		for _, sec := range unsortedObj.Sections().Filter(logs.CheckSection) {
			for res := range iterLogsSection(t, sec) {
				val, err := res.Value()
				require.NoError(t, err)
				if bytes.Equal(val.Line, firstDuplicate.Line) {
					sectionsWithDuplicate++
				}
			}
		}
		require.Equal(t, 2, sectionsWithDuplicate, "each copy of the duplicate must start in its own logs section")

		builder := newBuilder(t, true)
		kept := appendSplitDuplicates(t, builder)
		appendRecords(t, builder, appendedSecond, secondDuplicate, secondDuplicate)

		obj := flushAndSort(t, builder)

		require.Len(t, recordLines(t, obj, tenant), len(kept)+1)
		require.Equal(t, map[string]stats{
			appendedFirst.String():  statsOf(kept...),
			appendedSecond.String(): statsOf(secondDuplicate),
		}, readStats(t, obj))
	})

	t.Run("FlushAndSort keeps and counts duplicates when DropDuplicates is unset", func(t *testing.T) {
		builder := newBuilder(t, false)
		appendDuplicates(t, builder)

		obj := flushAndSort(t, builder)

		require.Len(t, recordLines(t, obj, tenant), 6)
		require.Equal(t, map[string]stats{
			appendedFirst.String():  statsOf(firstDuplicate, firstDuplicate),
			appendedSecond.String(): statsOf(secondDuplicate, secondDuplicate, secondDuplicate, secondUnique),
		}, readStats(t, obj))
	})

	t.Run("Flush returns an error, counts a failure and resets the builder when DropDuplicates is set", func(t *testing.T) {
		builder := newBuilder(t, true)
		appendRecords(t, builder, appendedFirst, firstDuplicate)

		obj, closer, err := builder.Flush()
		require.ErrorIs(t, err, ErrFlushDropDuplicates)
		require.Nil(t, obj)
		require.Nil(t, closer)
		require.Equal(t, 1.0, testutil.ToFloat64(builder.metrics.flushFailures))

		_, _, err = builder.FlushAndSort(t.Context())
		require.ErrorIs(t, err, ErrBuilderEmpty)
	})

	t.Run("Flush returns ErrBuilderEmpty on an empty builder when DropDuplicates is set", func(t *testing.T) {
		builder := newBuilder(t, true)

		_, _, err := builder.Flush()
		require.ErrorIs(t, err, ErrBuilderEmpty)
		require.Zero(t, testutil.ToFloat64(builder.metrics.flushFailures))
	})
}

// TestBuilder_EarliestRecordTime ensures the builder tracks the earliest
// record time seen across appends and resets it when the builder is reset.
func TestBuilder_EarliestRecordTime(t *testing.T) {
	newStream := func() logproto.Stream {
		return logproto.Stream{
			Labels:  `{cluster="test",app="foo"}`,
			Entries: []push.Entry{{Timestamp: time.Unix(0, 0).UTC(), Line: "hello"}},
		}
	}

	t.Run("zero on an empty builder", func(t *testing.T) {
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		require.True(t, builder.GetEarliestRecordTime().IsZero())
	})

	t.Run("set on first append", func(t *testing.T) {
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)

		recTime := time.Unix(100, 0).UTC()
		require.NoError(t, builder.Append(newStream(), recTime))
		require.Equal(t, recTime, builder.GetEarliestRecordTime())
	})

	t.Run("tracks the minimum across appends", func(t *testing.T) {
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)

		require.NoError(t, builder.Append(newStream(), time.Unix(100, 0).UTC()))
		// A later record must not move the earliest time forward.
		require.NoError(t, builder.Append(newStream(), time.Unix(200, 0).UTC()))
		require.Equal(t, time.Unix(100, 0).UTC(), builder.GetEarliestRecordTime())
		// An earlier record must move the earliest time backward.
		require.NoError(t, builder.Append(newStream(), time.Unix(50, 0).UTC()))
		require.Equal(t, time.Unix(50, 0).UTC(), builder.GetEarliestRecordTime())
	})

	t.Run("reset on Reset", func(t *testing.T) {
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)

		require.NoError(t, builder.Append(newStream(), time.Unix(100, 0).UTC()))
		builder.Reset()
		require.True(t, builder.GetEarliestRecordTime().IsZero())
	})

	t.Run("reset on Flush", func(t *testing.T) {
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)

		require.NoError(t, builder.Append(newStream(), time.Unix(100, 0).UTC()))
		_, closer, err := builder.flushWithoutLayout()
		require.NoError(t, err)
		defer closer.Close()
		require.True(t, builder.GetEarliestRecordTime().IsZero())
	})
}

func testFlushAndSortOrder(t *testing.T) {
	builder, _ := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
	sortBuilder, _ := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})

	type copiedRecord struct {
		timestamp int64
		line      string
		metadata  string
	}

	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)
	numRows := 16 // 16 rows with 1KiB each line and 8KiB section size ~> 2 logs sections
	expectedRecords := make(map[copiedRecord]int)

	appendRecord := func(i int) {
		timestamp := now.Add(time.Duration(i%8) * time.Second)
		line := fmt.Sprintf("%02d/", i) + strings.Repeat("a", 1024)
		metadata := fmt.Sprintf("metadata-%02d", i)
		record := copiedRecord{
			timestamp: timestamp.UnixNano(),
			line:      line,
			metadata:  metadata,
		}
		for _, b := range []*Builder{builder, sortBuilder} {
			err := b.Append(logproto.Stream{
				Labels: `{cluster="test",app="foo"}`,
				Entries: []push.Entry{{
					Timestamp: timestamp,
					Line:      line,
					StructuredMetadata: []push.LabelAdapter{{
						Name:  "sequence",
						Value: metadata,
					}},
				}},
			}, timestamp)
			require.NoError(t, err)
		}
		expectedRecords[record]++
	}

	for i := range numRows {
		appendRecord(i)
	}

	// Repeat a row after enough data has been appended to place the two
	// copies in different source sections.
	appendRecord(0)

	obj1, closer1, err := builder.flushWithoutLayout()
	require.NoError(t, err)
	defer closer1.Close()

	obj2, closer2, err := sortBuilder.FlushAndSort(t.Context())
	require.NoError(t, err)
	defer closer2.Close()

	require.Equal(
		t,
		obj1.Sections().Count(streams.CheckSection),
		obj2.Sections().Count(streams.CheckSection),
		"objects have different amount of streams sections",
	)
	require.Equal(
		t,
		obj1.Sections().Count(logs.CheckSection),
		obj2.Sections().Count(logs.CheckSection),
		"objects have different amount of logs sections",
	)

	// Assert DESC timestamp ordering across the sections
	actualRecords := make(map[copiedRecord]int)
	prevTs := time.Unix(0, math.MaxInt64)
	for _, sec := range obj2.Sections().Filter(logs.CheckSection) {
		for res := range iterLogsSection(t, sec) {
			val, err := res.Value()
			require.NoError(t, err)
			require.LessOrEqual(t, val.Timestamp, prevTs)
			prevTs = val.Timestamp
			actualRecords[copiedRecord{
				timestamp: val.Timestamp.UnixNano(),
				line:      string(val.Line),
				metadata:  val.Metadata.Get("sequence"),
			}]++
		}
	}
	require.Equal(t, expectedRecords, actualRecords)
}

func testFlushAndSortShardBuckets(t *testing.T) {
	const (
		tenant      = "t1"
		streamCount = 16
	)
	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)
	overrides := tenantOverrides{tenant: {"label:app"}}

	newFilledBuilder := func(t *testing.T, builderOverrides TenantOverrides) *Builder {
		t.Helper()
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), builderOverrides)
		require.NoError(t, err)
		for i := range streamCount {
			require.NoError(t, builder.Append(logproto.Stream{
				Labels:  fmt.Sprintf(`{app="app-%d", cluster="test"}`, i),
				Entries: []push.Entry{{Timestamp: now, Line: "line"}},
			}, now))
		}
		return builder
	}

	bucketsByLabels := func(t *testing.T, obj *dataobj.Object) map[string]int64 {
		t.Helper()
		buckets := map[string]int64{}
		for _, sec := range obj.Sections().Filter(streams.CheckSection) {
			streamsSection, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamsSection) {
				stream, err := res.Value()
				require.NoError(t, err)
				buckets[stream.Labels.String()] = stream.ShardBucket
			}
		}
		return buckets
	}

	t.Run("keeps the bucket that the build gave every stream, without computing it again", func(t *testing.T) {
		built, builtCloser, err := newFilledBuilder(t, overrides).flushWithoutLayout()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, builtCloser.Close()) })
		sorted, sortedCloser, err := newFilledBuilder(t, overrides).FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sortedCloser.Close()) })

		builtBuckets := bucketsByLabels(t, built)
		require.Len(t, builtBuckets, streamCount)
		require.Equal(t, builtBuckets, bucketsByLabels(t, sorted))

		distinctBuckets := map[int64]struct{}{}
		for _, bucket := range builtBuckets {
			distinctBuckets[bucket] = struct{}{}
		}
		require.Greater(t, len(distinctBuckets), 1, "the streams must span several buckets, or a wrong bucket could go unseen")
	})

	t.Run("gives every stream the bucket of the shard layout of the tenant and records that layout", func(t *testing.T) {
		shardLayout := streams.MustShardLayoutFromBuckets(8)
		shardOverrides := &mutableOverrides{schema: []string{"label:app"}, shardLayout: &shardLayout}
		obj, closer, err := newFilledBuilder(t, shardOverrides).FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		requireStreamsLayout(t, obj, tenant, streams.NewLayout(shardLayout, []string{"label:app"}))

		got := bucketsByLabels(t, obj)
		require.Len(t, got, streamCount)
		distinctBuckets := map[int64]struct{}{}
		for streamLabels, bucket := range got {
			parsed, err := syntax.ParseLabels(streamLabels)
			require.NoError(t, err)
			require.Equal(t, int64(shardLayout.BucketFromLabels(parsed)), bucket, "bucket of stream %s", streamLabels)
			distinctBuckets[bucket] = struct{}{}
		}
		require.Greater(t, len(distinctBuckets), 1, "the streams must span several buckets, or a wrong bucket could go unseen")
	})

	t.Run("orders stream IDs by the sort key of the shard layout of the tenant", func(t *testing.T) {
		shardLayout := streams.MustShardLayoutFromBuckets(4)
		schema := []string{"label:app"}
		obj, closer, err := newFilledBuilder(t, &mutableOverrides{schema: schema, shardLayout: &shardLayout}).FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		var sorted []streams.Stream
		for _, sec := range obj.Sections().Filter(streams.CheckSection) {
			streamsSection, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamsSection) {
				stream, err := res.Value()
				require.NoError(t, err)
				sorted = append(sorted, stream)
			}
		}
		require.Len(t, sorted, streamCount)
		slices.SortFunc(sorted, func(a, b streams.Stream) int { return cmp.Compare(a.ID, b.ID) })

		sortKey := func(streamLabels labels.Labels) streams.SortKey {
			schemaKey, err := ComputeSchemaKey(streamLabels, schema)
			require.NoError(t, err)
			return shardLayout.NewSortKey(streamLabels, schemaKey)
		}
		for i := 1; i < len(sorted); i++ {
			require.LessOrEqual(t, streams.CompareSortKey(sortKey(sorted[i-1].Labels), sortKey(sorted[i].Labels)), 0,
				"stream %d must not sort after stream %d", sorted[i-1].ID, sorted[i].ID)
		}
	})
}

func BenchmarkBuilder_Append(b *testing.B) {
	const (
		streamCount = 64
		appends     = 1000
	)
	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)
	cfg := testBuilderConfig
	cfg.TargetSectionSize = 1 << 30
	cfg.TargetObjectSize = 1 << 31

	streamsToAppend := make([]logproto.Stream, streamCount)
	for i := range streamsToAppend {
		streamsToAppend[i] = logproto.Stream{
			Labels:  fmt.Sprintf(`{cluster="test",app="app-%d",instance="i-%d"}`, i%8, i),
			Entries: []push.Entry{{Timestamp: now, Line: "a line of log text"}},
		}
	}

	// A batch of appends that switches stream on every call misses the cache of
	// the last stream. A batch of runs hits it.
	for _, bc := range []struct {
		name   string
		stream func(i int) logproto.Stream
	}{
		{"alternating streams", func(i int) logproto.Stream { return streamsToAppend[i%streamCount] }},
		{"runs of one stream", func(i int) logproto.Stream { return streamsToAppend[i/(appends/streamCount)%streamCount] }},
	} {
		b.Run(bc.name, func(b *testing.B) {
			builder, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
			require.NoError(b, err)

			for b.Loop() {
				for i := range appends {
					require.NoError(b, builder.Append(bc.stream(i), now))
				}
				b.StopTimer()
				builder.Reset()
				b.StartTimer()
			}
		})
	}
}

func BenchmarkBuilder_FlushAndSort(b *testing.B) {
	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)
	numRows := 768 << 10 // 786432 rows
	sizeOfRow := 1024
	apps := []string{"alpha", "bravo", "charlie", "delta"}
	instances := []string{"i-0", "i-1", "i-2"}

	// Pre-generate random lines so they don't compress away.
	// 256 unique lines reused round-robin keeps setup cheap
	// while defeating columnar compression.
	//
	// This is done to avoid all lines from ending up in a single section.
	// The sort is only exercised when it merges multiple input sections.
	const numLines = 256
	rng := rand.New(rand.NewSource(42))
	linePool := make([]string, numLines)
	for i := range linePool {
		buf := make([]byte, sizeOfRow)
		rng.Read(buf)
		linePool[i] = string(buf)
	}

	// Need ~128K rows per section to reach target size of 128 MiB.
	// ~6 logs sections would require ~768K rows.
	benchBaseCfg := BuilderBaseConfig{
		TargetPageSize:    2 << 20,   // 2 MiB
		TargetObjectSize:  128 << 20, // 128 MiB (compressed)
		TargetSectionSize: 128 << 20, // 128 MiB (uncompressed)
	}

	benchCases := []struct {
		name      string
		cfg       BuilderBaseConfig
		overrides TenantOverrides
		labels    func(i int) string
	}{
		{
			name:      "default_sort_schema",
			cfg:       benchBaseCfg,
			overrides: NoTenantOverrides{},
			labels: func(i int) string {
				app := apps[i%len(apps)]
				inst := instances[i%len(instances)]
				return fmt.Sprintf(`{cluster="test",app=%q,instance=%q}`, app, inst)
			},
		},
		{
			name:      "custom_sort_schema",
			cfg:       benchBaseCfg,
			overrides: tenantOverrides{testTenant: {"label:app"}},
			labels: func(i int) string {
				app := apps[i%len(apps)]
				inst := instances[i%len(instances)]
				return fmt.Sprintf(`{cluster="test",app=%q,instance=%q}`, app, inst)
			},
		},
	}

	for _, bc := range benchCases {
		b.Run(bc.name, func(b *testing.B) {
			builder, _ := NewBuilder(testTenant, bc.cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), bc.overrides)
			fill := func() {
				for i := range numRows {
					err := builder.Append(logproto.Stream{
						Labels: bc.labels(i),
						Entries: []push.Entry{{
							Timestamp: now.Add(time.Duration(i%8) * time.Second),
							Line:      linePool[i%numLines],
						}},
					}, now.Add(time.Duration(i%8)*time.Second))
					require.NoError(b, err)
				}
			}

			dataSize := numRows * sizeOfRow
			b.SetBytes(int64(dataSize))

			fill()
			obj, closer, err := builder.flushWithoutLayout()
			require.NoError(b, err)
			b.Logf("logs sections before the sort: %d", obj.Sections().Count(logs.CheckSection))
			require.NoError(b, closer.Close())

			for b.Loop() {
				b.StopTimer()
				fill()
				b.StartTimer()
				_, closer, err := builder.FlushAndSort(b.Context())
				require.NoError(b, err)
				require.NoError(b, closer.Close())
			}
		})
	}
}

// tenantOverrides maps tenant IDs to their schema labels. Every tenant has the
// default shard layout.
type tenantOverrides map[string][]string

func (m tenantOverrides) SortSchemaLabels(tenant string) []string { return m[tenant] }

func (m tenantOverrides) DataObjShardLayout(string) streams.ShardLayout {
	return streams.DefaultShardLayout()
}

// oneShardOverrides maps tenant IDs to their schema labels. Every tenant has
// one shard bucket, so logs sections order records by schema key, then by
// stream hash and stream ID, then by timestamp descending.
type oneShardOverrides map[string][]string

func (m oneShardOverrides) SortSchemaLabels(tenant string) []string { return m[tenant] }

func (m oneShardOverrides) DataObjShardLayout(string) streams.ShardLayout {
	return streams.MustShardLayoutFromBuckets(1)
}

// recordLines returns the lines of the records of tenant in obj, in the order
// of the logs sections.
func recordLines(t *testing.T, obj *dataobj.Object, tenant string) []string {
	t.Helper()
	var lines []string
	for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
		return logs.CheckSection(s) && s.Tenant == tenant
	}) {
		for res := range iterLogsSection(t, sec) {
			val, err := res.Value()
			require.NoError(t, err)
			lines = append(lines, string(val.Line))
		}
	}
	return lines
}

// limitsByTenant implements validation.TenantLimits for builder tests that
// need the real Overrides defaulting path.
type limitsByTenant map[string]*validation.Limits

func (m limitsByTenant) TenantLimits(userID string) *validation.Limits { return m[userID] }
func (m limitsByTenant) AllByUserID() map[string]*validation.Limits    { return m }

func testFlushAndSortSchema(t *testing.T) {
	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)

	makeCfg := func() BuilderBaseConfig {
		return BuilderBaseConfig{
			TargetPageSize:    2048,
			TargetObjectSize:  1 << 20,
			TargetSectionSize: 8 << 10,
		}
	}

	build := func(t *testing.T, cfg BuilderBaseConfig, tenant string, appVals []string, overrides TenantOverrides, sorted bool) *dataobj.Object {
		t.Helper()
		b, err := NewBuilder(tenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
		require.NoError(t, err)
		for _, app := range appVals {
			for i := range 4 {
				require.NoError(t, b.Append(logproto.Stream{
					Labels: fmt.Sprintf(`{app=%q}`, app),
					Entries: []push.Entry{{
						Timestamp: now.Add(time.Duration(i) * time.Second),
						Line:      fmt.Sprintf("%s-%d", app, i),
					}},
				}, now.Add(time.Duration(i)*time.Second)))
			}
		}
		flush := b.flushWithoutLayout
		if sorted {
			flush = func() (*dataobj.Object, io.Closer, error) { return b.FlushAndSort(t.Context()) }
		}
		obj, closer, err := flush()
		require.NoError(t, err)
		t.Cleanup(func() { closer.Close() })
		return obj
	}
	buildObj := func(t *testing.T, cfg BuilderBaseConfig, tenant string, appVals []string, overrides TenantOverrides) *dataobj.Object {
		t.Helper()
		return build(t, cfg, tenant, appVals, overrides, false)
	}
	buildSorted := func(t *testing.T, cfg BuilderBaseConfig, tenant string, appVals []string, overrides TenantOverrides) *dataobj.Object {
		t.Helper()
		return build(t, cfg, tenant, appVals, overrides, true)
	}

	appOrder := func(t *testing.T, obj *dataobj.Object, tenant string) []string {
		t.Helper()
		streamToApp := make(map[int64]string)
		for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
			return streams.CheckSection(s) && s.Tenant == tenant
		}) {
			streamSec, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamSec) {
				val, err := res.Value()
				require.NoError(t, err)
				streamToApp[val.ID] = val.Labels.Get("app")
			}
		}
		seen := make(map[string]bool)
		var order []string
		for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
			return logs.CheckSection(s) && s.Tenant == tenant
		}) {
			for res := range iterLogsSection(t, sec) {
				val, err := res.Value()
				require.NoError(t, err)
				app := streamToApp[val.StreamID]
				if !seen[app] {
					seen[app] = true
					order = append(order, app)
				}
			}
		}
		return order
	}

	timestampsDescWithinGroups := func(t *testing.T, obj *dataobj.Object, tenant string) {
		t.Helper()
		streamToApp := make(map[int64]string)
		for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
			return streams.CheckSection(s) && s.Tenant == tenant
		}) {
			streamSec, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamSec) {
				val, err := res.Value()
				require.NoError(t, err)
				streamToApp[val.ID] = val.Labels.Get("app")
			}
		}
		prevTS := make(map[string]time.Time)
		for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
			return logs.CheckSection(s) && s.Tenant == tenant
		}) {
			for res := range iterLogsSection(t, sec) {
				val, err := res.Value()
				require.NoError(t, err)
				app := streamToApp[val.StreamID]
				if prev, ok := prevTS[app]; ok {
					require.LessOrEqual(t, val.Timestamp.UnixNano(), prev.UnixNano(),
						"timestamps not DESC within app=%q", app)
				}
				prevTS[app] = val.Timestamp
			}
		}
	}

	newLimits := func(t *testing.T) TenantOverrides {
		t.Helper()
		var defaults validation.Limits
		defaults.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		overrides, err := validation.NewOverrides(defaults, limitsByTenant{
			"schema-tenant": {SortSchema: validation.SortSchema{"label:app"}},
		})
		require.NoError(t, err)
		return overrides
	}

	// labelOrder returns the values of label name in the order that the logs
	// sections of obj list them.
	labelOrder := func(t *testing.T, obj *dataobj.Object, name string) []string {
		t.Helper()
		streamToValue := make(map[int64]string)
		for _, sec := range obj.Sections().Filter(streams.CheckSection) {
			streamSec, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamSec) {
				val, err := res.Value()
				require.NoError(t, err)
				streamToValue[val.ID] = val.Labels.Get(name)
			}
		}
		seen := make(map[string]bool)
		var order []string
		for _, sec := range obj.Sections().Filter(logs.CheckSection) {
			for res := range iterLogsSection(t, sec) {
				val, err := res.Value()
				require.NoError(t, err)
				value := streamToValue[val.StreamID]
				if !seen[value] {
					seen[value] = true
					order = append(order, value)
				}
			}
		}
		return order
	}

	buildWithLimits := func(t *testing.T, tenant, labelName string) *dataobj.Object {
		t.Helper()
		b, err := NewBuilder(tenant, makeCfg(), nil, NewBuilderMetrics(), log.NewNopLogger(), newLimits(t))
		require.NoError(t, err)
		for _, name := range []string{"zoo", "alpha", "middle"} {
			for i := range 4 {
				ts := now.Add(time.Duration(i) * time.Second)
				require.NoError(t, b.Append(logproto.Stream{
					Labels:  fmt.Sprintf(`{%s=%q}`, labelName, name),
					Entries: []push.Entry{{Timestamp: ts, Line: name}},
				}, ts))
			}
		}
		obj, closer, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { closer.Close() })
		return obj
	}

	t.Run("sorts a tenant with a custom schema by app", func(t *testing.T) {
		obj := buildWithLimits(t, "schema-tenant", "app")

		requireStreamsLayout(t, obj, "schema-tenant", streams.NewLayout(streams.DefaultShardLayout(), []string{"label:app"}))
		require.Equal(t, expectedLabelOrder(t, []string{"zoo", "alpha", "middle"}, "app", []string{"label:app"}), appOrder(t, obj, "schema-tenant"))
		timestampsDescWithinGroups(t, obj, "schema-tenant")
	})

	t.Run("sorts a tenant without a custom schema by service_name", func(t *testing.T) {
		obj := buildWithLimits(t, "default-tenant", "service_name")

		// default-tenant has no per-tenant override, so Overrides.SortSchemaLabels
		// returns the limits default (label:service_name).
		requireStreamsLayout(t, obj, "default-tenant", streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service_name"}))
		require.Equal(t, expectedLabelOrder(t, []string{"alpha", "middle", "zoo"}, "service_name", []string{"label:service_name"}), labelOrder(t, obj, "service_name"))
	})

	t.Run("records the layout of the tenant in the streams section", func(t *testing.T) {
		cfg := makeCfg()
		overrides := tenantOverrides{"t1": {"label:app"}}
		obj2 := buildSorted(t, cfg, "t1", []string{"b", "a"}, overrides)

		requireStreamsLayout(t, obj2, "t1", streams.NewLayout(streams.DefaultShardLayout(), []string{"label:app"}))

		require.Equal(t, expectedLabelOrder(t, []string{"b", "a"}, "app", []string{"label:app"}), appOrder(t, obj2, "t1"))
		timestampsDescWithinGroups(t, obj2, "t1")
	})

	t.Run("flush without sort writes logs sections that are each in schema order", func(t *testing.T) {
		cfg := makeCfg()
		overrides := tenantOverrides{"t1": {"label:app"}}
		obj := buildObj(t, cfg, "t1", []string{"zoo", "alpha", "middle"}, overrides)

		streamToApp := make(map[int64]string)
		streamToShard := make(map[int64]uint32)
		for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
			return streams.CheckSection(s) && s.Tenant == "t1"
		}) {
			streamSec, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamSec) {
				val, err := res.Value()
				require.NoError(t, err)
				streamToApp[val.ID] = val.Labels.Get("app")
				streamToShard[val.ID] = uint32(val.ShardBucket)
			}
		}

		for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
			return logs.CheckSection(s) && s.Tenant == "t1"
		}) {
			var (
				prevApp      string
				prevShard    uint32
				prevStreamID int64
				prevTS       time.Time
				firstRecord  = true
			)
			for res := range iterLogsSection(t, sec) {
				val, err := res.Value()
				require.NoError(t, err)
				app := streamToApp[val.StreamID]
				shard := streamToShard[val.StreamID]
				if !firstRecord {
					switch {
					case shard != prevShard:
						require.GreaterOrEqual(t, shard, prevShard)
					case app != prevApp:
						require.GreaterOrEqual(t, app, prevApp)
					case val.StreamID != prevStreamID:
						require.GreaterOrEqual(t, val.StreamID, prevStreamID)
					default:
						require.LessOrEqual(t, val.Timestamp.UnixNano(), prevTS.UnixNano())
					}
				}
				prevApp = app
				prevShard = shard
				prevStreamID = val.StreamID
				prevTS = val.Timestamp
				firstRecord = false
			}
		}
	})

	t.Run("AppendRecord writes logs sections in schema order", func(t *testing.T) {
		b, err := NewBuilder(testTenant, makeCfg(), nil, NewBuilderMetrics(), log.NewNopLogger(), oneShardOverrides{"t1": {"label:app"}})
		require.NoError(t, err)

		for _, app := range []string{"zoo", "alpha", "middle"} {
			ls := labels.FromStrings("app", app)
			for i := range 2 {
				ts := now.Add(time.Duration(i) * time.Second)
				require.NoError(t, b.AppendRecord(ls, logs.Record{Timestamp: ts, Line: fmt.Appendf(nil, "%s-%d", app, i)}, ts))
			}
		}

		obj, closer, err := b.flushWithoutLayout()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		require.Equal(t, []string{"alpha-1", "alpha-0", "middle-1", "middle-0", "zoo-1", "zoo-0"}, recordLines(t, obj, "t1"))
	})

	t.Run("orders streams with the same schema key by stream hash", func(t *testing.T) {
		b, err := NewBuilder(testTenant, makeCfg(), nil, NewBuilderMetrics(), log.NewNopLogger(), oneShardOverrides{"t1": {"label:app"}})
		require.NoError(t, err)

		streamLabels := make([]labels.Labels, 0, 8)
		for i := range 8 {
			streamLabels = append(streamLabels, labels.FromStrings("app", "same", "id", strconv.Itoa(i)))
		}
		slices.SortFunc(streamLabels, func(a, b labels.Labels) int {
			return cmp.Compare(labels.StableHash(b), labels.StableHash(a))
		})
		for _, ls := range streamLabels {
			require.NoError(t, b.AppendRecord(ls, logs.Record{Timestamp: now, Line: []byte(ls.Get("id"))}, now))
		}

		want := make([]string, 0, len(streamLabels))
		for _, ls := range slices.Backward(streamLabels) {
			want = append(want, ls.Get("id"))
		}

		obj, closer, err := b.flushWithoutLayout()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		require.Equal(t, want, recordLines(t, obj, "t1"))
	})

	t.Run("orders streams by every label of a compound schema in order", func(t *testing.T) {
		cfg := makeCfg()
		overrides := tenantOverrides{testTenant: {"label:namespace", "label:app"}}
		b, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
		require.NoError(t, err)

		type entry struct{ ns, app string }
		for _, e := range []entry{{"ns-b", "app-z"}, {"ns-a", "app-z"}, {"ns-a", "app-a"}, {"ns-b", "app-a"}} {
			require.NoError(t, b.Append(logproto.Stream{
				Labels:  fmt.Sprintf(`{namespace=%q,app=%q}`, e.ns, e.app),
				Entries: []push.Entry{{Timestamp: now, Line: e.ns + "/" + e.app}},
			}, now))
		}
		obj2, closer2, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		defer closer2.Close()

		streamToLabels := make(map[int64][2]string)
		for _, sec := range obj2.Sections().Filter(func(s *dataobj.Section) bool {
			return streams.CheckSection(s) && s.Tenant == "t1"
		}) {
			streamSec, err := streams.Open(t.Context(), sec)
			require.NoError(t, err)
			for res := range streams.IterSection(t.Context(), streamSec) {
				val, err := res.Value()
				require.NoError(t, err)
				streamToLabels[val.ID] = [2]string{val.Labels.Get("namespace"), val.Labels.Get("app")}
			}
		}

		type pair [2]string
		seen := make(map[pair]bool)
		var got []pair
		for _, sec := range obj2.Sections().Filter(func(s *dataobj.Section) bool {
			return logs.CheckSection(s) && s.Tenant == "t1"
		}) {
			for res := range iterLogsSection(t, sec) {
				val, err := res.Value()
				require.NoError(t, err)
				p := pair(streamToLabels[val.StreamID])
				if !seen[p] {
					seen[p] = true
					got = append(got, p)
				}
			}
		}
		want := expectedPairsOrder(t, [][2]string{
			{"ns-b", "app-z"}, {"ns-a", "app-z"}, {"ns-a", "app-a"}, {"ns-b", "app-a"},
		}, []string{"label:namespace", "label:app"})
		gotPairs := make([][2]string, len(got))
		for i, p := range got {
			gotPairs[i] = p
		}
		require.Equal(t, want, gotPairs)
	})

	t.Run("assigns stream IDs in sort key order and keeps every stream and record", func(t *testing.T) {
		cfg := makeCfg()
		overrides := tenantOverrides{"t1": {"label:app"}}
		schemaLabels := []string{"label:app"}

		b, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
		require.NoError(t, err)
		sortBuilder, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
		require.NoError(t, err)

		streamsToAppend := []struct {
			app      string
			instance string
		}{
			{app: "zoo", instance: "b"},
			{app: "alpha", instance: "b"},
			{app: "middle", instance: "a"},
			{app: "alpha", instance: "a"},
			{app: "zoo", instance: "a"},
			{app: "middle", instance: "b"},
		}

		for streamIdx, stream := range streamsToAppend {
			entries := make([]push.Entry, 0, 3)
			for i := range 3 {
				ts := now.Add(time.Duration(i) * time.Second)
				entries = append(entries, push.Entry{
					Timestamp: ts,
					Line:      fmt.Sprintf("%s/%s/%d/%s", stream.app, stream.instance, i, strings.Repeat("x", 1024)),
					StructuredMetadata: push.LabelsAdapter{
						{Name: "trace_id", Value: fmt.Sprintf("trace-%d-%d", streamIdx, i)},
					},
				})
			}
			for _, builder := range []*Builder{b, sortBuilder} {
				require.NoError(t, builder.Append(logproto.Stream{
					Labels:  fmt.Sprintf(`{app=%q,instance=%q}`, stream.app, stream.instance),
					Entries: entries,
				}, now))
			}
		}

		obj1, closer1, err := b.flushWithoutLayout()
		require.NoError(t, err)
		defer closer1.Close()
		obj2, closer2, err := sortBuilder.FlushAndSort(t.Context())
		require.NoError(t, err)
		defer closer2.Close()

		type streamSnapshot struct {
			id     int64
			labels labels.Labels
		}
		readStreams := func(t *testing.T, obj *dataobj.Object) []streamSnapshot {
			t.Helper()

			var got []streamSnapshot
			for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
				return streams.CheckSection(s) && s.Tenant == "t1"
			}) {
				streamSec, err := streams.Open(t.Context(), sec)
				require.NoError(t, err)
				for res := range streams.IterSection(t.Context(), streamSec) {
					stream, err := res.Value()
					require.NoError(t, err)
					got = append(got, streamSnapshot{id: stream.ID, labels: stream.Labels})
				}
			}
			return got
		}

		type logSnapshot struct {
			streamID int64
			labels   labels.Labels
			ts       int64
			line     string
			metadata string
		}
		readLogs := func(t *testing.T, obj *dataobj.Object, streamByID map[int64]labels.Labels) []logSnapshot {
			t.Helper()

			var got []logSnapshot
			for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
				return logs.CheckSection(s) && s.Tenant == "t1"
			}) {
				for res := range iterLogsSection(t, sec) {
					record, err := res.Value()
					require.NoError(t, err)

					ls, ok := streamByID[record.StreamID]
					require.Truef(t, ok, "record references unknown stream ID %d", record.StreamID)
					got = append(got, logSnapshot{
						streamID: record.StreamID,
						labels:   ls,
						ts:       record.Timestamp.UnixNano(),
						line:     string(record.Line),
						metadata: record.Metadata.String(),
					})
				}
			}
			return got
		}

		streamsBefore := readStreams(t, obj1)
		streamsAfter := readStreams(t, obj2)
		require.Len(t, streamsAfter, len(streamsBefore))

		var beforeLabels, afterLabels []string
		for _, stream := range streamsBefore {
			beforeLabels = append(beforeLabels, stream.labels.String())
		}

		streamIDsAfter := make(map[int64]struct{}, len(streamsAfter))
		for i, stream := range streamsAfter {
			require.Equal(t, int64(i+1), stream.id)
			afterLabels = append(afterLabels, stream.labels.String())
			streamIDsAfter[stream.id] = struct{}{}

			if i > 0 {
				prevSchemaKey, err := ComputeSchemaKey(streamsAfter[i-1].labels, schemaLabels)
				require.NoError(t, err)
				prevKey := streams.DefaultShardLayout().NewSortKey(streamsAfter[i-1].labels, prevSchemaKey)

				currSchemaKey, err := ComputeSchemaKey(stream.labels, schemaLabels)
				require.NoError(t, err)
				currKey := streams.DefaultShardLayout().NewSortKey(stream.labels, currSchemaKey)
				require.LessOrEqual(t, streams.CompareSortKey(prevKey, currKey), 0)
			}
		}
		require.ElementsMatch(t, beforeLabels, afterLabels)

		logsBefore := readLogs(t, obj1, func() map[int64]labels.Labels {
			m := make(map[int64]labels.Labels, len(streamsBefore))
			for _, stream := range streamsBefore {
				m[stream.id] = stream.labels
			}
			return m
		}())
		logsAfter := readLogs(t, obj2, func() map[int64]labels.Labels {
			m := make(map[int64]labels.Labels, len(streamsAfter))
			for _, stream := range streamsAfter {
				m[stream.id] = stream.labels
			}
			return m
		}())

		contentCounts := func(records []logSnapshot) map[string]int {
			counts := make(map[string]int, len(records))
			for _, record := range records {
				key := fmt.Sprintf("%s\x00%d\x00%s\x00%s", record.labels.String(), record.ts, record.line, record.metadata)
				counts[key]++
			}
			return counts
		}
		require.Equal(t, contentCounts(logsBefore), contentCounts(logsAfter))

		for i, record := range logsAfter {
			_, ok := streamIDsAfter[record.streamID]
			require.Truef(t, ok, "record references unknown stream ID %d", record.streamID)

			if i == 0 {
				continue
			}
			prev := logsAfter[i-1]
			prevSchemaKey, err := ComputeSchemaKey(prev.labels, schemaLabels)
			require.NoError(t, err)
			prevKey := streams.DefaultShardLayout().NewSortKey(prev.labels, prevSchemaKey)

			currSchemaKey, err := ComputeSchemaKey(record.labels, schemaLabels)
			require.NoError(t, err)
			currKey := streams.DefaultShardLayout().NewSortKey(record.labels, currSchemaKey)

			switch {
			case streams.CompareSortKey(prevKey, currKey) != 0:
				require.LessOrEqual(t, streams.CompareSortKey(prevKey, currKey), 0)
			case prev.streamID != record.streamID:
				require.LessOrEqual(t, prev.streamID, record.streamID)
			default:
				require.LessOrEqual(t, record.ts, prev.ts)
			}
		}
	})

}

func expectedLabelOrder(t *testing.T, values []string, labelName string, schemaLabels []string) []string {
	t.Helper()
	keys := make([]streams.SortKey, 0, len(values))
	for _, v := range values {
		schemaKey, err := ComputeSchemaKey(labels.FromStrings(labelName, v), schemaLabels)
		require.NoError(t, err)
		k := streams.DefaultShardLayout().NewSortKey(labels.FromStrings(labelName, v), schemaKey)
		keys = append(keys, k)
	}
	slices.SortFunc(keys, streams.CompareSortKey)
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Labels.Get(labelName)
	}
	return out
}

func expectedPairsOrder(t *testing.T, values [][2]string, schemaLabels []string) [][2]string {
	t.Helper()
	keys := make([]streams.SortKey, 0, len(values))
	for _, v := range values {
		schemaKey, err := ComputeSchemaKey(labels.FromStrings("namespace", v[0], "app", v[1]), schemaLabels)
		require.NoError(t, err)
		k := streams.DefaultShardLayout().NewSortKey(labels.FromStrings("namespace", v[0], "app", v[1]), schemaKey)
		keys = append(keys, k)
	}
	slices.SortFunc(keys, streams.CompareSortKey)
	out := make([][2]string, len(keys))
	for i, k := range keys {
		out[i] = [2]string{k.Labels.Get("namespace"), k.Labels.Get("app")}
	}
	return out
}

func TestComputeSortKey(t *testing.T) {
	tests := []struct {
		name         string
		labels       labels.Labels
		schemaLabels []string
		want         string
		wantErr      bool
	}{
		{
			name:         "single label",
			labels:       labels.FromStrings("app", "foo"),
			schemaLabels: []string{"label:app"},
			want:         "foo",
		},
		{
			name:         "multiple labels",
			labels:       labels.FromStrings("namespace", "ns", "app", "foo"),
			schemaLabels: []string{"label:namespace", "label:app"},
			want:         "ns\x00foo",
		},
		{
			name:         "missing label",
			labels:       labels.FromStrings("app", "foo"),
			schemaLabels: []string{"label:missing"},
			want:         "",
		},
		{
			name:         "invalid fqn without colon",
			labels:       labels.FromStrings("app", "foo"),
			schemaLabels: []string{"app"},
			wantErr:      true,
		},
		{
			name:         "invalid fqn type",
			labels:       labels.FromStrings("app", "foo"),
			schemaLabels: []string{"metadata:app"},
			wantErr:      true,
		},
		{
			name:         "empty schema labels",
			labels:       labels.FromStrings("app", "foo"),
			schemaLabels: nil,
			want:         "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ComputeSchemaKey(tt.labels, tt.schemaLabels)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func iterLogsSection(t *testing.T, section *dataobj.Section) result.Seq[logs.Record] {
	t.Helper()
	ctx := t.Context()

	return result.Iter(func(yield func(logs.Record) bool) error {
		logsSection, err := logs.Open(ctx, section)
		if err != nil {
			return fmt.Errorf("opening section: %w", err)
		}
		for result := range logs.IterSection(ctx, logsSection) {
			if result.Err() != nil || !yield(result.MustValue()) {
				return result.Err()
			}
		}
		return nil
	})
}

// failingReadStore is a scratch store whose reads always fail. It records the
// handles removed from it so tests can tell that buffered sections were
// released.
type failingReadStore struct {
	inner   scratch.Store
	removed []scratch.Handle
}

func (s *failingReadStore) Put(p []byte) scratch.Handle { return s.inner.Put(p) }

func (s *failingReadStore) Read(scratch.Handle) (io.ReadSeekCloser, error) {
	return nil, errors.New("mock read error")
}

func (s *failingReadStore) Remove(h scratch.Handle) error {
	s.removed = append(s.removed, h)
	return s.inner.Remove(h)
}

func TestBuilder_FlushReturnsNoCloserOnError(t *testing.T) {
	store := &failingReadStore{inner: scratch.NewMemory()}
	builder, err := NewBuilder(testTenant, testBuilderConfig, store, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
	require.NoError(t, err)
	require.NoError(t, builder.Append(logproto.Stream{
		Labels:  `{cluster="test",app="foo"}`,
		Entries: []push.Entry{{Timestamp: time.Unix(10, 0).UTC(), Line: "hello"}},
	}, time.Now()))

	obj, closer, err := builder.flushWithoutLayout()
	require.Error(t, err)
	require.Nil(t, obj)
	require.Nil(t, closer)
	require.NotEmpty(t, store.removed, "the buffered sections must be released")
}

func TestBuilder_FlushResetsBuilder(t *testing.T) {
	stream := logproto.Stream{
		Labels:  `{cluster="test",app="foo"}`,
		Entries: []push.Entry{{Timestamp: time.Unix(10, 0).UTC(), Line: "hello"}},
	}

	tests := []struct {
		name    string
		store   scratch.Store
		wantErr string
	}{
		{
			name:  "resets the builder after a successful flush",
			store: scratch.NewMemory(),
		},
		{
			name:    "resets the builder after a failed flush",
			store:   &failingReadStore{inner: scratch.NewMemory()},
			wantErr: "building object",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder, err := NewBuilder(testTenant, testBuilderConfig, tt.store, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
			require.NoError(t, err)
			require.NoError(t, builder.Append(stream, time.Now()))

			_, closer, err := builder.flushWithoutLayout()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				defer closer.Close()
			}

			require.Zero(t, builder.GetEstimatedCompressedSize())
			_, _, err = builder.flushWithoutLayout()
			require.ErrorIs(t, err, ErrBuilderEmpty)
		})
	}
}

// mutableOverrides gives every tenant the same sort schema and shard layout.
// A test can change them between appends.
//
// A nil shardLayout means the default shard layout. The field is a pointer
// because the zero ShardLayout has one bucket, not the default count.
type mutableOverrides struct {
	schema      []string
	shardLayout *streams.ShardLayout
	schemaCalls int
	shardCalls  int
}

func (o *mutableOverrides) SortSchemaLabels(string) []string {
	o.schemaCalls++
	return o.schema
}

func (o *mutableOverrides) DataObjShardLayout(string) streams.ShardLayout {
	o.shardCalls++
	if o.shardLayout == nil {
		return streams.DefaultShardLayout()
	}
	return *o.shardLayout
}

func testFlushAndSortLayoutPerObject(t *testing.T) {
	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)
	appendStreams := func(t *testing.T, b *Builder, overrides *mutableOverrides, changeTo []string) {
		t.Helper()
		for i := range 4 {
			require.NoError(t, b.Append(logproto.Stream{
				Labels:  fmt.Sprintf(`{app="app-%d",cluster="c-%d"}`, i, 3-i),
				Entries: []push.Entry{{Timestamp: now, Line: "line"}},
			}, now))
			if i == 1 && changeTo != nil {
				overrides.schema = changeTo
			}
		}
	}
	requireSchema := func(t *testing.T, obj *dataobj.Object, want []string) {
		t.Helper()
		requireStreamsLayout(t, obj, "t1", streams.NewLayout(streams.DefaultShardLayout(), want))
	}

	t.Run("keeps the sort schema of the open object when the overrides change, and applies the change to the next object", func(t *testing.T) {
		overrides := &mutableOverrides{schema: []string{"label:app"}}
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
		require.NoError(t, err)

		appendStreams(t, b, overrides, []string{"label:cluster"})
		require.Equal(t, 1, overrides.schemaCalls, "the builder must read the overrides once per object")
		first, firstCloser, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, firstCloser.Close()) })
		requireSchema(t, first, []string{"label:app"})
		require.Equal(t, 1, overrides.schemaCalls, "the sort must not read the overrides")

		appendStreams(t, b, overrides, []string{"label:cluster"})
		second, secondCloser, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, secondCloser.Close()) })
		requireSchema(t, second, []string{"label:cluster"})
	})

	t.Run("sorts with the layout of the build when the overrides change before the flush", func(t *testing.T) {
		overrides := &mutableOverrides{schema: []string{"label:app"}}
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
		require.NoError(t, err)

		appendStreams(t, b, overrides, nil)
		overrides.schema = []string{"label:cluster"}
		obj, closer, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		requireSchema(t, obj, []string{"label:app"})
	})

	t.Run("keeps the shard layout of the open object when the overrides change, and applies the change to the next object", func(t *testing.T) {
		first, second := streams.MustShardLayoutFromBuckets(8), streams.MustShardLayoutFromBuckets(16)
		overrides := &mutableOverrides{schema: []string{"label:app"}, shardLayout: &first}
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
		require.NoError(t, err)

		for i := range 4 {
			require.NoError(t, b.Append(logproto.Stream{
				Labels:  fmt.Sprintf(`{app="app-%d"}`, i),
				Entries: []push.Entry{{Timestamp: now, Line: "line"}},
			}, now))
			if i == 1 {
				overrides.shardLayout = &second
			}
		}
		require.Equal(t, 1, overrides.shardCalls, "the builder must read the shard layout once per object")
		firstObj, firstCloser, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, firstCloser.Close()) })
		requireStreamsLayout(t, firstObj, "t1", streams.NewLayout(first, []string{"label:app"}))
		require.Equal(t, 1, overrides.shardCalls, "the sort must not read the shard layout")

		require.NoError(t, b.Append(logproto.Stream{
			Labels:  `{app="app-0"}`,
			Entries: []push.Entry{{Timestamp: now, Line: "line"}},
		}, now))
		secondObj, secondCloser, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, secondCloser.Close()) })
		requireStreamsLayout(t, secondObj, "t1", streams.NewLayout(second, []string{"label:app"}))
	})

	t.Run("applies a schema change to a stream that continues across the flush", func(t *testing.T) {
		oneShard := streams.MustShardLayoutFromBuckets(1)
		overrides := &mutableOverrides{schema: []string{"label:app"}, shardLayout: &oneShard}
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
		require.NoError(t, err)

		x := labels.FromStrings("app", "a", "cluster", "z")
		y := labels.FromStrings("app", "m", "cluster", "m")
		appendLine := func(ls labels.Labels, ts time.Time, line string) {
			require.NoError(t, b.AppendRecord(ls, logs.Record{Timestamp: ts, Line: []byte(line)}, ts))
		}

		appendLine(x, now, "first-object")
		_, firstCloser, err := b.flushWithoutLayout()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, firstCloser.Close()) })

		overrides.schema = []string{"label:cluster"}
		appendLine(x, now, "x-0")
		appendLine(y, now, "y")
		appendLine(x, now.Add(time.Second), "x-1")
		obj, closer, err := b.flushWithoutLayout()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		require.Equal(t, []string{"y", "x-1", "x-0"}, recordLines(t, obj, "t1"))
	})
}

func testFlushAndSortErrors(t *testing.T) {
	stream := logproto.Stream{
		Labels:  `{cluster="test",app="foo"}`,
		Entries: []push.Entry{{Timestamp: time.Unix(10, 0).UTC(), Line: "hello"}},
	}

	t.Run("returns ErrBuilderEmpty when nothing was appended", func(t *testing.T) {
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)

		obj, closer, err := b.FlushAndSort(t.Context())
		require.ErrorIs(t, err, ErrBuilderEmpty)
		require.Nil(t, obj)
		require.Nil(t, closer)
	})

	t.Run("returns nothing, counts the failure, and resets the builder when the sort fails", func(t *testing.T) {
		metrics := NewBuilderMetrics()
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, metrics, log.NewNopLogger(), tenantOverrides{testTenant: {"label:app"}})
		require.NoError(t, err)
		require.NoError(t, b.Append(stream, time.Now()))

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		obj, closer, err := b.FlushAndSort(ctx)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, obj)
		require.Nil(t, closer)
		require.Equal(t, 1.0, testutil.ToFloat64(metrics.flushFailures))
		require.Zero(t, b.GetEstimatedCompressedSize())
		require.Nil(t, b.streams)
		require.Nil(t, b.logs)
		_, _, err = b.FlushAndSort(t.Context())
		require.ErrorIs(t, err, ErrBuilderEmpty)
	})

	t.Run("returns the sorted object and counts a release failure when releasing the built object fails", func(t *testing.T) {
		metrics := NewBuilderMetrics()
		b, err := NewBuilder(testTenant, testBuilderConfig, &failingRemoveStore{Store: scratch.NewMemory()}, metrics, log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		require.NoError(t, b.Append(stream, time.Now()))

		obj, closer, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		require.NotNil(t, obj)
		t.Cleanup(func() { _ = closer.Close() })
		require.Equal(t, 1.0, testutil.ToFloat64(metrics.releaseFailures))
		require.Zero(t, testutil.ToFloat64(metrics.flushFailures))
	})

	t.Run("returns nothing and releases the buffered sections when the build fails", func(t *testing.T) {
		store := &failingReadStore{inner: scratch.NewMemory()}
		b, err := NewBuilder(testTenant, testBuilderConfig, store, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		require.NoError(t, b.Append(stream, time.Now()))

		obj, closer, err := b.FlushAndSort(t.Context())
		require.ErrorContains(t, err, "building object")
		require.Nil(t, obj)
		require.Nil(t, closer)
		require.NotEmpty(t, store.removed)
		_, _, err = b.FlushAndSort(t.Context())
		require.ErrorIs(t, err, ErrBuilderEmpty)
	})
}

func TestBuilder_FlushAndSort(t *testing.T) {
	t.Run("sorts the records object-wide and keeps every record", testFlushAndSortOrder)
	t.Run("keeps the shard bucket of every stream", testFlushAndSortShardBuckets)
	t.Run("orders streams by the sort schema of the tenant", testFlushAndSortSchema)
	t.Run("reads the layout once per object", testFlushAndSortLayoutPerObject)
	t.Run("returns errors and leaves the builder empty on failure", testFlushAndSortErrors)
	t.Run("cuts sections on the number of records", testFlushAndSortSectionRecords)
}

// failingRemoveStore is a scratch store whose removes always fail.
type failingRemoveStore struct {
	scratch.Store
}

func (s *failingRemoveStore) Remove(h scratch.Handle) error {
	_ = s.Store.Remove(h)
	return errors.New("mock remove error")
}

// requireStreamsLayout checks that the streams section of tenant in obj
// records want.
func requireStreamsLayout(t *testing.T, obj *dataobj.Object, tenant string, want streams.Layout) {
	t.Helper()
	var found int
	for _, sec := range obj.Sections().Filter(func(s *dataobj.Section) bool {
		return streams.CheckSection(s) && s.Tenant == tenant
	}) {
		opened, err := streams.Open(t.Context(), sec)
		require.NoError(t, err)
		got, ok, err := opened.Layout()
		require.NoError(t, err)
		require.True(t, ok, "the streams section must record a layout")
		require.Equal(t, want, got)
		found++
	}
	require.Equal(t, 1, found, "tenant %s must have one streams section", tenant)
}

func TestBuilder_FlushRecordsLayout(t *testing.T) {
	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)
	layouts := tenantLayouts{
		"t1": streams.NewLayout(streams.MustShardLayoutFromBuckets(8), []string{"label:app"}),
		"t2": streams.NewLayout(streams.MustShardLayoutFromBuckets(16), []string{"label:cluster"}),
	}
	newFilledBuilder := func(t *testing.T, tenant string) *Builder {
		t.Helper()
		b, err := NewBuilder(tenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), layouts)
		require.NoError(t, err)
		require.NoError(t, b.Append(logproto.Stream{
			Labels:  `{app="a",cluster="c"}`,
			Entries: []push.Entry{{Timestamp: now, Line: "line"}},
		}, now))
		return b
	}

	for tenant, layout := range layouts {
		t.Run("tenant "+tenant, func(t *testing.T) {
			t.Run("flushWithoutLayout records no layout and no start row in the streams section", func(t *testing.T) {
				obj, closer, err := newFilledBuilder(t, tenant).flushWithoutLayout()
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, closer.Close()) })

				require.Equal(t, 1, obj.Sections().Count(streams.CheckSection))
				for _, sec := range obj.Sections().Filter(streams.CheckSection) {
					opened, err := streams.Open(t.Context(), sec)
					require.NoError(t, err)
					_, ok, err := opened.Layout()
					require.NoError(t, err)
					require.False(t, ok)
					require.False(t, opened.HasColumn(streams.ColumnTypeStartRow))
				}
			})

			t.Run("Flush records the shard layout and the schema labels of the tenant", func(t *testing.T) {
				obj, closer, err := newFilledBuilder(t, tenant).Flush()
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, closer.Close()) })

				requireStreamsLayout(t, obj, tenant, layout)
			})

			t.Run("FlushAndSort records the shard layout and the schema labels of the tenant", func(t *testing.T) {
				obj, closer, err := newFilledBuilder(t, tenant).FlushAndSort(t.Context())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, closer.Close()) })

				requireStreamsLayout(t, obj, tenant, layout)
			})
		})
	}

	t.Run("Flush keeps the rows in stream ID order when the streams arrive in the sort key order of a non-default shard layout", func(t *testing.T) {
		layout := layouts["t1"]
		require.NotEqual(t, streams.DefaultShardLayout(), layout.ShardLayout(), "the tenant must have a non-default shard layout")

		// Flush expects the caller to append streams in sort key order. This is the sort key of the
		// layout of t1.
		sortKey := func(streamLabels labels.Labels) streams.SortKey {
			schemaKey, err := ComputeSchemaKey(streamLabels, layout.SchemaLabels())
			require.NoError(t, err)
			return layout.ShardLayout().NewSortKey(streamLabels, schemaKey)
		}
		var appended []labels.Labels
		for i := range 16 {
			appended = append(appended, labels.FromStrings("app", fmt.Sprintf("app-%d", i), "cluster", "test"))
		}

		// The builder numbers streams in append order, so the stream IDs ascend with the sort key.
		slices.SortFunc(appended, func(a, b labels.Labels) int { return streams.CompareSortKey(sortKey(a), sortKey(b)) })

		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), layouts)
		require.NoError(t, err)
		for _, streamLabels := range appended {
			require.NoError(t, b.AppendRecord(streamLabels, logs.Record{Timestamp: now, Line: []byte("line")}, now))
		}
		obj, closer, err := b.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		// Flush orders the rows by the stream key of each record, which starts with the shard bucket.
		// A bucket from another layout moves rows out of the append order, and so out of the stream
		// ID order.
		var streamIDs []int64
		for _, sec := range obj.Sections().Filter(logs.CheckSection) {
			for res := range iterLogsSection(t, sec) {
				record, err := res.Value()
				require.NoError(t, err)
				streamIDs = append(streamIDs, record.StreamID)
			}
		}
		require.Len(t, streamIDs, len(appended))
		require.True(t, slices.IsSorted(streamIDs), "rows must follow stream ID order: %v", streamIDs)
	})
}

func TestBuilder_Flush(t *testing.T) {
	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)

	lowHash, highHash := sameBucketStreamLabelsPair(t)
	first, second := labels.FromStrings("app", "x"), labels.FromStrings("app", "y")
	sortKey := func(ls labels.Labels) streams.SortKey {
		key, err := streamSortKey(ls, nil, streams.DefaultShardLayout())
		require.NoError(t, err)
		return key
	}
	if streams.CompareSortKey(sortKey(first), sortKey(second)) > 0 {
		first, second = second, first
	}

	newBuilder := func(t *testing.T) *Builder {
		t.Helper()
		builder, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		return builder
	}

	appendStreams := func(t *testing.T, order ...labels.Labels) *Builder {
		t.Helper()
		builder := newBuilder(t)
		for _, ls := range order {
			require.NoError(t, builder.AppendRecord(ls, logs.Record{Timestamp: now, Line: []byte("line")}, now))
		}
		return builder
	}

	t.Run("flushes streams that span several logs sections with the start row of each stream", func(t *testing.T) {
		builder := newBuilder(t)
		for _, ls := range []labels.Labels{first, second} {
			for i := range 300 {
				line := fmt.Sprintf("line %d %s", i, strings.Repeat("x", 64))
				require.NoError(t, builder.AppendRecord(ls, logs.Record{Timestamp: now.Add(time.Duration(i) * time.Second), Line: []byte(line)}, now))
			}
		}

		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		require.Greater(t, obj.Sections().Count(logs.CheckSection), 2, "a stream must span several logs sections")
		assertStreamStartRows(t, obj, testTenant)
	})

	t.Run("flushes streams of the same shard bucket in stable hash order", func(t *testing.T) {
		obj, closer, err := appendStreams(t, lowHash, highHash).Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		assertStreamStartRows(t, obj, testTenant)
	})

	tests := []struct {
		name  string
		order []labels.Labels
	}{
		{"returns an error when a stream sorts before the stream appended before it", []labels.Labels{second, first}},
		{"returns an error when a stream is appended again after another stream", []labels.Labels{first, second, first}},
		{"returns an error when streams of the same shard bucket are appended against the stable hash order", []labels.Labels{highHash, lowHash}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := appendStreams(t, tt.order...)

			obj, closer, err := builder.Flush()
			require.ErrorIs(t, err, ErrFlushOutOfOrder)
			require.Nil(t, obj)
			require.Nil(t, closer)
			require.Equal(t, 1.0, testutil.ToFloat64(builder.metrics.flushFailures))

			_, _, err = builder.Flush()
			require.ErrorIs(t, err, ErrBuilderEmpty)
		})
	}
}

func TestBuilder_SectionOrder(t *testing.T) {
	now := time.Date(2025, time.September, 17, 0, 0, 0, 0, time.UTC)

	// fill appends enough records of one stream to b to fill several logs
	// sections.
	fill := func(t *testing.T, b *Builder) {
		t.Helper()

		streamLabels := labels.FromStrings("app", "a", "cluster", "c")
		for i := range 2000 {
			line := fmt.Sprintf("line %d %s", i, strings.Repeat("x", 64))
			require.NoError(t, b.AppendRecord(streamLabels, logs.Record{Timestamp: now.Add(time.Duration(i) * time.Second), Line: []byte(line)}, now))
		}
	}

	newFilledBuilder := func(t *testing.T) *Builder {
		t.Helper()
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		fill(t, b)
		return b
	}

	// sectionTag is the kind and tenant of a section, for comparing orders.
	type sectionTag struct{ kind, tenant string }

	// requireSectionOrder checks that obj lists the streams section first,
	// then the logs sections.
	requireSectionOrder := func(t *testing.T, obj *dataobj.Object) {
		t.Helper()

		count := obj.Sections().Count(logs.CheckSection)
		require.Greater(t, count, 1, "the object must have several logs sections")
		want := []sectionTag{{"streams", testTenant}}
		for range count {
			want = append(want, sectionTag{"logs", testTenant})
		}

		var got []sectionTag
		for _, sec := range obj.Sections() {
			got = append(got, sectionTag{sec.Type.Kind, sec.Tenant})
		}
		require.Equal(t, want, got)
	}

	// requireCachedPrefixEndsAfterStreamsMetadata checks that the metadata
	// cache stores only the header, the file metadata, and the streams
	// metadata. This is true only when the streams metadata comes before all
	// logs metadata.
	requireCachedPrefixEndsAfterStreamsMetadata := func(t *testing.T, obj *dataobj.Object) {
		t.Helper()

		rc, err := obj.Reader(t.Context())
		require.NoError(t, err)
		raw, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())

		bucket := objstore.NewInMemBucket()
		require.NoError(t, bucket.Upload(t.Context(), "obj", bytes.NewReader(raw)))

		cache := &recordingMetadataCache{}
		opened, err := dataobj.FromBucket(t.Context(), bucket, "obj", 0, dataobj.WithMetadataCache(cache))
		require.NoError(t, err)

		var streamsMetadataSize int64
		for _, sec := range opened.Sections().Filter(streams.CheckSection) {
			streamsMetadataSize += sec.Reader.MetadataSize()
		}

		// The header is the magic and a 32-bit size. The size covers the
		// version and the file metadata that follow the header.
		fileMetadataEnd := 8 + int64(binary.LittleEndian.Uint32(raw[4:8]))
		require.Equal(t, fileMetadataEnd+streamsMetadataSize, int64(len(cache.region)))
	}

	t.Run("Flush puts the streams section before the logs sections appended earlier", func(t *testing.T) {
		obj, closer, err := newFilledBuilder(t).Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		requireSectionOrder(t, obj)
		requireCachedPrefixEndsAfterStreamsMetadata(t, obj)
	})

	t.Run("FlushAndSort puts the streams section before the logs sections", func(t *testing.T) {
		obj, closer, err := newFilledBuilder(t).FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		requireSectionOrder(t, obj)
		requireCachedPrefixEndsAfterStreamsMetadata(t, obj)
	})

	t.Run("Flush on a reused builder still puts the streams section first", func(t *testing.T) {
		b := newFilledBuilder(t)
		_, closer, err := b.Flush()
		require.NoError(t, err)
		require.NoError(t, closer.Close())

		fill(t, b)
		obj, closer, err := b.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		requireSectionOrder(t, obj)
		requireCachedPrefixEndsAfterStreamsMetadata(t, obj)
	})
}

// recordingMetadataCache stores no entries. It records the last metadata
// region that it loaded.
type recordingMetadataCache struct {
	region []byte
}

func (c *recordingMetadataCache) GetOrLoadMetadataRegion(ctx context.Context, _ string, load func(context.Context) ([]byte, error)) ([]byte, error) {
	region, err := load(ctx)
	if err != nil {
		return nil, err
	}
	c.region = region
	return region, nil
}

func (c *recordingMetadataCache) MaxItemBytes() int64 { return 64 << 20 }

// tenantLayouts maps tenant IDs to their layout. A tenant that is not in the map has the default
// shard layout and no schema labels.
type tenantLayouts map[string]streams.Layout

func (m tenantLayouts) SortSchemaLabels(tenant string) []string { return m[tenant].SchemaLabels() }

func (m tenantLayouts) DataObjShardLayout(tenant string) streams.ShardLayout {
	layout, ok := m[tenant]
	if !ok {
		return streams.DefaultShardLayout()
	}
	return layout.ShardLayout()
}

// sameBucketStreamLabelsPair returns the labels of two streams in the same
// shard bucket with no schema key. The stable hash of lowHash is lower than
// the hash of highHash, but highHash sorts first by labels.
func sameBucketStreamLabelsPair(t *testing.T) (lowHash, highHash labels.Labels) {
	t.Helper()

	var seen []streams.SortKey
	for i := range 64 {
		key, err := streamSortKey(labels.FromStrings("app", fmt.Sprintf("s%02d", i)), nil, streams.DefaultShardLayout())
		require.NoError(t, err)
		for _, other := range seen {
			if other.ShardBucket != key.ShardBucket {
				continue
			}
			low, high := other, key
			if low.Hash > high.Hash {
				low, high = high, low
			}
			if labels.Compare(low.Labels, high.Labels) > 0 {
				return low.Labels, high.Labels
			}
		}
		seen = append(seen, key)
	}
	require.FailNow(t, "found no streams of one shard bucket whose hash order differs from the label order")
	return labels.EmptyLabels(), labels.EmptyLabels()
}

func TestBuilder_EstimatedCompressedSizeExceedsTarget(t *testing.T) {
	cfg := testBuilderConfig
	cfg.TargetSectionSize = cfg.TargetObjectSize

	newBuilder := func(t *testing.T) *Builder {
		t.Helper()
		b, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		return b
	}
	appendLines := func(t *testing.T, b *Builder, lineSize, entries int) {
		t.Helper()
		batch := make([]push.Entry, entries)
		for i := range batch {
			batch[i] = push.Entry{Timestamp: time.Now().UTC(), Line: strings.Repeat("a", lineSize)}
		}
		require.NoError(t, b.Append(logproto.Stream{Labels: `{app="foo"}`, Entries: batch}, time.Now()))
	}

	t.Run("reports false when only the number of buffered records is large", func(t *testing.T) {
		b := newBuilder(t)

		appendLines(t, b, 1, 20_000)

		require.Equal(t, 20_000, b.BufferedRecords())
		require.False(t, b.EstimatedCompressedSizeExceedsTarget())
	})

	t.Run("reports false when the estimated compressed size equals the target object size", func(t *testing.T) {
		b := newBuilder(t)
		b.objEstimatedCompressedSize = int(cfg.TargetObjectSize)

		require.False(t, b.EstimatedCompressedSizeExceedsTarget())
	})

	t.Run("reports true when the estimated compressed size is one byte over the target object size", func(t *testing.T) {
		b := newBuilder(t)
		b.objEstimatedCompressedSize = int(cfg.TargetObjectSize) + 1

		require.True(t, b.EstimatedCompressedSizeExceedsTarget())
	})

	t.Run("reports true when the estimated compressed size grows past the target object size", func(t *testing.T) {
		b := newBuilder(t)

		for !b.EstimatedCompressedSizeExceedsTarget() {
			require.Less(t, b.GetEstimatedCompressedSize(), 2*int(cfg.TargetObjectSize))
			appendLines(t, b, 1024, 100)
		}

		require.Greater(t, b.GetEstimatedCompressedSize(), int(cfg.TargetObjectSize))
	})
}

func TestBuilder_BufferedRecords(t *testing.T) {
	cfg := testBuilderConfig
	cfg.TargetSectionSize = 10 << 10

	newBuilder := func(t *testing.T) *Builder {
		t.Helper()
		b, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		return b
	}
	appendBatch := func(t *testing.T, b *Builder, lineSize, entries int) {
		t.Helper()
		batch := make([]push.Entry, entries)
		for i := range batch {
			batch[i] = push.Entry{Timestamp: time.Now().UTC(), Line: strings.Repeat("a", lineSize)}
		}
		require.NoError(t, b.Append(logproto.Stream{Labels: `{app="foo"}`, Entries: batch}, time.Now()))
	}

	t.Run("returns zero for a builder that never appended", func(t *testing.T) {
		require.Zero(t, newBuilder(t).BufferedRecords())
	})

	t.Run("counts the records that the builder has not encoded", func(t *testing.T) {
		b := newBuilder(t)

		appendBatch(t, b, 10, 100)

		require.Equal(t, 100, b.BufferedRecords())
	})

	t.Run("does not count the records of an encoded section", func(t *testing.T) {
		b := newBuilder(t)

		appendBatch(t, b, 4000, 5)

		require.Positive(t, b.builder.Bytes())
		require.Less(t, b.BufferedRecords(), 5)
	})

	t.Run("returns zero after a flush discards the logs builder", func(t *testing.T) {
		b := newBuilder(t)
		appendBatch(t, b, 10, 100)

		_, closer, err := b.flushWithoutLayout()
		require.NoError(t, err)
		require.NoError(t, closer.Close())

		require.Zero(t, b.BufferedRecords())
	})
}

func TestBuilder_BufferedStreams(t *testing.T) {
	newBuilder := func(t *testing.T) *Builder {
		t.Helper()
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		return b
	}
	appendStream := func(t *testing.T, b *Builder, streamLabels string) {
		t.Helper()
		entries := []push.Entry{{Timestamp: time.Now().UTC(), Line: "line"}}
		require.NoError(t, b.Append(logproto.Stream{Labels: streamLabels, Entries: entries}, time.Now()))
	}

	t.Run("returns zero for a builder that never appended", func(t *testing.T) {
		require.Zero(t, newBuilder(t).BufferedStreams())
	})

	t.Run("counts each distinct stream once", func(t *testing.T) {
		b := newBuilder(t)

		appendStream(t, b, `{app="foo"}`)
		appendStream(t, b, `{app="foo"}`)
		appendStream(t, b, `{app="bar"}`)

		require.Equal(t, 2, b.BufferedStreams())
	})

	t.Run("returns zero after a flush discards the streams builder", func(t *testing.T) {
		b := newBuilder(t)
		appendStream(t, b, `{app="foo"}`)

		_, closer, err := b.flushWithoutLayout()
		require.NoError(t, err)
		require.NoError(t, closer.Close())

		require.Zero(t, b.BufferedStreams())
	})
}
