package chunkbuilder

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/logproto"

	"github.com/grafana/loki/pkg/push"
)

// encodeFlat encodes s as a record of the flat encoding, as kafka.Encode does.
func encodeFlat(t testing.TB, s logproto.Stream) []byte {
	t.Helper()
	data, err := s.Marshal()
	require.NoError(t, err)
	return data
}

// encodeNested encodes s as a record of the nested encoding.
func encodeNested(t testing.TB, s logproto.InternalStreamAdapter) []byte {
	t.Helper()
	data, err := s.Marshal()
	require.NoError(t, err)
	return data
}

// requireDecodesAsTheKafkaDecoder checks that a viewDecoder decodes data as a
// kafka.Decoder does: the same entries and labels, or an error for both. It
// returns how many records the viewDecoder copied.
func requireDecodesAsTheKafkaDecoder(t testing.TB, data []byte) float64 {
	t.Helper()
	want, err := kafka.NewDecoder()
	require.NoError(t, err)
	copies := prometheus.NewCounter(prometheus.CounterOpts{Name: "copies"})
	d := newStreamDecoder(true, copies)

	wantStream, wantLabels, wantErr := want.Decode(data)
	got, gotLabels, gotErr := d.decode(data)
	if wantErr != nil {
		require.Error(t, gotErr, "the kafka decoder fails: %v", wantErr)
		return testutil.ToFloat64(copies)
	}
	require.NoError(t, gotErr)
	require.Equal(t, wantLabels, gotLabels)
	if len(wantStream.Entries) == 0 {
		require.Empty(t, got)
	} else {
		require.Equal(t, wantStream.Entries, got)
	}
	d.release()
	return testutil.ToFloat64(copies)
}

func TestViewDecoder_DecodesAsTheKafkaDecoder(t *testing.T) {
	ts := func(sec, nsec int64) time.Time { return time.Unix(sec, nsec).UTC() }
	md := func(kv ...string) push.LabelsAdapter {
		var out push.LabelsAdapter
		for i := 0; i < len(kv); i += 2 {
			out = append(out, push.LabelAdapter{Name: kv[i], Value: kv[i+1]})
		}
		return out
	}
	entries := []push.Entry{
		{Timestamp: ts(1, 2), Line: "a line"},
		{Timestamp: ts(1, 2), Line: "the same time", StructuredMetadata: md("trace_id", "t1", "span_id", "s1")},
		{Timestamp: ts(0, 0), Line: ""},
		{Timestamp: ts(-5, 999999999), Line: "before 1970, ünïcödé \x00 bytes"},
		{Timestamp: ts(253402300799, 999999999), Line: "the last valid second", StructuredMetadata: md("empty", "", "", "no name")},
		{Timestamp: ts(-62135596800, 0), Line: "the first valid second"},
		{Line: "no timestamp at all"},
	}

	flat := map[string]logproto.Stream{
		"no entries":   {Labels: `{app="a"}`},
		"with a hash":  {Labels: `{app="a"}`, Hash: 99, Entries: entries},
		"no labels":    {Entries: entries[:1]},
		"bad labels":   {Labels: `{app=`, Entries: entries[:1]},
		"every entry":  {Labels: `{app="a", env="prod"}`, Entries: entries},
		"many entries": {Labels: `{app="many"}`, Entries: testEntries(500, 3)},
	}
	for name, s := range flat {
		t.Run("flat/"+name, func(t *testing.T) {
			require.Zero(t, requireDecodesAsTheKafkaDecoder(t, encodeFlat(t, s)), "a canonical record is not copied")
		})
	}

	nested := map[string]logproto.InternalStreamAdapter{
		"no resources": {Labels: `{app="a"}`, Hash: 7},
		"no attributes": {Labels: `{app="a"}`, ResourceLogs: []logproto.ResourceLogs{{
			ScopeLogs: []logproto.ScopeLogs{{Entries: entries}},
		}}},
		"resource and scope attributes": {Labels: `{app="a"}`, Hash: 3, ResourceLogs: []logproto.ResourceLogs{{
			Attrs: md("service", "svc", "host", "h1", "shared", "resource"),
			ScopeLogs: []logproto.ScopeLogs{
				{Attrs: md("scope", "s1", "shared", "scope", "scope", "duplicate"), Entries: []push.Entry{
					{Timestamp: ts(1, 0), Line: "inherits", StructuredMetadata: nil},
					{Timestamp: ts(2, 0), Line: "overrides", StructuredMetadata: md("host", "own", "shared", "entry")},
					{Timestamp: ts(3, 0), Line: "duplicate own", StructuredMetadata: md("k", "1", "k", "2")},
				}},
				{Entries: []push.Entry{{Timestamp: ts(4, 0), Line: "the resource's only"}}},
				{Attrs: md("only", "scope")},
			},
		}, {
			ScopeLogs: []logproto.ScopeLogs{{Attrs: md("second", "resource"), Entries: entries[:2]}},
		}, {
			Attrs: md("no", "scopes"),
		}}},
	}
	for name, s := range nested {
		t.Run("nested/"+name, func(t *testing.T) {
			require.Zero(t, requireDecodesAsTheKafkaDecoder(t, encodeNested(t, s)), "a canonical record is not copied")
		})
	}

	t.Run("an empty record", func(t *testing.T) {
		require.Zero(t, requireDecodesAsTheKafkaDecoder(t, nil))
	})
}

// testEntries returns n entries with pairs pairs of structured metadata each,
// some of them shared and some unique.
func testEntries(n, pairs int) []push.Entry {
	out := make([]push.Entry, n)
	for i := range out {
		out[i] = push.Entry{Timestamp: time.Unix(int64(i), int64(i)).UTC(), Line: fmt.Sprintf("line %d %s", i, strings.Repeat("x", i%50))}
		for j := range pairs {
			value := fmt.Sprint(j)
			if j == 0 {
				value = fmt.Sprintf("%016x", i)
			}
			out[i].StructuredMetadata = append(out[i].StructuredMetadata, push.LabelAdapter{Name: fmt.Sprintf("key%d", j), Value: value})
		}
	}
	return out
}

// randomStream returns a random stream in both encodings, the nested one with
// random groups and attributes.
func randomStream(rng *rand.Rand) (logproto.Stream, logproto.InternalStreamAdapter) {
	names := []string{"a", "b", "c", "trace_id", ""}
	attrs := func(n int) push.LabelsAdapter {
		var out push.LabelsAdapter
		for range rng.IntN(n + 1) {
			out = append(out, push.LabelAdapter{Name: names[rng.IntN(len(names))], Value: fmt.Sprint(rng.IntN(3))})
		}
		return out
	}
	entry := func() push.Entry {
		return push.Entry{
			Timestamp:          time.Unix(rng.Int64N(1<<34)-1<<33, rng.Int64N(1e9)).UTC(),
			Line:               strings.Repeat("l", rng.IntN(40)),
			StructuredMetadata: attrs(3),
		}
	}
	labels := fmt.Sprintf(`{app="%d"}`, rng.IntN(4))
	flat := logproto.Stream{Labels: labels, Hash: rng.Uint64()}
	for range rng.IntN(20) {
		flat.Entries = append(flat.Entries, entry())
	}
	nested := logproto.InternalStreamAdapter{Labels: labels, Hash: rng.Uint64()}
	for range rng.IntN(4) {
		r := logproto.ResourceLogs{Attrs: attrs(3)}
		for range rng.IntN(4) {
			s := logproto.ScopeLogs{Attrs: attrs(3)}
			for range rng.IntN(6) {
				s.Entries = append(s.Entries, entry())
			}
			r.ScopeLogs = append(r.ScopeLogs, s)
		}
		nested.ResourceLogs = append(nested.ResourceLogs, r)
	}
	return flat, nested
}

func TestViewDecoder_DecodesRandomStreamsAsTheKafkaDecoder(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		flat, nested := randomStream(rng)
		require.Zero(t, requireDecodesAsTheKafkaDecoder(t, encodeFlat(t, flat)))
		require.Zero(t, requireDecodesAsTheKafkaDecoder(t, encodeNested(t, nested)))
	}
}

// A record in a form that distributors never write, as one with a field
// twice, a field that the decoder does not read, an invalid timestamp or bytes
// that are not protobuf, goes through the copying decoder, which decodes it as
// it would, or fails.
func TestViewDecoder_CopiesRecordsInOtherForms(t *testing.T) {
	valid := encodeFlat(t, logproto.Stream{Labels: `{app="a"}`, Entries: testEntries(3, 1)})
	entry := func(fields ...[]byte) []byte {
		var e []byte
		for _, f := range fields {
			e = append(e, f...)
		}
		rec := protowire.AppendTag(nil, 1, protowire.BytesType)
		rec = protowire.AppendString(rec, `{app="a"}`)
		rec = protowire.AppendTag(rec, 2, protowire.BytesType)
		return protowire.AppendBytes(rec, e)
	}
	timestamp := func(sec uint64, nsec uint64) []byte {
		var ts []byte
		ts = protowire.AppendTag(ts, 1, protowire.VarintType)
		ts = protowire.AppendVarint(ts, sec)
		ts = protowire.AppendTag(ts, 2, protowire.VarintType)
		ts = protowire.AppendVarint(ts, nsec)
		f := protowire.AppendTag(nil, 1, protowire.BytesType)
		return protowire.AppendBytes(f, ts)
	}
	line := func(s string) []byte {
		f := protowire.AppendTag(nil, 2, protowire.BytesType)
		return protowire.AppendString(f, s)
	}
	for name, tc := range map[string]struct {
		data   []byte
		copies float64
	}{
		"an unknown field": {data: protowire.AppendVarint(protowire.AppendTag(append([]byte(nil), valid...), 9, protowire.VarintType), 1), copies: 1},
		"the labels twice": {data: protowire.AppendString(protowire.AppendTag(append([]byte(nil), valid...), 1, protowire.BytesType), `{app="b"}`), copies: 1},
		"a line twice":     {data: entry(timestamp(1, 0), line("first"), line("second")), copies: 1},
		"parsed labels": {data: encodeFlat(t, logproto.Stream{Labels: `{app="a"}`, Entries: []push.Entry{
			{Timestamp: time.Unix(1, 0).UTC(), Line: "l", Parsed: push.LabelsAdapter{{Name: "p", Value: "v"}}},
		}}), copies: 1},
		"a timestamp past 9999": {data: entry(timestamp(253402300800, 0), line("l")), copies: 1},
		"negative nanoseconds":  {data: entry(timestamp(1, math.MaxUint64), line("l")), copies: 1},
		"both encodings":        {data: protowire.AppendVarint(protowire.AppendTag(append([]byte(nil), valid...), 2, protowire.VarintType), 1), copies: 1},
		"truncated":             {data: valid[:len(valid)-3], copies: 1},
		"not protobuf":          {data: []byte("\xff\xff\xff\xff not protobuf"), copies: 1},
		"a valid one":           {data: entry(timestamp(1, 5), line("l")), copies: 0},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.copies, requireDecodesAsTheKafkaDecoder(t, tc.data))
		})
	}
}

func FuzzViewDecoder(f *testing.F) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 20 {
		flat, nested := randomStream(rng)
		f.Add(encodeFlat(f, flat))
		f.Add(encodeNested(f, nested))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		requireDecodesAsTheKafkaDecoder(t, data)
	})
}

// The entries point into the record, and release drops them, so the decoder
// keeps no record alive.
func TestViewDecoder_PointsIntoTheRecord(t *testing.T) {
	data := encodeFlat(t, logproto.Stream{Labels: `{app="a"}`, Entries: testEntries(10, 2)})
	d := newStreamDecoder(true, prometheus.NewCounter(prometheus.CounterOpts{Name: "copies"})).(*viewDecoder)
	entries, _, err := d.decode(data)
	require.NoError(t, err)
	inRecord := func(s string) bool {
		p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		start := uintptr(unsafe.Pointer(unsafe.SliceData(data)))
		return p >= start && p+uintptr(len(s)) <= start+uintptr(len(data))
	}
	for _, e := range entries {
		require.True(t, inRecord(e.Line))
		for _, m := range e.StructuredMetadata {
			require.True(t, inRecord(m.Name))
			require.True(t, inRecord(m.Value))
		}
	}
	d.release()
	require.Empty(t, d.entries)
	for _, e := range d.entries[:cap(d.entries)] {
		require.Zero(t, e, "release clears the entries")
	}
	for _, m := range d.metadata[:cap(d.metadata)] {
		require.Zero(t, m, "release clears the metadata")
	}
}

// A warm decoder allocates nothing for a record whose labels it parsed before.
func TestViewDecoder_AllocatesNothingWarm(t *testing.T) {
	records := map[string][]byte{
		"flat": encodeFlat(t, logproto.Stream{Labels: `{app="a"}`, Entries: testEntries(100, 3)}),
		"nested": encodeNested(t, logproto.InternalStreamAdapter{Labels: `{app="a"}`, ResourceLogs: []logproto.ResourceLogs{{
			Attrs:     push.LabelsAdapter{{Name: "service", Value: "svc"}},
			ScopeLogs: []logproto.ScopeLogs{{Attrs: push.LabelsAdapter{{Name: "scope", Value: "s"}}, Entries: testEntries(100, 3)}},
		}}}),
	}
	for name, data := range records {
		t.Run(name, func(t *testing.T) {
			d := newStreamDecoder(true, prometheus.NewCounter(prometheus.CounterOpts{Name: "copies"}))
			_, _, err := d.decode(data)
			require.NoError(t, err)
			d.release()
			allocs := testing.AllocsPerRun(100, func() {
				_, _, err := d.decode(data)
				if err != nil {
					panic(err)
				}
				d.release()
			})
			require.Zero(t, allocs)
		})
	}
}

func BenchmarkDecode(b *testing.B) {
	records := map[string][]byte{
		"flat": encodeFlat(b, logproto.Stream{Labels: `{app="a"}`, Entries: testEntries(100, 3)}),
		"nested": encodeNested(b, logproto.InternalStreamAdapter{Labels: `{app="a"}`, ResourceLogs: []logproto.ResourceLogs{{
			ScopeLogs: []logproto.ScopeLogs{{Entries: testEntries(100, 3)}},
		}}}),
	}
	for name, data := range records {
		for _, zeroCopy := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/zero_copy=%t", name, zeroCopy), func(b *testing.B) {
				d := newStreamDecoder(zeroCopy, prometheus.NewCounter(prometheus.CounterOpts{Name: "copies"}))
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if _, _, err := d.decode(data); err != nil {
						b.Fatal(err)
					}
					d.release()
				}
			})
		}
	}
}
