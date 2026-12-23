package logsobj

import (
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestBuilder_LabelEncoding(t *testing.T) {
	now := time.Unix(10_000, 0)

	appendStreams := func(t *testing.T, b *Builder) {
		t.Helper()
		for i := range 16 {
			require.NoError(t, b.Append(logproto.Stream{
				Labels: fmt.Sprintf(`{app="app-%d", pod="pod-%02d"}`, i%2, i),
				Entries: []push.Entry{{
					Timestamp: time.Unix(int64(1000+i), 0),
					Line:      fmt.Sprintf("line %d", i),
					StructuredMetadata: push.LabelsAdapter{
						{Name: "severity", Value: fmt.Sprintf("level-%d", i%3)},
						{Name: "trace_id", Value: fmt.Sprintf("trace-%02d", i)},
					},
				}},
			}, now))
		}
	}

	dictionary := map[string]string{
		"app":      "ENCODING_TYPE_DICTIONARY",
		"pod":      "ENCODING_TYPE_PLAIN",
		"severity": "ENCODING_TYPE_DICTIONARY",
		"trace_id": "ENCODING_TYPE_PLAIN",
	}
	plain := map[string]string{
		"app":      "ENCODING_TYPE_PLAIN",
		"pod":      "ENCODING_TYPE_PLAIN",
		"severity": "ENCODING_TYPE_PLAIN",
		"trace_id": "ENCODING_TYPE_PLAIN",
	}

	for _, f := range builderFlushes {
		t.Run(f.name+" writes the label encoding of the overrides and applies a change to the next object", func(t *testing.T) {
			oneShard := streams.MustShardLayoutFromBuckets(1)
			overrides := &mutableOverrides{schema: []string{"label:pod"}, shardLayout: &oneShard, labelEncoding: labelencoding.Dictionary}
			b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
			require.NoError(t, err)

			appendStreams(t, b)
			overrides.labelEncoding = labelencoding.Plain
			first, firstCloser, err := f.flush(t, b)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, firstCloser.Close()) })
			require.Equal(t, dictionary, labelColumnEncodings(t, first))
			require.Len(t, recordLines(t, first, testTenant), 16)

			appendStreams(t, b)
			second, secondCloser, err := f.flush(t, b)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, secondCloser.Close()) })
			require.Equal(t, plain, labelColumnEncodings(t, second))
		})
	}

	t.Run("NoTenantOverrides keeps every label column plain", func(t *testing.T) {
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		appendStreams(t, b)

		obj, closer, err := b.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		require.Equal(t, plain, labelColumnEncodings(t, obj))
	})
}

// builderFlushes are the two ways to flush a [Builder] into an object.
var builderFlushes = []struct {
	name  string
	flush func(t *testing.T, b *Builder) (*dataobj.Object, io.Closer, error)
}{
	{name: "Flush", flush: func(_ *testing.T, b *Builder) (*dataobj.Object, io.Closer, error) { return b.Flush() }},
	{name: "FlushAndSort", flush: func(t *testing.T, b *Builder) (*dataobj.Object, io.Closer, error) { return b.FlushAndSort(t.Context()) }},
}

// labelColumnEncodings returns the page encoding of each stream label column
// and each structured metadata column of obj, by column name. It requires all
// pages of a column to share one encoding.
func labelColumnEncodings(t *testing.T, obj *dataobj.Object) map[string]string {
	t.Helper()

	got := map[string]string{}
	record := func(name string, encodings []string) {
		require.NotEmpty(t, encodings, "column %s has no pages", name)
		for _, encoding := range encodings {
			if prev, ok := got[name]; ok {
				require.Equal(t, prev, encoding, "column %s mixes encodings", name)
			}
			got[name] = encoding
		}
	}

	for _, sec := range obj.Sections().Filter(streams.CheckSection) {
		section, err := streams.Open(t.Context(), sec)
		require.NoError(t, err)
		stats, err := streams.ReadStats(t.Context(), section)
		require.NoError(t, err)
		for _, column := range stats.Columns {
			if column.Type != streams.ColumnTypeLabel.String() {
				continue
			}
			var encodings []string
			for _, page := range column.Pages {
				encodings = append(encodings, page.Encoding)
			}
			record(column.Name, encodings)
		}
	}
	for _, sec := range obj.Sections().Filter(logs.CheckSection) {
		section, err := logs.Open(t.Context(), sec)
		require.NoError(t, err)
		stats, err := logs.ReadStats(t.Context(), section)
		require.NoError(t, err)
		for _, column := range stats.Columns {
			if column.Type != logs.ColumnTypeMetadata.String() {
				continue
			}
			var encodings []string
			for _, page := range column.Pages {
				encodings = append(encodings, page.Encoding)
			}
			record(column.Name, encodings)
		}
	}
	return got
}
