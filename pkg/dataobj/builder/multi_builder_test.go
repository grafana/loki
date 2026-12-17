package builder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/scratch"

	"github.com/grafana/loki/pkg/push"
)

// windowEntry returns an entry whose timestamp falls into the given window.
func windowEntry(window time.Time, offset time.Duration, line string) push.Entry {
	return push.Entry{Timestamp: window.Add(offset), Line: line}
}

func TestMultiObjectBuilder_AppendSplitsAcrossWindows(t *testing.T) {
	factory := newTestBuilderFactory()
	m := NewMultiObjectBuilder(factory, noLimits, newTestWatermarks(), testOverrides{})

	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	w2 := w1.Add(metastore.MetastoreWindowSize)

	// A single stream whose entries span two windows must be split into one
	// builder per window.
	require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{
		Labels: `{app="foo"}`,
		Entries: []push.Entry{
			windowEntry(w1, time.Minute, "a"),
			windowEntry(w2, time.Minute, "b"),
			windowEntry(w1, 2*time.Minute, "c"),
		},
	}, w1))

	builders := m.getBuilders()
	require.Len(t, builders, 2)
	// Two windows means two builders were created.
	require.Equal(t, 2, factory.created)

	// Builders are returned sorted by ascending window start, so the first
	// builder must hold the earlier window.
	require.Equal(t, w1, truncatedWindow(t, builders[0].inTime))
	require.Equal(t, w2, truncatedWindow(t, builders[1].inTime))
}

func TestMultiObjectBuilder_AppendSplitsAcrossTenantsAndWindows(t *testing.T) {
	factory := newTestBuilderFactory()
	m := NewMultiObjectBuilder(factory, noLimits, newTestWatermarks(), testOverrides{})

	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	w2 := w1.Add(metastore.MetastoreWindowSize)

	// Append tenants and windows out of order to show that getBuilders sorts
	// them rather than relying on insertion order.
	for _, tenant := range []string{"tenant-b", "tenant-a"} {
		require.NoError(t, appendToTestBuilder(m, tenant, logproto.Stream{
			Labels: `{app="foo"}`,
			Entries: []push.Entry{
				windowEntry(w2, time.Minute, "b"),
				windowEntry(w1, time.Minute, "a"),
			},
		}, w1))
	}

	builders := m.getBuilders()
	require.Len(t, builders, 4)
	require.Equal(t, 4, factory.created)

	type tocID struct {
		tenant string
		window time.Time
	}
	var got []tocID
	for _, b := range builders {
		got = append(got, tocID{b.toc.tenant, b.toc.window})
	}
	require.Equal(t, []tocID{
		{"tenant-a", w1},
		{"tenant-a", w2},
		{"tenant-b", w1},
		{"tenant-b", w2},
	}, got)
}

func TestMultiObjectBuilder_AppendReusesBuilderForSameWindow(t *testing.T) {
	factory := newTestBuilderFactory()
	m := NewMultiObjectBuilder(factory, noLimits, newTestWatermarks(), testOverrides{})

	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)

	require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{
		Labels:  `{app="foo"}`,
		Entries: []push.Entry{windowEntry(w1, time.Minute, "a")},
	}, w1))
	require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{
		Labels:  `{app="foo"}`,
		Entries: []push.Entry{windowEntry(w1, 2*time.Minute, "b")},
	}, w1))

	// Both appends land in the same window, so only one builder is created and
	// reused.
	require.Len(t, m.getBuilders(), 1)
	require.Equal(t, 1, factory.created)
}

func TestMultiObjectBuilder_GetBuildersSorted(t *testing.T) {
	factory := newTestBuilderFactory()
	m := NewMultiObjectBuilder(factory, noLimits, newTestWatermarks(), testOverrides{})

	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	w2 := w1.Add(metastore.MetastoreWindowSize)
	w3 := w2.Add(metastore.MetastoreWindowSize)

	// Append the windows out of order; getBuilders must still return them in
	// ascending window order regardless of map iteration randomization.
	require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{
		Labels: `{app="foo"}`,
		Entries: []push.Entry{
			windowEntry(w3, time.Minute, "c"),
			windowEntry(w1, time.Minute, "a"),
			windowEntry(w2, time.Minute, "b"),
		},
	}, w1))

	builders := m.getBuilders()
	require.Len(t, builders, 3)
	require.Equal(t, w1, truncatedWindow(t, builders[0].inTime))
	require.Equal(t, w2, truncatedWindow(t, builders[1].inTime))
	require.Equal(t, w3, truncatedWindow(t, builders[2].inTime))
}

// appendThenFailBuilder appends the stream and then returns an error, like a
// builder whose append fails after it added some lines.
type appendThenFailBuilder struct{ logsBuilder }

func (b appendThenFailBuilder) Append(stream logproto.Stream, recTime time.Time) error {
	if err := b.logsBuilder.Append(stream, recTime); err != nil {
		return err
	}
	return errors.New("append failed after it added lines")
}

func TestMultiObjectBuilder_BufferedRecords(t *testing.T) {
	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	appendLines := func(m *MultiObjectBuilder, lineSize, entries int) error {
		batch := make([]push.Entry, entries)
		for i := range batch {
			batch[i] = windowEntry(w1, time.Duration(i)*time.Second, strings.Repeat("a", lineSize))
		}
		return appendToTestBuilder(m, "tenant", logproto.Stream{Labels: `{app="foo"}`, Entries: batch}, w1)
	}

	t.Run("adds the records of each append", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})

		require.NoError(t, appendLines(m, 10, 7))
		require.NoError(t, appendLines(m, 10, 5))

		require.Equal(t, 12, m.BufferedRecords())
	})

	t.Run("subtracts the records that a builder encodes in a section", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})

		require.NoError(t, appendLines(m, 1<<20, 5))

		builders := m.getBuilders()
		require.Len(t, builders, 1)
		require.Less(t, builders[0].inTime.BufferedRecords(), 5)
		require.Equal(t, builders[0].inTime.BufferedRecords(), m.BufferedRecords())
	})

	t.Run("counts the lines that a failed append added to a builder", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})
		require.NoError(t, appendLines(m, 10, 3))
		builders := m.getBuilders()
		require.Len(t, builders, 1)
		builders[0].inTime = appendThenFailBuilder{builders[0].inTime}

		require.Error(t, appendLines(m, 10, 4))

		require.Equal(t, 7, m.BufferedRecords())
		require.Equal(t, builders[0].inTime.BufferedRecords(), m.BufferedRecords())
	})
}

func TestMultiObjectBuilder_BufferedStreams(t *testing.T) {
	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	appendStream := func(m *MultiObjectBuilder, labels string) error {
		entries := []push.Entry{windowEntry(w1, time.Second, "line")}
		return appendToTestBuilder(m, "tenant", logproto.Stream{Labels: labels, Entries: entries}, w1)
	}

	t.Run("counts each distinct stream once", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})

		require.NoError(t, appendStream(m, `{app="foo"}`))
		require.NoError(t, appendStream(m, `{app="foo"}`))
		require.NoError(t, appendStream(m, `{app="bar"}`))

		require.Equal(t, 2, m.BufferedStreams())
	})

	t.Run("sums the streams of the in-time and the late builders of one window", func(t *testing.T) {
		rec := testWindow1.Add(6 * time.Hour)
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), constThreshold(testLateThreshold))
		_, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 1)
		require.NoError(t, err)
		builders := m.getBuilders()
		require.Len(t, builders, 1)
		inTime := builders[0].inTime.BufferedStreams()
		late := builders[0].late.BufferedStreams()
		require.Positive(t, inTime)
		require.Positive(t, late)

		require.Equal(t, inTime+late, m.BufferedStreams())
	})

	t.Run("counts zero after a reset", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})
		require.NoError(t, appendStream(m, `{app="foo"}`))
		require.Positive(t, m.BufferedStreams())

		m.Reset(1)

		require.Zero(t, m.BufferedStreams())
	})
}

func TestMultiObjectBuilder_IsFull(t *testing.T) {
	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	w2 := w1.Add(metastore.MetastoreWindowSize)

	tinyEntries := func(window time.Time) []push.Entry {
		entries := make([]push.Entry, 500)
		for i := range entries {
			entries[i] = windowEntry(window, time.Duration(i)*time.Second, "a")
		}
		return entries
	}
	appendTiny := func(t *testing.T, m *MultiObjectBuilder, window time.Time) {
		t.Helper()
		require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{Labels: `{app="foo"}`, Entries: tinyEntries(window)}, w1))
	}

	t.Run("sums the compressed sizes across windows", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})

		require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{
			Labels:  `{app="foo"}`,
			Entries: []push.Entry{windowEntry(w1, time.Minute, "some log line")},
		}, w1))
		single := m.GetEstimatedCompressedSize()
		require.Positive(t, single)
		require.False(t, m.IsFull())

		require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{
			Labels:  `{app="foo"}`,
			Entries: []push.Entry{windowEntry(w2, time.Minute, "some log line")},
		}, w1))
		require.Greater(t, m.GetEstimatedCompressedSize(), single)

		m.limits.CompressedSize = uint64(single)
		require.True(t, m.IsFull())
	})

	t.Run("sums the buffered records across windows", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})
		appendTiny(t, m, w1)
		single := m.BufferedRecords()
		require.Positive(t, single)

		appendTiny(t, m, w2)

		require.Greater(t, m.BufferedRecords(), single)
		m.limits.Records = uint64(single)
		require.True(t, m.IsFull())
	})

	t.Run("sums the buffered streams across windows", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})
		appendTiny(t, m, w1)
		single := m.BufferedStreams()
		require.Positive(t, single)

		appendTiny(t, m, w2)

		require.Greater(t, m.BufferedStreams(), single)
		m.limits.Streams = uint64(single)
		require.True(t, m.IsFull())
	})

	t.Run("sums the buffered records of the in-time and the late builders of one window", func(t *testing.T) {
		rec := testWindow1.Add(6 * time.Hour)
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), constThreshold(testLateThreshold))
		_, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 1)
		require.NoError(t, err)
		builders := m.getBuilders()
		require.Len(t, builders, 1)
		inTime := builders[0].inTime.BufferedRecords()
		late := builders[0].late.BufferedRecords()
		require.Positive(t, inTime)
		require.Positive(t, late)

		require.Equal(t, inTime+late, m.BufferedRecords())
		m.limits.Records = uint64(inTime)
		require.True(t, m.IsFull())
	})

	t.Run("applies each limit to its own measure", func(t *testing.T) {
		probe := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})
		appendTiny(t, probe, w1)
		size, records, streams := probe.GetEstimatedCompressedSize(), probe.BufferedRecords(), probe.BufferedStreams()
		require.Positive(t, size)
		require.Positive(t, records)
		require.Positive(t, streams)

		for _, tc := range []struct {
			name   string
			limits MultiObjectBuilderLimits
			full   bool
		}{
			{name: "reports full when the compressed size exceeds its limit", limits: MultiObjectBuilderLimits{CompressedSize: uint64(size - 1), Records: math.MaxUint64, Streams: math.MaxUint64}, full: true},
			{name: "reports not full when the compressed size equals its limit", limits: MultiObjectBuilderLimits{CompressedSize: uint64(size), Records: math.MaxUint64, Streams: math.MaxUint64}},
			{name: "reports full when the number of records exceeds its limit", limits: MultiObjectBuilderLimits{CompressedSize: math.MaxUint64, Records: uint64(records - 1), Streams: math.MaxUint64}, full: true},
			{name: "reports not full when the number of records equals its limit", limits: MultiObjectBuilderLimits{CompressedSize: math.MaxUint64, Records: uint64(records), Streams: math.MaxUint64}},
			{name: "reports full when the number of streams exceeds its limit", limits: MultiObjectBuilderLimits{CompressedSize: math.MaxUint64, Records: math.MaxUint64, Streams: uint64(streams - 1)}, full: true},
			{name: "reports not full when the number of streams equals its limit", limits: MultiObjectBuilderLimits{CompressedSize: math.MaxUint64, Records: math.MaxUint64, Streams: uint64(streams)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := NewMultiObjectBuilder(newTestBuilderFactory(), tc.limits, newTestWatermarks(), testOverrides{})
				appendTiny(t, m, w1)

				require.Equal(t, tc.full, m.IsFull())
			})
		}
	})

	t.Run("reports not full for an empty group when the limits are zero", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), MultiObjectBuilderLimits{}, newTestWatermarks(), testOverrides{})

		require.False(t, m.IsFull())
	})

	t.Run("reports full for a group with a record when the limits are zero", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), MultiObjectBuilderLimits{}, newTestWatermarks(), testOverrides{})

		appendTiny(t, m, w1)

		require.True(t, m.IsFull())
	})
}

func TestMultiObjectBuilder_AppendDoesNotKeepEmptyBuilderOnError(t *testing.T) {
	factory := newTestBuilderFactory()
	m := NewMultiObjectBuilder(factory, noLimits, newTestWatermarks(), testOverrides{})

	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	// Invalid labels make the underlying builder's Append fail.
	err := appendToTestBuilder(m, "tenant", logproto.Stream{
		Labels:  `{app="foo"`,
		Entries: []push.Entry{windowEntry(w1, time.Minute, "bad-labels")},
	}, w1)
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to parse labels")
	// A failed append must not leave an empty builder behind.
	require.Empty(t, m.getBuilders())
}

func TestMultiObjectBuilder_AppendPropagatesFactoryError(t *testing.T) {
	factory := newTestBuilderFactory()
	factory.failAt = 0 // fail to create the very first builder
	m := NewMultiObjectBuilder(factory, noLimits, newTestWatermarks(), testOverrides{})

	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	err := appendToTestBuilder(m, "tenant", logproto.Stream{
		Labels:  `{app="foo"}`,
		Entries: []push.Entry{windowEntry(w1, time.Minute, "a")},
	}, w1)
	require.Error(t, err)
	require.ErrorContains(t, err, "boom")
	require.Empty(t, m.getBuilders())
}

func TestMultiObjectBuilder_Reset(t *testing.T) {
	factory := newTestBuilderFactory()
	watermarks := newTestWatermarks()
	m := NewMultiObjectBuilder(factory, noLimits, watermarks, testOverrides{})

	w1 := time.Date(2026, time.April, 17, 0, 0, 0, 0, time.UTC)
	require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{
		Labels:  `{app="foo"}`,
		Entries: []push.Entry{windowEntry(w1, time.Minute, "a")},
	}, w1))
	require.NotEmpty(t, m.getBuilders())
	require.Positive(t, m.GetEstimatedCompressedSize())
	require.Positive(t, m.BufferedRecords())

	readsBefore := readSamples(t, watermarks, resultOK)
	m.Reset(7)
	require.Empty(t, m.getBuilders())
	require.Equal(t, 0, m.GetEstimatedCompressedSize())
	require.Zero(t, m.BufferedRecords())
	require.False(t, m.IsFull())

	// The cache keeps the ToC of the dropped builder at the flush offset.
	watermark, err := watermarks.get(t.Context(), tocKey{tenant: "tenant", window: w1})
	require.NoError(t, err)
	require.Equal(t, int64(7), *watermark)
	require.Equal(t, readsBefore, readSamples(t, watermarks, resultOK))
}

// truncatedWindow returns the TOC window that the time range of the builder
// belongs to.
func truncatedWindow(t *testing.T, b logsBuilder) time.Time {
	t.Helper()
	return b.TimeRange().MinTime.UTC().Truncate(metastore.MetastoreWindowSize)
}

// appendToTestBuilder appends the stream as a record at offset 0.
func appendToTestBuilder(m *MultiObjectBuilder, tenant string, stream logproto.Stream, recTime time.Time) error {
	_, err := m.Append(context.Background(), tenant, stream, recTime, 0)
	return err
}

func TestMultiObjectBuilder_AppendWatermarks(t *testing.T) {
	stream := logproto.Stream{Labels: `{app="foo"}`, Entries: []push.Entry{windowEntry(testWindow1, time.Minute, "a")}}

	t.Run("drops a record at or below the watermark of its window and keeps the others", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, "tenant", testWindow1, 10)
		factory := newTestBuilderFactory()
		m := NewMultiObjectBuilder(factory, noLimits, newBucketWatermarks(bucket), testOverrides{})

		res, err := m.Append(t.Context(), "tenant", stream, testWindow1, 10)
		require.NoError(t, err)
		require.Equal(t, AppendResult{Dropped: 1}, res)
		require.Empty(t, m.getBuilders())
		require.Equal(t, 0, factory.created)

		res, err = m.Append(t.Context(), "tenant", stream, testWindow1, 11)
		require.NoError(t, err)
		require.Equal(t, AppendResult{Appended: 1}, res)
		require.Len(t, m.getBuilders(), 1)
	})

	t.Run("checks later records against the initial watermark of the builder, also after the cache forgot it", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, "tenant", testWindow1, 10)
		w := newBucketWatermarks(bucket)
		w.entries = newWatermarkEntries(1)
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, w, testOverrides{})
		_, err := m.Append(t.Context(), "tenant", stream, testWindow1, 11)
		require.NoError(t, err)
		// Another ToC pushes the first one out of the cache of one entry.
		_, err = m.Append(t.Context(), "other", stream, testWindow1, 11)
		require.NoError(t, err)

		// Another process raises the watermark of the ToC of the first ToC. A
		// new read would show it, and the builder would hide the conflict.
		writeTestWatermark(t, bucket, "tenant", testWindow1, 50)
		res, err := m.Append(t.Context(), "tenant", stream, testWindow1, 20)

		require.NoError(t, err)
		require.Equal(t, AppendResult{Appended: 1}, res)
		require.Equal(t, uint64(2), readSamples(t, w, resultOK))
		for _, b := range m.getBuilders() {
			if b.toc.tenant == "tenant" {
				require.Equal(t, int64(10), *b.initialWatermark)
			}
		}
	})

	t.Run("starts a new builder of every flushed ToC from the offset of the flush", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, "tenant", testWindow1, 10)
		w := newBucketWatermarks(bucket)
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, w, testOverrides{})
		tocs := []struct {
			tenant string
			window time.Time
		}{{"tenant", testWindow1}, {"tenant", testWindow2}, {"other", testWindow1}}
		for _, sc := range tocs {
			_, err := m.Append(t.Context(), sc.tenant, logproto.Stream{Labels: `{app="foo"}`, Entries: []push.Entry{windowEntry(sc.window, time.Minute, "a")}}, sc.window, 11)
			require.NoError(t, err)
		}
		m.Reset(11)

		for _, sc := range tocs {
			res, err := m.Append(t.Context(), sc.tenant, logproto.Stream{Labels: `{app="foo"}`, Entries: []push.Entry{windowEntry(sc.window, time.Minute, "a")}}, sc.window, 12)
			require.NoError(t, err)
			require.Equal(t, AppendResult{Appended: 1}, res)
		}

		builders := m.getBuilders()
		require.Len(t, builders, len(tocs))
		for _, b := range builders {
			require.Equal(t, int64(11), *b.initialWatermark)
		}
		require.Equal(t, uint64(len(tocs)), readSamples(t, w, resultOK))
	})
}

const testLateThreshold = 30 * time.Minute

// testOverrides is a [TenantOverrides] with no sort schema, the default shard
// layout and no bloom deny list. threshold gives each tenant its late log
// threshold. A nil threshold keeps the late lines of every tenant with its
// in-time lines.
type testOverrides struct {
	logsobj.NoTenantOverrides
	threshold func(tenant string) time.Duration
	// enabled reports whether the builder is on for a tenant. A nil enabled turns the
	// builder on for every tenant.
	enabled func(tenant string) bool
	// retention is the retention period of every tenant. Zero keeps lines of
	// any age.
	retention time.Duration
}

func (o testOverrides) RetentionPeriod(string) time.Duration { return o.retention }

// changingRetention is a [TenantOverrides] whose retention period of every
// tenant is the value that period points to.
type changingRetention struct {
	testOverrides
	period *time.Duration
}

func (o *changingRetention) RetentionPeriod(string) time.Duration { return *o.period }

func (o testOverrides) DataObjBuilderEnabled(tenant string) bool {
	if o.enabled == nil {
		return true
	}
	return o.enabled(tenant)
}

func (o testOverrides) DataObjBloomDenyList(string) []string { return nil }

func (o testOverrides) DataObjLateLogsThreshold(tenant string) time.Duration {
	if o.threshold == nil {
		return 0
	}
	return o.threshold(tenant)
}

// constThreshold returns overrides with the same late log threshold for every
// tenant.
func constThreshold(d time.Duration) TenantOverrides {
	return testOverrides{threshold: func(string) time.Duration { return d }}
}

// lateAndFreshStream returns a stream with a late and an in-time entry for a
// record time of rec. Both entries lie in the window of rec.
func lateAndFreshStream(rec time.Time, tag string) logproto.Stream {
	return logproto.Stream{Labels: `{app="foo"}`, Entries: []push.Entry{
		{Timestamp: rec.Add(-2 * time.Hour), Line: "late-" + tag},
		{Timestamp: rec.Add(-time.Minute), Line: "fresh-" + tag},
	}}
}

// tenantKinds returns the tenant and lateness of each builder of m.
func tenantKinds(m *MultiObjectBuilder) []string {
	var got []string
	for _, sb := range m.getBuilders() {
		if sb.inTime != nil {
			got = append(got, sb.toc.tenant+"/in_time")
		}
		if sb.late != nil {
			got = append(got, sb.toc.tenant+"/late")
		}
	}
	return got
}

func TestMultiObjectBuilder_LateLogs(t *testing.T) {
	rec := testWindow1.Add(6 * time.Hour)

	newGroup := func(threshold time.Duration) *MultiObjectBuilder {
		return NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), constThreshold(threshold))
	}

	for _, tc := range []struct {
		name     string
		lineTime time.Time
		want     string
	}{
		{name: "puts a line exactly at the threshold in the in-time builder", lineTime: rec.Add(-testLateThreshold), want: "tenant/in_time"},
		{name: "puts a line one nanosecond above the threshold in the late builder", lineTime: rec.Add(-testLateThreshold - 1), want: "tenant/late"},
		{name: "puts a line hours older than the record in the late builder", lineTime: rec.Add(-3 * time.Hour), want: "tenant/late"},
		{name: "puts a line newer than the record in the in-time builder", lineTime: rec.Add(time.Hour), want: "tenant/in_time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGroup(testLateThreshold)
			stream := logproto.Stream{Labels: `{app="foo"}`, Entries: []push.Entry{{Timestamp: tc.lineTime, Line: "x"}}}

			_, err := m.Append(t.Context(), "tenant", stream, rec, 1)

			require.NoError(t, err)
			require.Equal(t, []string{tc.want}, tenantKinds(m))
		})
	}

	t.Run("builds the late and in-time lines of one record in two builders of one window", func(t *testing.T) {
		m := newGroup(testLateThreshold)

		res, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 5)

		require.NoError(t, err)
		require.Equal(t, AppendResult{Appended: 2}, res)
		require.Equal(t, []string{"tenant/in_time", "tenant/late"}, tenantKinds(m))
		require.Len(t, m.getBuilders(), 1)
	})

	t.Run("builds every line in one in-time builder when the threshold is zero", func(t *testing.T) {
		m := newGroup(0)

		res, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 5)

		require.NoError(t, err)
		require.Equal(t, AppendResult{Appended: 1}, res)
		require.Equal(t, []string{"tenant/in_time"}, tenantKinds(m))
	})

	t.Run("separates late lines only for tenants with a threshold", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{threshold: func(tenant string) time.Duration {
			if tenant == "separated" {
				return testLateThreshold
			}
			return 0
		}})

		for i, tenant := range []string{"separated", "plain"} {
			_, err := m.Append(t.Context(), tenant, lateAndFreshStream(rec, tenant), rec, int64(i))
			require.NoError(t, err)
		}

		require.Equal(t, []string{"plain/in_time", "separated/in_time", "separated/late"}, tenantKinds(m))
	})

	t.Run("splits by window first and by lateness second", func(t *testing.T) {
		m := newGroup(testLateThreshold)
		stream := logproto.Stream{Labels: `{app="foo"}`, Entries: []push.Entry{
			{Timestamp: rec, Line: "w1-fresh"},
			{Timestamp: rec.Add(-2 * time.Hour), Line: "w1-late"},
			{Timestamp: testWindow2.Add(time.Minute), Line: "w2-future"},
		}}

		res, err := m.Append(t.Context(), "tenant", stream, rec, 1)

		require.NoError(t, err)
		require.Equal(t, AppendResult{Appended: 3}, res)
		scopedBuilders := m.getBuilders()
		require.Len(t, scopedBuilders, 2)
		require.NotNil(t, scopedBuilders[0].inTime)
		require.NotNil(t, scopedBuilders[0].late)
		require.NotNil(t, scopedBuilders[1].inTime)
		require.Nil(t, scopedBuilders[1].late)
		require.Equal(t, testWindow2, scopedBuilders[1].toc.window)
	})

	t.Run("keeps the in-time lines and reports them when creating the late builder fails", func(t *testing.T) {
		factory := newTestBuilderFactory()
		factory.failAt = 1
		m := NewMultiObjectBuilder(factory, noLimits, newTestWatermarks(), constThreshold(testLateThreshold))

		res, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 5)

		require.NotErrorIs(t, err, errUnrecoverable)
		require.Equal(t, AppendResult{Appended: 1}, res)
		require.ErrorContains(t, err, "boom")
		require.ErrorContains(t, err, "offset 5")
		require.Equal(t, []string{"tenant/in_time"}, tenantKinds(m))
	})

	t.Run("stores no group when creating the first builder fails", func(t *testing.T) {
		factory := newTestBuilderFactory()
		factory.failAt = 0
		m := NewMultiObjectBuilder(factory, noLimits, newTestWatermarks(), constThreshold(testLateThreshold))

		res, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 5)

		require.ErrorContains(t, err, "boom")
		require.Zero(t, res.Appended)
		require.Empty(t, m.getBuilders())
	})

	t.Run("follows a threshold that changes at runtime", func(t *testing.T) {
		threshold := time.Duration(0)
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{threshold: func(string) time.Duration { return threshold }})

		_, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 1)
		require.NoError(t, err)
		require.Equal(t, []string{"tenant/in_time"}, tenantKinds(m))

		threshold = testLateThreshold
		_, err = m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "2"), rec, 2)
		require.NoError(t, err)
		require.Equal(t, []string{"tenant/in_time", "tenant/late"}, tenantKinds(m))

		// A threshold of zero puts the late lines of another window in-time.
		threshold = 0
		rec2 := testWindow2.Add(6 * time.Hour)
		_, err = m.Append(t.Context(), "tenant", lateAndFreshStream(rec2, "3"), rec2, 3)
		require.NoError(t, err)
		tocs := m.getBuilders()
		require.Len(t, tocs, 2)
		require.NotNil(t, tocs[0].late)
		require.NotNil(t, tocs[1].inTime)
		require.Nil(t, tocs[1].late)
	})

	t.Run("drops the window that the watermark covers and keeps the other window of the same record", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, "tenant", testWindow1, 10)
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newBucketWatermarks(bucket), constThreshold(testLateThreshold))
		rec2 := testWindow2.Add(6 * time.Hour)
		stream := logproto.Stream{Labels: `{app="foo"}`, Entries: []push.Entry{
			{Timestamp: testWindow1.Add(6 * time.Hour), Line: "w1-late"},
			{Timestamp: rec2.Add(-2 * time.Hour), Line: "w2-late"},
			{Timestamp: rec2.Add(-time.Minute), Line: "w2-fresh"},
		}}

		res, err := m.Append(t.Context(), "tenant", stream, rec2, 10)

		require.NoError(t, err)
		require.Equal(t, AppendResult{Dropped: 1, Appended: 2}, res)
		tocs := m.getBuilders()
		require.Len(t, tocs, 1)
		require.Equal(t, testWindow2, tocs[0].toc.window)
	})

	t.Run("treats every line as in-time when the record has no timestamp", func(t *testing.T) {
		m := newGroup(testLateThreshold)

		_, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), time.Time{}, 5)

		require.NoError(t, err)
		require.Equal(t, []string{"tenant/in_time"}, tenantKinds(m))
	})

	t.Run("sums the estimated size of the in-time and the late builders", func(t *testing.T) {
		m := newGroup(testLateThreshold)
		_, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 5)
		require.NoError(t, err)

		scopedBuilders := m.getBuilders()
		require.Len(t, scopedBuilders, 1)
		require.Positive(t, scopedBuilders[0].inTime.GetEstimatedCompressedSize())
		require.Positive(t, scopedBuilders[0].late.GetEstimatedCompressedSize())
		sum := scopedBuilders[0].inTime.GetEstimatedCompressedSize() + scopedBuilders[0].late.GetEstimatedCompressedSize()
		require.Equal(t, sum, m.GetEstimatedCompressedSize())
		m.limits.CompressedSize = uint64(sum - 1)
		require.True(t, m.IsFull())
		m.limits.CompressedSize = uint64(sum)
		require.False(t, m.IsFull())
	})

	t.Run("drops a record that feeds both builders as a whole when the watermark covers it", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, "tenant", testWindow1, 10)
		factory := newTestBuilderFactory()
		m := NewMultiObjectBuilder(factory, noLimits, newBucketWatermarks(bucket), constThreshold(testLateThreshold))

		res, err := m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 10)
		require.NoError(t, err)
		require.Equal(t, AppendResult{Dropped: 1}, res)
		require.Empty(t, m.getBuilders())
		require.Equal(t, 0, factory.created)

		res, err = m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 11)
		require.NoError(t, err)
		require.Equal(t, AppendResult{Appended: 2}, res)
	})

	t.Run("keeps the initial watermark of a window for a late builder created later and raises it on reset", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, "tenant", testWindow1, 10)
		watermarks := newBucketWatermarks(bucket)
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, watermarks, constThreshold(testLateThreshold))
		fresh := logproto.Stream{Labels: `{app="foo"}`, Entries: []push.Entry{{Timestamp: rec, Line: "fresh"}}}

		_, err := m.Append(t.Context(), "tenant", fresh, rec, 11)
		require.NoError(t, err)
		_, err = m.Append(t.Context(), "tenant", lateAndFreshStream(rec, "1"), rec, 12)
		require.NoError(t, err)
		scopedBuilders := m.getBuilders()
		require.Len(t, scopedBuilders, 1)
		require.NotNil(t, scopedBuilders[0].late)
		require.Equal(t, int64(10), *scopedBuilders[0].initialWatermark)

		m.Reset(12)

		got, err := watermarks.get(t.Context(), tocKey{tenant: "tenant", window: testWindow1})
		require.NoError(t, err)
		require.Equal(t, int64(12), *got)
	})
}

// objectBytes returns the bytes of the sorted data object that b builds.
func objectBytes(t *testing.T, b logsBuilder) []byte {
	t.Helper()
	obj, closer, err := b.FlushAndSort(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	r, err := obj.Reader(t.Context())
	require.NoError(t, err)
	defer r.Close()
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	return data
}

func TestMultiObjectBuilder_LateLogsOffOutput(t *testing.T) {
	rec := testWindow1.Add(6 * time.Hour)
	streams := []logproto.Stream{
		lateAndFreshStream(rec, "1"),
		{Labels: `{app="bar", env="prod"}`, Entries: []push.Entry{{Timestamp: rec, Line: "bar-1"}, {Timestamp: rec.Add(time.Second), Line: "bar-2"}}},
		lateAndFreshStream(rec, "3"),
	}

	// The reference builder gets what the group gave a builder before late-log
	// separation existed: the streams of a window, in order.
	newReference := func(t *testing.T) *logsobj.Builder {
		t.Helper()
		b, err := logsobj.NewBuilder("tenant", testBuilderCfg, scratch.NewMemory(), logsobj.NewBuilderMetrics(), log.NewNopLogger(), logsobj.NoTenantOverrides{})
		require.NoError(t, err)
		for _, s := range streams {
			require.NoError(t, b.Append(s, rec))
		}
		return b
	}

	t.Run("builds the same object as a plain builder when the separation is off", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{})
		for i, s := range streams {
			_, err := m.Append(t.Context(), "tenant", s, rec, int64(i))
			require.NoError(t, err)
		}
		builders := m.getBuilders()
		require.Len(t, builders, 1)

		require.Equal(t, objectBytes(t, newReference(t)), objectBytes(t, builders[0].inTime))
	})

	t.Run("builds the same object when the separation is on and no line is late", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), constThreshold(24*time.Hour))
		for i, s := range streams {
			_, err := m.Append(t.Context(), "tenant", s, rec, int64(i))
			require.NoError(t, err)
		}
		builders := m.getBuilders()
		require.Len(t, builders, 1)

		require.Equal(t, objectBytes(t, newReference(t)), objectBytes(t, builders[0].inTime))
	})
}

func TestMultiObjectBuilder_AppendRetention(t *testing.T) {
	now := time.Date(2026, time.November, 4, 12, 0, 0, 0, time.UTC).Add(expiredLineBuffer)
	const retention = 7 * 24 * time.Hour
	cutoff := now.Add(-retention - expiredLineBuffer)
	newBuilder := func(watermarks *watermarkCache, retention time.Duration) *MultiObjectBuilder {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, watermarks, testOverrides{retention: retention})
		m.now = func() time.Time { return now }
		return m
	}
	stream := func(timestamps ...time.Time) logproto.Stream {
		s := logproto.Stream{Labels: `{app="foo"}`}
		for _, ts := range timestamps {
			s.Entries = append(s.Entries, push.Entry{Timestamp: ts, Line: ts.String()})
		}
		return s
	}
	windows := func(m *MultiObjectBuilder) []time.Time {
		var got []time.Time
		for _, sb := range m.getBuilders() {
			got = append(got, sb.toc.window)
		}
		return got
	}

	t.Run("drops the lines older than the retention period plus the buffer and appends the others", func(t *testing.T) {
		m := newBuilder(newTestWatermarks(), retention)

		require.Equal(t, cutoff, cutoff.Truncate(metastore.MetastoreWindowSize))

		res, err := m.Append(t.Context(), "tenant", stream(cutoff.Add(-time.Nanosecond), cutoff, now), now, 0)
		require.NoError(t, err)
		require.Equal(t, 1, res.Expired)
		require.Equal(t, 2, res.Appended)
		require.Equal(t, []time.Time{cutoff, now.Truncate(metastore.MetastoreWindowSize)}, windows(m))
	})

	t.Run("drops a record with only expired lines without a ToC read or a builder", func(t *testing.T) {
		m := newBuilder(newBucketWatermarks(failingBucket{Bucket: objstore.NewInMemBucket(), err: errors.New("ToC read")}), retention)

		res, err := m.Append(t.Context(), "tenant", stream(cutoff.Add(-time.Hour), cutoff.Add(-48*time.Hour)), now, 0)
		require.NoError(t, err)
		require.Equal(t, AppendResult{Expired: 2}, res)
		require.True(t, m.IsEmpty())
	})

	t.Run("keeps a line past the retention period but within the buffer", func(t *testing.T) {
		m := newBuilder(newTestWatermarks(), retention)
		withinBuffer := now.Add(-retention - expiredLineBuffer/2)

		res, err := m.Append(t.Context(), "tenant", stream(withinBuffer), now, 0)
		require.NoError(t, err)
		require.Zero(t, res.Expired)
		require.Equal(t, []time.Time{withinBuffer.Truncate(metastore.MetastoreWindowSize)}, windows(m))
	})

	for _, period := range []time.Duration{0, -time.Hour} {
		t.Run(fmt.Sprintf("keeps lines of any age when the retention period is %s", period), func(t *testing.T) {
			m := newBuilder(newTestWatermarks(), period)
			old := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)

			res, err := m.Append(t.Context(), "tenant", stream(old), now, 0)
			require.NoError(t, err)
			require.Zero(t, res.Expired)
			require.Equal(t, []time.Time{old}, windows(m))
		})
	}

	t.Run("keeps lines of any age when the retention period is near the maximum duration", func(t *testing.T) {
		m := newBuilder(newTestWatermarks(), time.Duration(math.MaxInt64))
		old := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)

		res, err := m.Append(t.Context(), "tenant", stream(old), now, 0)
		require.NoError(t, err)
		require.Zero(t, res.Expired)
	})

	t.Run("drops expired lines and splits the others into in-time and late builders", func(t *testing.T) {
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), testOverrides{retention: retention, threshold: func(string) time.Duration { return 30 * time.Minute }})
		m.now = func() time.Time { return now }

		res, err := m.Append(t.Context(), "tenant", stream(cutoff.Add(-time.Hour), now.Add(-45*time.Minute), now), now, 0)
		require.NoError(t, err)
		require.Equal(t, AppendResult{Appended: 2, Expired: 1}, res)
		builders := m.getBuilders()
		require.Len(t, builders, 1)
		require.NotNil(t, builders[0].inTime)
		require.NotNil(t, builders[0].late)
	})

	t.Run("counts expired lines and the ToCs that the watermark covers separately", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, "tenant", now.Truncate(metastore.MetastoreWindowSize), 10)
		m := newBuilder(newBucketWatermarks(bucket), retention)

		res, err := m.Append(t.Context(), "tenant", stream(cutoff.Add(-time.Hour), now), now, 5)
		require.NoError(t, err)
		require.Equal(t, AppendResult{Dropped: 1, Expired: 1}, res)
		require.True(t, m.IsEmpty())
	})

	t.Run("keeps the cutoff of a tenant when the clock and the period change until the next Reset", func(t *testing.T) {
		period := retention
		overrides := &changingRetention{period: &period}
		m := NewMultiObjectBuilder(newTestBuilderFactory(), noLimits, newTestWatermarks(), overrides)
		clock := now
		m.now = func() time.Time { return clock }
		line := cutoff.Add(time.Hour)

		_, err := m.Append(t.Context(), "tenant", stream(now), now, 0)
		require.NoError(t, err)
		clock = now.Add(2 * time.Hour)
		period = time.Hour
		res, err := m.Append(t.Context(), "tenant", stream(line), now, 1)
		require.NoError(t, err)
		require.Zero(t, res.Expired)

		m.Reset(1)
		res, err = m.Append(t.Context(), "tenant", stream(line), now, 2)
		require.NoError(t, err)
		require.Equal(t, 1, res.Expired)
	})

	t.Run("uses the wall clock and not the record time for the cutoff", func(t *testing.T) {
		m := newBuilder(newTestWatermarks(), retention)
		lagging := now.Add(-48 * time.Hour)

		res, err := m.Append(t.Context(), "tenant", stream(cutoff.Add(-time.Hour)), lagging, 0)
		require.NoError(t, err)
		require.Equal(t, 1, res.Expired)
		require.True(t, m.IsEmpty())
	})
}
