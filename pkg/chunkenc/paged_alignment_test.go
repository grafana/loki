package chunkenc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/util"
)

func legacyPagedFixtureEntries() []logproto.Entry {
	entries := make([]logproto.Entry, 2823)
	for i := range entries {
		entries[i] = logproto.Entry{Timestamp: time.Unix(1000, int64(i)*int64(time.Millisecond)), Line: fmt.Sprintf("row=%04d %s", i, strings.Repeat("body ", 30)), StructuredMetadata: []logproto.LabelAdapter{{Name: "group", Value: fmt.Sprint(i % 7)}}}
	}
	return entries
}

func TestPagedFrozenV5RestoreAndAppend(t *testing.T) {
	for _, fixture := range []string{"snappy", "zstd", "static_snappy"} {
		t.Run(fixture, func(t *testing.T) {
			wire, err := os.ReadFile("testdata/paged_v5_legacy_" + fixture + ".chunk")
			require.NoError(t, err)
			c, err := OpenPagedChunk(wire)
			require.NoError(t, err)
			require.Zero(t, c.flags)
			for _, p := range c.pages {
				require.LessOrEqual(t, p.N, pcPageRows)
			}
			builder, err := RestorePagedBuilder(c)
			require.NoError(t, err)
			decoded := c.DecodeStats()
			require.Positive(t, decoded.DictionaryBytes)
			require.Zero(t, decoded.CoreBytes)
			require.Zero(t, decoded.MetadataBytes)
			require.Zero(t, decoded.BodyBytes)
			snapshot, err := builder.Snapshot()
			require.NoError(t, err)
			restored, err := snapshot.Bytes()
			require.NoError(t, err)
			require.Equal(t, wire, restored, "restoring old checkpoints must not rewrite them")
			expected := legacyPagedFixtureEntries()
			require.Equal(t, expected, pagedReadAll(t, c))
			next := pagedSyntheticEntries("", 2049, time.Unix(2000, 0), 0)
			require.NoError(t, builder.AddBlock(next))
			out, err := builder.Snapshot()
			require.NoError(t, err)
			require.Equal(t, pcFlagVariablePageRows, out.flags)
			require.Len(t, out.pages, len(c.pages)+1)
			require.Equal(t, len(next), out.pages[len(out.pages)-1].N)
			// Old frames stay compressed and unchanged, including a short final page.
			j := 0
			for i := range c.sections {
				if i == c.dictionaryID {
					continue
				}
				old, crc := c.sectionBytes(i)
				got, gotCRC := out.sectionBytes(j)
				require.Equal(t, old, got)
				require.Equal(t, crc, gotCRC)
				j++
			}
			var checkpoint bytes.Buffer
			_, err = out.WriteTo(&checkpoint)
			require.NoError(t, err)
			serialized, err := out.Bytes()
			require.NoError(t, err)
			require.Equal(t, serialized, checkpoint.Bytes())
			reopened, err := OpenPagedChunk(serialized)
			require.NoError(t, err)
			require.Equal(t, append(expected, next...), pagedReadAll(t, reopened))
			after, err := snapshot.Bytes()
			require.NoError(t, err)
			require.Equal(t, wire, after, "appending must not mutate an old snapshot")
		})
	}
}

func TestPagedAlignedColumnsAndReaderLimits(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			entries := legacyPagedFixtureEntries()
			counts := []int{300, 2500, 23}
			c, err := BuildPagedChunk(entries, counts, codec)
			require.NoError(t, err)
			require.Equal(t, pcFlagVariablePageRows, c.flags)
			require.Len(t, c.pages, len(counts))
			require.Len(t, c.units, len(counts))
			for i, p := range c.pages {
				require.Equal(t, counts[i], p.N)
				require.Equal(t, p.First+1, p.End)
				u := c.units[p.First]
				require.Zero(t, u.BodyOff)
				require.Equal(t, c.sections[u.Body].RawLength, u.BodyLen)
			}
			ctx := ContextWithProjectionPlan(util.WithSampleHashVersion(context.Background(), util.SampleHashV2), ProjectionPlan{NeedBody: true, NeedMetadata: true})
			ex, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
			require.NoError(t, err)
			from, to := c.Bounds()
			it := c.SampleIterator(ctx, from, to.Add(time.Nanosecond), ex.ForStream(labels.EmptyLabels()))
			n := 0
			for it.Next() {
				n++
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, len(entries), n)
			bodyBytes := 0
			for _, e := range entries {
				bodyBytes += len(e.Line)
			}
			require.EqualValues(t, bodyBytes, c.DecodeStats().BodyBytes)
			wire, err := c.Bytes()
			require.NoError(t, err)
			legacy := append([]byte(nil), wire...)
			legacy[5] = 0
			_, err = OpenPagedChunk(legacy)
			require.Error(t, err, "old layout must retain its 1024-row validation")
			for _, offset := range []int{5, 6, 7} {
				bad := append([]byte(nil), wire...)
				bad[offset] = 0x80
				_, err = OpenPagedChunk(bad)
				require.Error(t, err)
			}
		})
	}
}

func TestPagedAlignedLargePageCancellation(t *testing.T) {
	c, _, pool := poolingChunk(t, compression.Snappy, 4096, []int{4096})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := pcNewRaw(ctx, pcBlock{c: c, page: 0}, ProjectionPlan{NeedBody: true, NeedMetadata: true})
	require.True(t, r.Next())
	cancel()
	rows := 1
	for r.Next() {
		rows++
	}
	require.ErrorIs(t, r.err, context.Canceled)
	require.LessOrEqual(t, rows, pcPageRows)
	assertRawReleased(t, r)
	assertNoLeases(t, pool)
}
