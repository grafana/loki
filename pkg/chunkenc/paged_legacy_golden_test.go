package chunkenc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

type frozenLegacyRow struct {
	Timestamp int64
	Line      string
	Metadata  []logproto.LabelAdapter
}
type frozenLegacySample struct {
	Timestamp  int64
	Value      float64
	Hash       uint64
	Labels     string
	StreamHash uint64
}
type frozenLegacyFixture struct {
	File, Codec, SHA256 string
	Format              byte
	Entries             []frozenLegacyRow
	Samples             []frozenLegacySample
}

// These bytes and expected hashes were produced by the unmodified writer AND
// reader at the revision recorded below, not by the implementation under test.
func TestPagedFrozenLegacyFacadeCompatibility(t *testing.T) {
	base := filepath.Join("testdata", "legacy-v1-v4")
	raw, err := os.ReadFile(filepath.Join(base, "manifest.json"))
	require.NoError(t, err)
	var manifest struct {
		SourceRevision, Generator string
		Fixtures                  []frozenLegacyFixture
	}
	require.NoError(t, json.Unmarshal(raw, &manifest))
	require.Equal(t, "688a2a1d5a4184e1c13788088248d865ad668a33", manifest.SourceRevision)
	require.Len(t, manifest.Fixtures, 1+3*len(compression.Codecs()))
	coverage := map[string]bool{}
	for _, f := range manifest.Fixtures {
		t.Run(f.File, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(base, f.File))
			require.NoError(t, err)
			require.Equal(t, f.SHA256, fmt.Sprintf("%x", sha256.Sum256(data)))
			require.Equal(t, f.Format, data[4])
			require.False(t, IsPagedChunk(data))
			var facade Facade
			require.NoError(t, facade.UnmarshalFromBuf(data))
			c := facade.LokiChunk()
			require.IsType(t, &MemChunk{}, c)
			require.Equal(t, f.Codec, c.Encoding().String())
			from, through := c.Bounds()
			through = through.Add(time.Nanosecond)
			it, err := c.Iterator(context.Background(), from, through, logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.FromStrings("job", "golden")))
			require.NoError(t, err)
			var rows []frozenLegacyRow
			for it.Next() {
				e := it.At()
				rows = append(rows, frozenLegacyRow{e.Timestamp.UnixNano(), e.Line, append([]logproto.LabelAdapter(nil), e.StructuredMetadata...)})
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, f.Entries, rows)
			ex, err := log.NewLineSampleExtractor(log.BytesExtractor, nil, nil, false, false)
			require.NoError(t, err)
			samples := c.SampleIterator(context.Background(), from, through, ex.ForStream(labels.FromStrings("job", "golden")))
			var got []frozenLegacySample
			for samples.Next() {
				s := samples.At()
				got = append(got, frozenLegacySample{s.Timestamp, s.Value, s.Hash, samples.Labels(), samples.StreamHash()})
			}
			require.NoError(t, samples.Err())
			require.NoError(t, samples.Close())
			require.Equal(t, f.Samples, got, "default identity must match frozen old reader")
			coverage[fmt.Sprintf("%d/%s", f.Format, f.Codec)] = true
		})
	}
	require.True(t, coverage["1/gzip"])
	for format := 2; format <= 4; format++ {
		for _, codec := range compression.Codecs() {
			require.True(t, coverage[fmt.Sprintf("%d/%s", format, codec.String())])
		}
	}
}
