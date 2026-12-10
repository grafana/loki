package kafka

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestDecodeNestedRecordYieldsFlatStream(t *testing.T) {
	nested := logproto.InternalStreamAdapter{
		Labels: `{app="test"}`,
		Hash:   1234,
		ResourceLogs: []logproto.ResourceLogs{{
			Attrs: []push.LabelAdapter{{Name: "host", Value: "host-1"}},
			ScopeLogs: []logproto.ScopeLogs{{
				Attrs: []push.LabelAdapter{{Name: "scope", Value: "lib"}},
				Entries: []push.Entry{
					{Timestamp: time.Unix(0, 1), Line: "a", StructuredMetadata: push.LabelsAdapter{{Name: "trace_id", Value: "1"}}},
					{Timestamp: time.Unix(0, 2), Line: "b"},
				},
			}},
		}},
	}

	decoder, err := NewDecoder()
	require.NoError(t, err)

	got, ls, err := decoder.Decode(nestedRecord(t, nested).Value)
	require.NoError(t, err)

	require.Equal(t, `{app="test"}`, ls.String())
	require.Equal(t, uint64(1234), got.Hash)
	require.Len(t, got.Entries, 2)
	require.Equal(t, "a", got.Entries[0].Line)
	require.Equal(t, "b", got.Entries[1].Line)
}

// TestDecodeReusesOutputAcrossRecordShapes checks that reused output does not retain fields from earlier records.
func TestDecodeReusesOutputAcrossRecordShapes(t *testing.T) {
	oneNative, err := Encode(0, "test-tenant", logproto.Stream{Labels: `{app="flat"}`, Hash: 999, Entries: []push.Entry{
		{Timestamp: time.Unix(0, 1), Line: "flat line"},
	}}, 10<<20)
	require.NoError(t, err)

	threeNative, err := Encode(0, "test-tenant", logproto.Stream{Labels: `{app="three"}`, Entries: []push.Entry{
		{Timestamp: time.Unix(0, 1), Line: "a"},
		{Timestamp: time.Unix(0, 2), Line: "b"},
		{Timestamp: time.Unix(0, 3), Line: "c"},
	}}, 10<<20)
	require.NoError(t, err)

	oneNested := nestedRecord(t, logproto.InternalStreamAdapter{
		Labels: `{app="nested"}`,
		ResourceLogs: []logproto.ResourceLogs{{
			Attrs: []push.LabelAdapter{{Name: "host", Value: "host-1"}},
			ScopeLogs: []logproto.ScopeLogs{{
				Entries: []push.Entry{{Timestamp: time.Unix(0, 2), Line: "nested line"}},
			}},
		}},
	}).Value

	// A group carrying no entries, rather than labels alone, so the record is unambiguously in
	// the nested encoding.
	emptyNested := nestedRecord(t, logproto.InternalStreamAdapter{
		Labels:       `{app="empty"}`,
		ResourceLogs: []logproto.ResourceLogs{{ScopeLogs: []logproto.ScopeLogs{{}}}},
	}).Value

	decoder, err := NewDecoder()
	require.NoError(t, err)

	// Repeat to exercise reuse after the empty record as well.
	for range 2 {
		got, ls, err := decoder.Decode(oneNative[0].Value)
		require.NoError(t, err)
		require.Equal(t, `{app="flat"}`, ls.String())
		require.Equal(t, uint64(999), got.Hash)
		require.Len(t, got.Entries, 1)
		require.Equal(t, "flat line", got.Entries[0].Line)
		require.Empty(t, got.Entries[0].StructuredMetadata)

		got, ls, err = decoder.Decode(oneNested)
		require.NoError(t, err)
		require.Equal(t, `{app="nested"}`, ls.String())
		require.Zero(t, got.Hash, "hash of the previous record leaked into this one")
		require.Len(t, got.Entries, 1)
		require.Equal(t, "nested line", got.Entries[0].Line)
		require.Equal(t, push.LabelsAdapter{{Name: "host", Value: "host-1"}}, got.Entries[0].StructuredMetadata)

		got, ls, err = decoder.Decode(threeNative[0].Value)
		require.NoError(t, err)
		require.Equal(t, `{app="three"}`, ls.String())
		require.Len(t, got.Entries, 3)

		got, ls, err = decoder.Decode(emptyNested)
		require.NoError(t, err)
		require.Equal(t, `{app="empty"}`, ls.String())
		require.Empty(t, got.Entries, "entries of the previous record leaked into this one")
	}
}

func TestDecodeRejectsLegacyAndInvalidRecords(t *testing.T) {
	legacy := logproto.Stream{Labels: `{app="test"}`, Entries: []push.Entry{{Timestamp: time.Unix(0, 1), Line: "legacy"}}}
	legacyData, err := legacy.Marshal()
	require.NoError(t, err)
	legacy.Hash = 123
	legacyWithHash, err := legacy.Marshal()
	require.NoError(t, err)
	valid := nestedRecord(t, *logproto.FromStream(legacy)).Value
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"legacy entries", legacyData},
		{"legacy entries and hash", legacyWithHash},
		{"malformed", []byte("invalid data")},
		{"truncated", valid[:len(valid)-1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoder, err := NewDecoder()
			require.NoError(t, err)
			_, _, err = decoder.Decode(tc.data)
			require.Error(t, err)
			_, err = decoder.DecodeWithoutLabels(tc.data)
			require.Error(t, err)
			got, _, err := decoder.Decode(valid)
			require.NoError(t, err)
			require.Equal(t, legacy.Hash, got.Hash)
			require.Equal(t, "legacy", got.Entries[0].Line)
		})
	}
}

func BenchmarkDecode(b *testing.B) {
	for _, count := range []int{1, 1000} {
		stream := generateStream(count, 200)
		native := *logproto.FromStream(stream)
		shared := *logproto.FromStream(stream)
		shared.ResourceLogs[0].Attrs = []push.LabelAdapter{
			{Name: "host", Value: "host-1"},
			{Name: "cluster", Value: "prod-eu-west-2"},
			{Name: "namespace", Value: "loki-prod-029"},
		}
		var expanded logproto.Stream
		shared.ToStream(&expanded)
		for _, tc := range []struct {
			name   string
			stream logproto.InternalStreamAdapter
		}{
			{"native", native}, {"expanded attributes", *logproto.FromStream(expanded)}, {"shared attributes", shared},
		} {
			data := nestedRecord(b, tc.stream).Value
			b.Run(fmt.Sprintf("%d entries/%s", count, tc.name), func(b *testing.B) {
				decoder, err := NewDecoder()
				require.NoError(b, err)
				b.ReportAllocs()
				for b.Loop() {
					if _, err := decoder.DecodeWithoutLabels(data); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(len(data)), "wire_bytes")
			})
		}
	}
}

// TestDecodeWithoutLabelsIsSafeForConcurrentUse pins the property the ingester's consumer
// relies on: it decodes records from several goroutines sharing one Decoder.
func TestDecodeWithoutLabelsIsSafeForConcurrentUse(t *testing.T) {
	decoder, err := NewDecoder()
	require.NoError(t, err)

	var values [][]byte
	for i := range 8 {
		stream := logproto.Stream{
			Labels:  fmt.Sprintf(`{app="test-%d"}`, i),
			Hash:    uint64(i),
			Entries: []push.Entry{{Timestamp: time.Unix(0, int64(i+1)), Line: fmt.Sprintf("line-%d", i)}},
		}

		values = append(values, nestedRecord(t, *logproto.FromStream(stream)).Value)
	}

	done := make(chan struct{})
	for _, value := range values {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 50 {
				if _, err := decoder.DecodeWithoutLabels(value); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for range values {
		<-done
	}
}

func nestedRecord(t testing.TB, stream logproto.InternalStreamAdapter) *kgo.Record {
	t.Helper()
	data, err := stream.Marshal()
	require.NoError(t, err)
	return &kgo.Record{Key: []byte("test-tenant"), Value: data}
}
