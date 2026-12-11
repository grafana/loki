package kafka

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestEncoderDecoder(t *testing.T) {
	tests := []struct {
		name        string
		stream      logproto.Stream
		maxSize     int
		expectSplit bool
	}{
		{
			name:        "Small stream, no split",
			stream:      generateStream(10, 100),
			maxSize:     1024 * 1024,
			expectSplit: false,
		},
		{
			name:        "Large stream, expect split",
			stream:      generateStream(1000, 1000),
			maxSize:     1024 * 10,
			expectSplit: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decoder, err := NewDecoder("test", nil)
			require.NoError(t, err)

			records, err := EncodeInternal(0, "test-tenant", *logproto.FromStream(tt.stream), tt.maxSize)
			require.NoError(t, err)

			if tt.expectSplit {
				require.Greater(t, len(records), 1)
			} else {
				require.Equal(t, 1, len(records))
			}

			var decodedEntries []logproto.Entry
			var decodedLabels labels.Labels

			for _, record := range records {
				stream, ls, err := decoder.Decode(record.Value)
				require.NoError(t, err)
				decodedEntries = append(decodedEntries, stream.Entries...)
				if decodedLabels.IsEmpty() {
					decodedLabels = ls
				} else {
					require.Equal(t, decodedLabels, ls)
				}
			}

			require.Equal(t, tt.stream.Labels, decodedLabels.String())
			require.Equal(t, len(tt.stream.Entries), len(decodedEntries))
			for i, entry := range tt.stream.Entries {
				require.Equal(t, entry.Timestamp.UTC(), decodedEntries[i].Timestamp.UTC())
				require.Equal(t, entry.Line, decodedEntries[i].Line)
			}
		})
	}
}

func TestEncoderSingleEntryTooLarge(t *testing.T) {
	stream := generateStream(1, 1000)

	_, err := EncodeInternal(0, "test-tenant", *logproto.FromStream(stream), 100)
	require.Error(t, err)
	require.Contains(t, err.Error(), "single entry")
}
func TestEncoderDecoderEmptyStream(t *testing.T) {
	decoder, err := NewDecoder("test", nil)
	require.NoError(t, err)

	stream := logproto.InternalStreamAdapter{
		Labels: `{app="test"}`,
	}

	records, err := EncodeInternal(0, "test-tenant", stream, 10<<20)
	require.NoError(t, err)
	require.Len(t, records, 1)

	decodedStream, decodedLabels, err := decoder.Decode(records[0].Value)
	require.NoError(t, err)
	require.Equal(t, stream.Labels, decodedLabels.String())
	require.Empty(t, decodedStream.Entries)
}

func TestStreamLabels(t *testing.T) {
	entries := []logproto.Entry{{Timestamp: time.Unix(0, 1), Line: "first"}}
	tests := []struct {
		name    string
		stream  logproto.Stream
		maxSize int
		split   bool // the stream must be split across several records
		wantErr bool // the encoder leaves the labels out, so there are none to read
	}{
		{
			name:   "single label",
			stream: logproto.Stream{Labels: `{app="test"}`, Hash: 999, Entries: entries},
		},
		{
			name:   "no hash",
			stream: logproto.Stream{Labels: `{app="test"}`, Entries: entries},
		},
		{
			// Over 127 bytes, so the length takes a two byte varint.
			name: "many labels",
			stream: logproto.Stream{
				Labels: labels.FromStrings(
					"app", "checkout", "cluster", "prod-eu-west-0", "container", "checkout-api",
					"env", "prod", "job", "checkout/checkout-api", "namespace", "checkout",
					"pod", "checkout-api-7d9f8b6c5d-x2x9k", "service_name", "checkout-api",
				).String(),
				Entries: entries,
			},
		},
		{
			// Over 16KiB, so the length takes a three byte varint.
			name:   "very long label value",
			stream: logproto.Stream{Labels: labels.FromStrings("app", strings.Repeat("a", 20<<10)).String(), Entries: entries},
		},
		{
			name: "escaped and non-ASCII values",
			stream: logproto.Stream{
				Labels:  labels.FromStrings("app", `say "hi"`, "city", "Zürich", "path", `C:\tmp`).String(),
				Entries: entries,
			},
		},
		{
			name: "structured metadata",
			stream: logproto.Stream{
				Labels: `{app="test"}`,
				Entries: []logproto.Entry{{
					Timestamp:          time.Unix(0, 1),
					Line:               "first",
					StructuredMetadata: logproto.FromLabelsToLabelAdapters(labels.FromStrings("trace_id", "abc", "user", "bob")),
				}},
			},
		},
		{
			name:    "split into several records",
			stream:  generateStream(100, 1000),
			maxSize: 10 << 10,
			split:   true,
		},
		{
			name:    "no labels",
			stream:  logproto.Stream{Entries: entries},
			wantErr: true,
		},
	}

	decoder, err := NewDecoder("test", nil)
	require.NoError(t, err)

	for _, tc := range tests {
		maxSize := tc.maxSize
		if maxSize == 0 {
			maxSize = 10 << 20
		}

		t.Run(tc.name, func(t *testing.T) {
			records, err := EncodeInternal(0, "test-tenant", *logproto.FromStream(tc.stream), maxSize)
			require.NoError(t, err)
			if tc.split {
				require.Greater(t, len(records), 1)
			}

			for _, record := range records {
				ls, err := StreamLabels(record.Value)
				if tc.wantErr {
					require.Error(t, err)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, tc.stream.Labels, string(ls))

				// The labels are the ones the record decodes to.
				stream, err := decoder.DecodeWithoutLabels(record.Value)
				require.NoError(t, err)
				require.Equal(t, stream.Labels, string(ls))

				// Cut inside the labels, which come first.
				_, err = StreamLabels(record.Value[:4])
				require.Error(t, err)
			}
		})
	}

	_, err = StreamLabels(nil)
	require.Error(t, err)
}

func TestDecodeResetsOutputAcrossRecords(t *testing.T) {
	native := logproto.Stream{Labels: `{app="native"}`, Hash: 999, Entries: []push.Entry{internalEntry("a")}}
	larger := logproto.Stream{Labels: `{app="larger"}`, Entries: []push.Entry{internalEntry("a"), internalEntry("b"), internalEntry("c")}}
	tests := []struct {
		name        string
		stream      logproto.InternalStreamAdapter
		wantEntries []push.Entry
	}{
		{"native", *logproto.FromStream(native), native.Entries},
		{
			name: "shared attributes",
			stream: logproto.InternalStreamAdapter{
				Labels: `{app="shared"}`,
				ResourceLogs: []logproto.ResourceLogs{{
					Attrs: internalAttrs("host", "host-1"),
					ScopeLogs: []logproto.ScopeLogs{{
						Attrs:   internalAttrs("scope", "lib"),
						Entries: []push.Entry{internalEntry("a", "trace_id", "1"), internalEntry("b")},
					}},
				}},
			},
			wantEntries: []push.Entry{
				internalEntry("a", "host", "host-1", "scope", "lib", "trace_id", "1"),
				internalEntry("b", "host", "host-1", "scope", "lib"),
			},
		},
		{"larger native record", *logproto.FromStream(larger), larger.Entries},
		{
			name: "empty nested group",
			stream: logproto.InternalStreamAdapter{
				Labels:       `{app="empty"}`,
				ResourceLogs: []logproto.ResourceLogs{{ScopeLogs: []logproto.ScopeLogs{{}}}},
			},
		},
	}
	decoder, err := NewDecoder("test", nil)
	require.NoError(t, err)
	// Reuse one decoder in order; repeat to check reuse after the empty record.
	for cycle := range 2 {
		for _, tc := range tests {
			t.Run(fmt.Sprintf("cycle %d/%s", cycle, tc.name), func(t *testing.T) {
				got, ls, err := decoder.Decode(marshalInternalStream(t, tc.stream))
				require.NoError(t, err)
				require.Equal(t, tc.stream.Labels, got.Labels)
				require.Equal(t, tc.stream.Labels, ls.String())
				require.Equal(t, tc.stream.Hash, got.Hash)
				require.Len(t, got.Entries, len(tc.wantEntries))
				for i, want := range tc.wantEntries {
					require.Equal(t, want.Timestamp, got.Entries[i].Timestamp)
					require.Equal(t, want.Line, got.Entries[i].Line)
					require.ElementsMatch(t, want.StructuredMetadata, got.Entries[i].StructuredMetadata)
				}
			})
		}
	}
}

func TestDecoderFailures(t *testing.T) {
	legacy := logproto.Stream{Labels: `{app="test"}`, Entries: []push.Entry{internalEntry("legacy")}}
	legacyData, err := legacy.Marshal()
	require.NoError(t, err)
	legacy.Hash = 123
	legacyHashOnly := logproto.Stream{Labels: legacy.Labels, Hash: legacy.Hash}
	legacyHashOnlyData, err := legacyHashOnly.Marshal()
	require.NoError(t, err)
	valid := marshalInternalStream(t, *logproto.FromStream(legacy))
	badLabels := marshalInternalStream(t, logproto.InternalStreamAdapter{Labels: `{app=`})
	for _, tc := range []struct {
		name                string
		data                []byte
		decodeReason        string
		withoutLabelsReason string
	}{
		{"legacy entries", legacyData, "legacy_format", "legacy_format"},
		{"legacy hash only", legacyHashOnlyData, "legacy_format", "legacy_format"},
		{"malformed", []byte("invalid data"), "invalid_record", "invalid_record"},
		{"truncated nested", valid[:len(valid)-1], "invalid_record", "invalid_record"},
		{"truncated flat", legacyData[:len(legacyData)-1], "invalid_record", "invalid_record"},
		{"invalid labels", badLabels, "invalid_labels", ""},
		{"empty data", nil, "", "invalid_record"},
	} {
		for _, method := range []struct {
			name   string
			decode func(*Decoder, []byte) (logproto.Stream, error)
			reason string
		}{
			{"Decode", func(d *Decoder, data []byte) (logproto.Stream, error) {
				stream, _, err := d.Decode(data)
				return stream, err
			}, tc.decodeReason},
			{"DecodeWithoutLabels", (*Decoder).DecodeWithoutLabels, tc.withoutLabelsReason},
		} {
			t.Run(tc.name+"/"+method.name, func(t *testing.T) {
				reg := prometheus.NewRegistry()
				// Recreated decoders share counters; different consumers keep separate totals.
				for _, consumer := range []string{"first", "first", "second"} {
					decoder, err := NewDecoder(consumer, reg)
					require.NoError(t, err)
					_, err = method.decode(decoder, tc.data)
					if method.reason == "" {
						require.NoError(t, err)
					} else {
						require.Error(t, err)
						var legacyErr *LegacyRecordError
						require.Equal(t, method.reason == "legacy_format", errors.As(err, &legacyErr))
					}

					// The next valid record must decode cleanly.
					got, err := method.decode(decoder, valid)
					require.NoError(t, err)
					require.Equal(t, legacy, got)
				}
				if method.reason == "" {
					require.Zero(t, testutil.CollectAndCount(reg, "loki_kafka_decode_failures_total"))
					return
				}
				require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(fmt.Sprintf(`
# HELP loki_kafka_decode_failures_total Number of Kafka records that failed decoding, by consumer and reason.
# TYPE loki_kafka_decode_failures_total counter
loki_kafka_decode_failures_total{consumer="first",reason="%[1]s"} 2
loki_kafka_decode_failures_total{consumer="second",reason="%[1]s"} 1
`, method.reason)), "loki_kafka_decode_failures_total"))
			})
		}
	}
}

// Partition ingesters share a decoder across concurrent workers.
func TestDecodeWithoutLabelsIsSafeForConcurrentUse(t *testing.T) {
	decoder, err := NewDecoder("test", nil)
	require.NoError(t, err)
	for i := range 8 {
		stream := logproto.Stream{
			Labels:  fmt.Sprintf(`{app="test-%d"}`, i),
			Hash:    uint64(i),
			Entries: []push.Entry{internalEntry(fmt.Sprintf("line-%d", i))},
		}
		data := marshalInternalStream(t, *logproto.FromStream(stream))
		t.Run(fmt.Sprintf("stream %d", i), func(t *testing.T) {
			t.Parallel()
			for range 50 {
				got, err := decoder.DecodeWithoutLabels(data)
				require.NoError(t, err)
				require.Equal(t, stream, got)
			}
		})
	}
}

func BenchmarkEncodeDecode(b *testing.B) {
	decoder, _ := NewDecoder("test", nil)
	stream := logproto.FromStream(generateStream(1000, 200))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		records, err := EncodeInternal(0, "test-tenant", *stream, 10<<20)
		if err != nil {
			b.Fatal(err)
		}
		for _, record := range records {
			_, _, err := decoder.Decode(record.Value)
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}

func marshalInternalStream(t testing.TB, stream logproto.InternalStreamAdapter) []byte {
	t.Helper()
	data, err := stream.Marshal()
	require.NoError(t, err)
	return data
}

// Helper function to generate a test stream
func generateStream(entries, lineLength int) logproto.Stream {
	stream := logproto.Stream{
		Labels:  `{app="test", env="prod"}`,
		Entries: make([]logproto.Entry, entries),
	}

	for i := range entries {
		stream.Entries[i] = logproto.Entry{
			Timestamp: time.Now(),
			Line:      generateRandomString(lineLength),
		}
	}

	return stream
}

// Helper function to generate a random string
func generateRandomString(length int) string {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, length)
	for i := range b {
		b[i] = charset[rand.Intn(len(charset))]
	}
	return string(b)
}
