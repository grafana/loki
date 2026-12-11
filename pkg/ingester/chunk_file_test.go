package ingester

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

func testChunkFileHeader() chunkFileHeader {
	return chunkFileHeader{
		tenant:           "tenant",
		labels:           `{app="a"}`,
		policy:           "policy",
		from:             time.Unix(10, 5),
		through:          time.Unix(20, 7),
		entries:          3,
		uncompressedSize: 120,
		cutAt:            time.Unix(30, 0),
		start:            position{offset: 4, index: 1},
		end:              position{offset: 9, index: 2},
	}
}

func TestChunkFile_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	h := testChunkFileHeader()
	data := []byte("chunk data")

	path, size, err := writeChunkFile(dir, h, data)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, info.Size(), size)
	require.Equal(t, dir, filepath.Dir(path))
	require.True(t, strings.HasSuffix(path, chunkFileSuffix))

	h.dataSize = len(data)
	got, err := readChunkFileHeader(path)
	require.NoError(t, err)
	require.Equal(t, h, got)

	got, gotData, err := readChunkFile(path)
	require.NoError(t, err)
	require.Equal(t, h, got)
	require.Equal(t, data, gotData)

	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1, "no temporary file is left")
}

func TestChunkFile_Corrupt(t *testing.T) {
	h := testChunkFileHeader()
	data := []byte("chunk data")
	prefix := len(encodeChunkFilePrefix(h))

	for _, tc := range []struct {
		name string
		// corrupt changes the file's bytes.
		corrupt func(b []byte) []byte
		// headerOK is whether the header can still be read.
		headerOK bool
	}{
		{name: "magic", corrupt: func(b []byte) []byte { b[0]++; return b }},
		{name: "version", corrupt: func(b []byte) []byte { b[4]++; return b }},
		{name: "header", corrupt: func(b []byte) []byte { b[8]++; return b }},
		{name: "header checksum", corrupt: func(b []byte) []byte { b[prefix-1]++; return b }},
		{name: "data", corrupt: func(b []byte) []byte { b[prefix]++; return b }, headerOK: true},
		{name: "data checksum", corrupt: func(b []byte) []byte { b[len(b)-1]++; return b }, headerOK: true},
		{name: "truncated data", corrupt: func(b []byte) []byte { return b[:len(b)-1] }, headerOK: true},
		{name: "truncated header", corrupt: func(b []byte) []byte { return b[:prefix-2] }},
		{name: "a few bytes", corrupt: func(b []byte) []byte { return b[:3] }},
		{name: "empty", corrupt: func([]byte) []byte { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _, err := writeChunkFile(t.TempDir(), h, data)
			require.NoError(t, err)
			b, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, tc.corrupt(b), 0o644))

			_, err = readChunkFileHeader(path)
			if tc.headerOK {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errCorruptChunkFile)
			}
			_, _, err = readChunkFile(path)
			require.ErrorIs(t, err, errCorruptChunkFile)
		})
	}
}

// moveToDisk moves the data of the i-th chunk of s, which must be closed, to a
// chunk file in dir, as a read replica does, and returns the file's path.
func moveToDisk(t *testing.T, s *stream, i int, dir string) string {
	t.Helper()
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	c := s.chunks[i]
	require.True(t, c.closed)
	require.NoError(t, c.chunk.Close())
	data, err := c.chunk.BytesWith(nil)
	require.NoError(t, err)

	from, through := c.chunk.Bounds()
	h := chunkFileHeader{
		tenant:           s.tenant,
		labels:           s.labelsString,
		from:             from,
		through:          through,
		entries:          c.chunk.Size(),
		uncompressedSize: c.chunk.UncompressedSize(),
		cutAt:            time.Now(),
		start:            c.start,
		end:              c.end,
	}
	path, size, err := writeChunkFile(dir, h, data)
	require.NoError(t, err)
	h.dataSize = len(data)
	c.disk, c.chunk, c.flushed = newDiskChunk(path, size, h), nil, time.Now()
	return path
}

// diskChunksTestStream returns a stream with the entries of entriesWithMetadata
// in three chunks, of which the first two are on disk in dir.
func diskChunksTestStream(t *testing.T, dir string) (*instance, *stream, []logproto.Entry) {
	t.Helper()
	inst, _ := newPositionsTestInstance(t)
	entries := lineEntries(time.Unix(100, 0), "abcde")
	entries[1].StructuredMetadata = push.LabelsAdapter{{Name: "trace_id", Value: "1"}}
	entries[4].StructuredMetadata = push.LabelsAdapter{{Name: "trace_id", Value: "2"}}
	pushRecord(t, inst, 1, `{app="a"}`, entries...)

	s := mustLoadStream(t, inst, `{app="a"}`)
	require.Len(t, s.chunks, 3)
	moveToDisk(t, s, 0, dir)
	moveToDisk(t, s, 1, dir)
	return inst, s, entries
}

func readEntries(t *testing.T, it iter.EntryIterator) []logproto.Entry {
	t.Helper()
	defer it.Close()
	var got []logproto.Entry
	for it.Next() {
		got = append(got, it.At())
	}
	require.NoError(t, it.Err())
	return got
}

func TestStream_DiskChunks(t *testing.T) {
	_, s, entries := diskChunksTestStream(t, t.TempDir())
	require.False(t, s.chunks[0].inMemory())
	require.True(t, s.chunks[2].inMemory())
	from, through := s.Bounds()
	require.Equal(t, entries[0].Timestamp, from)
	require.Equal(t, entries[4].Timestamp, through)
	pipeline := log.NewNoopPipeline().ForStream(labels.FromStrings("app", "a"))

	t.Run("forward", func(t *testing.T) {
		it, err := s.Iterator(context.Background(), nil, from, through.Add(time.Nanosecond), logproto.FORWARD, pipeline)
		require.NoError(t, err)
		require.Equal(t, entries, readEntries(t, it))
	})

	t.Run("backward", func(t *testing.T) {
		it, err := s.Iterator(context.Background(), nil, from, through.Add(time.Nanosecond), logproto.BACKWARD, pipeline)
		require.NoError(t, err)
		want := make([]logproto.Entry, 0, len(entries))
		for i := len(entries) - 1; i >= 0; i-- {
			want = append(want, entries[i])
		}
		require.Equal(t, want, readEntries(t, it))
	})

	t.Run("samples", func(t *testing.T) {
		it, err := s.SampleIterator(context.Background(), nil, from, through.Add(time.Nanosecond), countExtractor())
		require.NoError(t, err)
		defer it.Close()
		var got []int64
		for it.Next() {
			got = append(got, it.At().Timestamp)
		}
		require.NoError(t, it.Err())
		want := make([]int64, 0, len(entries))
		for _, e := range entries {
			want = append(want, e.Timestamp.UnixNano())
		}
		require.Equal(t, want, got)
	})
}

// An iterator reads a chunk's file on its first Next, not when it's created
// under chunkMtx.
func TestStream_DiskChunks_ReadOnNext(t *testing.T) {
	dir := t.TempDir()
	inst, s, entries := diskChunksTestStream(t, dir)
	pipeline := log.NewNoopPipeline().ForStream(labels.FromStrings("app", "a"))

	// Only the first chunk overlaps.
	it, err := s.Iterator(context.Background(), nil, entries[0].Timestamp, entries[1].Timestamp.Add(time.Nanosecond), logproto.FORWARD, pipeline)
	require.NoError(t, err)
	require.NoError(t, os.Remove(s.chunks[0].disk.path))
	require.Empty(t, readEntries(t, it), "a file evicted during the query is skipped")
	require.Equal(t, 1.0, promtestutil.ToFloat64(inst.metrics.chunkFileReadFailures.WithLabelValues(chunkFileMissing)))
}

func TestStream_DiskChunks_UnreadableFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, c *chunkDesc)
		reason string
	}{
		{
			name: "corrupt",
			damage: func(t *testing.T, c *chunkDesc) {
				b, err := os.ReadFile(c.disk.path)
				require.NoError(t, err)
				b[len(b)-5]++
				require.NoError(t, os.WriteFile(c.disk.path, b, 0o644))
			},
			reason: chunkFileCorrupt,
		},
		{
			name:   "mismatch",
			damage: func(_ *testing.T, c *chunkDesc) { c.disk.entries++ },
			reason: chunkFileMismatch,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, s, entries := diskChunksTestStream(t, t.TempDir())
			tc.damage(t, s.chunks[0])
			pipeline := log.NewNoopPipeline().ForStream(labels.FromStrings("app", "a"))

			it, err := s.Iterator(context.Background(), nil, entries[0].Timestamp, entries[4].Timestamp.Add(time.Nanosecond), logproto.FORWARD, pipeline)
			require.NoError(t, err)
			require.Equal(t, entries[2:], readEntries(t, it), "the other chunks are still served")
			require.Equal(t, 1.0, promtestutil.ToFloat64(inst.metrics.chunkFileReadFailures.WithLabelValues(tc.reason)))
		})
	}

	t.Run("other errors fail the query", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads files without permission")
		}
		_, s, entries := diskChunksTestStream(t, t.TempDir())
		require.NoError(t, os.Chmod(s.chunks[0].disk.path, 0))
		pipeline := log.NewNoopPipeline().ForStream(labels.FromStrings("app", "a"))

		it, err := s.Iterator(context.Background(), nil, entries[0].Timestamp, entries[4].Timestamp.Add(time.Nanosecond), logproto.FORWARD, pipeline)
		require.NoError(t, err)
		for it.Next() { //nolint:revive
		}
		require.ErrorIs(t, it.Err(), os.ErrPermission)
		require.NoError(t, it.Close())
	})
}

// Stats and volume count only the chunks that aren't flushed, which on a read
// replica are those in memory.
func TestInstance_StatsAndVolume_SkipDiskChunks(t *testing.T) {
	inst, s, entries := diskChunksTestStream(t, t.TempDir())
	from, through := entries[0].Timestamp, entries[4].Timestamp.Add(time.Second)
	_, inMemorySize := s.chunks[2].sizes()

	stats, err := inst.GetStats(context.Background(), &logproto.IndexStatsRequest{
		From: model.TimeFromUnixNano(from.UnixNano()), Through: model.TimeFromUnixNano(through.UnixNano()), Matchers: `{app="a"}`,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), stats.Chunks)
	require.Equal(t, uint64(1), stats.Streams)

	volume, err := inst.GetVolume(context.Background(), &logproto.VolumeRequest{
		From: model.TimeFromUnixNano(from.UnixNano()), Through: model.TimeFromUnixNano(through.UnixNano()), Matchers: `{app="a"}`, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, volume.Volumes, 1)
	require.Equal(t, uint64(inMemorySize), volume.Volumes[0].Volume)
}
