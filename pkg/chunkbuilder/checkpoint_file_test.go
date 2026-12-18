package chunkbuilder

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"

	"github.com/grafana/loki/pkg/push"
)

func testCheckpointHeader() checkpointHeader {
	return checkpointHeader{
		topic:     testTopic,
		topicID:   [16]byte{1, 2, 3},
		partition: 3,
		run:       "run-1",
		next:      42,
		created:   time.Unix(100, 5).UTC(),
		settings:  checkpointSettings{blockSize: 256 << 10, targetSize: 1 << 20, maxChunkAge: 2 * time.Hour, codec: "snappy", schema: 99},
	}
}

func testCheckpointStreams() []checkpointStream {
	return []checkpointStream{
		{
			tenant:  "tenant-a",
			labels:  `{app="a"}`,
			fp:      12345,
			next:    position{offset: 41, index: 3},
			durable: position{offset: 30, index: 1},
			last:    lastEntry{ts: time.Unix(7, 0).UTC(), line: "last", metadata: push.LabelsAdapter{{Name: "trace_id", Value: "t1"}}},
			chunks: []checkpointChunk{
				{
					period: 1000, format: 4, from: time.Unix(1, 0).UTC(), through: time.Unix(2, 0).UTC(),
					newestRecord: time.Unix(3, 0).UTC(), startRecord: time.Unix(1, 5).UTC(),
					start: position{offset: 30, index: 1}, closed: true, reason: finalizeFull,
					data: []byte("blocks"), head: nil,
				},
				{
					period: 1000, format: 4, from: time.Unix(4, 0).UTC(), through: time.Unix(5, 0).UTC(),
					newestRecord: time.Unix(6, 0).UTC(), startRecord: time.Unix(4, 5).UTC(),
					start: position{offset: 35}, data: []byte("a chunk without its blocks"), head: []byte("head entries"),
					blocks: []checkpointBlock{
						{ref: 129, n: 300, numEntries: 3, minT: 1, maxT: 2, uncompressedSize: 900},
						{n: 5, data: []byte("bytes"), numEntries: 1, minT: -3, maxT: 4, uncompressedSize: 9},
					},
				},
			},
			pending: []pendingRef{{
				start: position{offset: 20, index: 2}, startRecord: time.Unix(0, 9).UTC(),
				meta: index.ChunkMeta{Checksum: 7, MinTime: 1, MaxTime: 2, IngestedAt: 3, KB: 4, Entries: 5},
			}},
		},
		{tenant: "tenant-b", labels: `{app="b"}`, fp: 1, next: position{offset: 40}, durable: position{offset: 40}},
	}
}

// writeStream writes s, then its chunks, then its pending refs.
func (w *checkpointWriter) writeStream(s *checkpointStream) error {
	if err := w.stream(s, len(s.chunks), len(s.pending)); err != nil {
		return err
	}
	for i := range s.chunks {
		if err := w.chunk(&s.chunks[i]); err != nil {
			return err
		}
	}
	for i := range s.pending {
		if err := w.pending(&s.pending[i]); err != nil {
			return err
		}
	}
	return nil
}

// writeTestCheckpoint writes the test checkpoint as seq in dir, and returns
// its path.
func writeTestCheckpoint(t *testing.T, dir string, seq uint64) string {
	t.Helper()
	w, err := createCheckpoint(dir, seq, testCheckpointHeader())
	require.NoError(t, err)
	streams := testCheckpointStreams()
	for i := range streams {
		require.NoError(t, w.writeStream(&streams[i]))
	}
	require.NoError(t, w.retired(11, position{offset: 39, index: 1}))
	require.NoError(t, w.skip(12, position{offset: 43}))
	size, err := w.finish()
	require.NoError(t, err)
	path := filepath.Join(dir, checkpointName(seq))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, info.Size(), size)
	return path
}

func TestCheckpointFile_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := writeTestCheckpoint(t, dir, 1)

	var streams []checkpointStream
	retired, skips := map[uint64]position{}, map[uint64]position{}
	h, err := readCheckpoint(path, checkpointVisitor{
		stream:  func(s checkpointStream) error { streams = append(streams, s); return nil },
		retired: func(key uint64, p position) { retired[key] = p },
		skip:    func(key uint64, p position) { skips[key] = p },
	})
	require.NoError(t, err)
	require.Equal(t, testCheckpointHeader(), h)
	require.Equal(t, testCheckpointStreams(), streams)
	require.Equal(t, map[uint64]position{11: {offset: 39, index: 1}}, retired)
	require.Equal(t, map[uint64]position{12: {offset: 43}}, skips)

	// A visitor without funcs only checks the file.
	_, err = readCheckpoint(path, checkpointVisitor{})
	require.NoError(t, err)
}

// A chunk record written in parts, from where its form, head and blocks are,
// is the record that encodeCheckpointChunk encodes.
func TestCheckpointFile_WritesChunksInParts(t *testing.T) {
	write := func(t *testing.T, chunk func(w *checkpointWriter, c *checkpointChunk) error) []byte {
		dir := t.TempDir()
		w, err := createCheckpoint(dir, 1, testCheckpointHeader())
		require.NoError(t, err)
		for _, s := range testCheckpointStreams() {
			require.NoError(t, w.stream(&s, len(s.chunks), 0))
			for i := range s.chunks {
				require.NoError(t, chunk(w, &s.chunks[i]))
			}
		}
		_, err = w.finish()
		require.NoError(t, err)
		b, err := os.ReadFile(filepath.Join(dir, checkpointName(1)))
		require.NoError(t, err)
		return b
	}
	whole := write(t, func(w *checkpointWriter, c *checkpointChunk) error {
		w.trailer.chunks++
		return w.record(encodeCheckpointChunk(nil, c, checkpointVersion))
	})
	inParts := write(t, (*checkpointWriter).chunk)
	require.Equal(t, whole, inParts)
}

// A start still reads a checkpoint of version 1, whose chunks hold their
// blocks.
func TestCheckpointFile_ReadsVersion1(t *testing.T) {
	dir := t.TempDir()
	w, err := createCheckpointVersion(dir, 1, testCheckpointHeader(), checkpointVersionFirst)
	require.NoError(t, err)
	streams := testCheckpointStreams()
	for i := range streams {
		for j := range streams[i].chunks {
			streams[i].chunks[j].blocks = nil
		}
		require.NoError(t, w.writeStream(&streams[i]))
	}
	_, err = w.finish()
	require.NoError(t, err)

	var got []checkpointStream
	_, err = readCheckpoint(filepath.Join(dir, checkpointName(1)), checkpointVisitor{
		stream: func(s checkpointStream) error { got = append(got, s); return nil },
	})
	require.NoError(t, err)
	require.Equal(t, streams, got)
}

func TestCheckpointFile_Corrupt(t *testing.T) {
	valid, err := os.ReadFile(writeTestCheckpoint(t, t.TempDir(), 1))
	require.NoError(t, err)

	for name, corrupt := range map[string]func([]byte) []byte{
		"empty":            func([]byte) []byte { return nil },
		"wrong magic":      func(b []byte) []byte { b[0]++; return b },
		"unknown version":  func(b []byte) []byte { b[4]++; return b },
		"truncated":        func(b []byte) []byte { return b[:len(b)-1] },
		"no trailer":       func(b []byte) []byte { return b[:len(b)-12] },
		"flipped byte":     func(b []byte) []byte { b[len(b)/2]++; return b },
		"after trailer":    func(b []byte) []byte { return append(b, 0) },
		"huge record size": func(b []byte) []byte { return append(b[:5], 0xff, 0xff, 0xff, 0xff, 0x0f) },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), checkpointName(1))
			require.NoError(t, os.WriteFile(path, corrupt(append([]byte(nil), valid...)), 0o600))
			_, err := readCheckpoint(path, checkpointVisitor{})
			require.ErrorIs(t, err, errCorruptCheckpoint)
		})
	}

	t.Run("a stream without its chunks", func(t *testing.T) {
		dir := t.TempDir()
		w, err := createCheckpoint(dir, 1, testCheckpointHeader())
		require.NoError(t, err)
		s := testCheckpointStreams()[0]
		// The stream record says two chunks; write none of them.
		require.NoError(t, w.record(encodeCheckpointStream(nil, &s, len(s.chunks), len(s.pending))))
		w.trailer.streams++
		_, err = w.finish()
		require.NoError(t, err)
		_, err = readCheckpoint(filepath.Join(dir, checkpointName(1)), checkpointVisitor{})
		require.ErrorIs(t, err, errCorruptCheckpoint)
	})
}

// A checkpoint is visible only once it is finished, and an aborted or
// unfinished one leaves nothing that a start would read.
func TestCheckpointFile_WritesAtomically(t *testing.T) {
	dir := t.TempDir()
	w, err := createCheckpoint(dir, 1, testCheckpointHeader())
	require.NoError(t, err)
	seqs, err := checkpointFiles(dir)
	require.NoError(t, err)
	require.Empty(t, seqs, "an unfinished checkpoint is only a temporary file")
	w.abort()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)

	// A crash leaves a temporary file, which the listing removes.
	_, err = createCheckpoint(dir, 2, testCheckpointHeader())
	require.NoError(t, err)
	seqs, err = checkpointFiles(dir)
	require.NoError(t, err)
	require.Empty(t, seqs)
	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestCheckpointFiles_NewestFirstAndRemoval(t *testing.T) {
	dir := t.TempDir()
	for _, seq := range []uint64{3, 1, 10} {
		writeTestCheckpoint(t, dir, seq)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated"), nil, 0o600))
	seqs, err := checkpointFiles(dir)
	require.NoError(t, err)
	require.Equal(t, []uint64{10, 3, 1}, seqs)

	require.NoError(t, removeCheckpoints(dir, 1, 1))
	seqs, err = checkpointFiles(dir)
	require.NoError(t, err)
	require.Equal(t, []uint64{10, 1}, seqs, "the newest and the one kept besides")
	writeTestCheckpoint(t, dir, 3)

	require.NoError(t, removeCheckpoints(dir, 2, 0))
	seqs, err = checkpointFiles(dir)
	require.NoError(t, err)
	require.Equal(t, []uint64{10, 3}, seqs)
	require.FileExists(t, filepath.Join(dir, "unrelated"))

	require.NoError(t, removeCheckpoints(dir, 0, 0))
	seqs, err = checkpointFiles(dir)
	require.NoError(t, err)
	require.Empty(t, seqs)

	seqs, err = checkpointFiles(filepath.Join(dir, "missing"))
	require.NoError(t, err)
	require.Empty(t, seqs)
}

// The settings of a checkpoint change with anything that shapes chunks, so a
// start never restores chunks that its own settings would have cut elsewhere.
func TestNewCheckpointSettings(t *testing.T) {
	cfg := testConfig(t, 0)
	schemaCfg := testSchemaConfig("2024-01-01:v13")
	base := newCheckpointSettings(cfg, schemaCfg)
	require.Equal(t, base, newCheckpointSettings(cfg, testSchemaConfig("2024-01-01:v13")))

	other := cfg
	other.BlockSize++
	require.NotEqual(t, base, newCheckpointSettings(other, schemaCfg))
	other = cfg
	other.TargetChunkSize++
	require.NotEqual(t, base, newCheckpointSettings(other, schemaCfg))
	other = cfg
	other.MaxChunkAge++
	require.NotEqual(t, base, newCheckpointSettings(other, schemaCfg))
	require.NotEqual(t, base, newCheckpointSettings(cfg, testSchemaConfig("2024-01-01:v13", "2024-06-01:v14")))
}
