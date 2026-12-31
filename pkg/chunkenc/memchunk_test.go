package chunkenc

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/chunkenc/testdata"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/util/filter"
)

var testEncodings = compression.Codecs()

var (
	testBlockSize  = 256 * 1024
	testTargetSize = 1500 * 1024
	testBlockSizes = []int{64 * 1024, 256 * 1024, 512 * 1024}
	countQuery     = `count_over_time({app="myapp"}[5m])`

	allPossibleFormats = []struct {
		headBlockFmt HeadBlockFmt
		chunkFormat  byte
	}{
		{
			headBlockFmt: OrderedHeadBlockFmt,
			chunkFormat:  ChunkFormatV2,
		},
		{
			headBlockFmt: OrderedHeadBlockFmt,
			chunkFormat:  ChunkFormatV3,
		},
		{
			headBlockFmt: UnorderedHeadBlockFmt,
			chunkFormat:  ChunkFormatV3,
		},
		{
			headBlockFmt: UnorderedWithStructuredMetadataHeadBlockFmt,
			chunkFormat:  ChunkFormatV4,
		},
	}
)

const (
	DefaultTestHeadBlockFmt = UnorderedWithStructuredMetadataHeadBlockFmt
	lblPing                 = "ping"
	lblPong                 = "pong"
)

func TestBlocksInclusive(t *testing.T) {
	for _, enc := range testEncodings {
		for _, format := range allPossibleFormats {
			chunkfmt, headfmt := format.chunkFormat, format.headBlockFmt
			chk := NewMemChunk(chunkfmt, enc, headfmt, testBlockSize, testTargetSize)
			dup, err := chk.Append(logprotoEntry(1, "1"))
			require.False(t, dup)
			require.Nil(t, err)
			err = chk.cut()
			require.Nil(t, err)

			blocks := chk.Blocks(time.Unix(0, 1), time.Unix(0, 1))
			require.Equal(t, 1, len(blocks))
			require.Equal(t, 1, blocks[0].Entries())
		}
	}
}

func TestBlock(t *testing.T) {
	for _, enc := range testEncodings {
		for _, format := range allPossibleFormats {
			chunkFormat, headBlockFmt := format.chunkFormat, format.headBlockFmt
			t.Run(fmt.Sprintf("encoding:%v chunkFormat:%v headBlockFmt:%v", enc, chunkFormat, headBlockFmt), func(t *testing.T) {
				t.Parallel()
				chk := newMemChunkWithFormat(chunkFormat, enc, headBlockFmt, testBlockSize, testTargetSize)
				cases := []struct {
					ts    int64
					str   string
					bytes float64
					lbs   []logproto.LabelAdapter
					cut   bool
				}{
					{
						ts:    1,
						str:   "hello, world!",
						bytes: float64(len("hello, world!")),
					},
					{
						ts:    2,
						str:   "hello, world2!",
						bytes: float64(len("hello, world2!")),
						lbs: []logproto.LabelAdapter{
							{Name: "app", Value: "myapp"},
						},
					},
					{
						ts:    3,
						str:   "hello, world3!",
						bytes: float64(len("hello, world3!")),
						lbs: []logproto.LabelAdapter{
							{Name: "a", Value: "a"},
							{Name: "b", Value: "b"},
						},
					},
					{
						ts:    4,
						str:   "hello, world4!",
						bytes: float64(len("hello, world4!")),
					},
					{
						ts:    5,
						str:   "hello, world5!",
						bytes: float64(len("hello, world5!")),
					},
					{
						ts:    6,
						str:   "hello, world6!",
						bytes: float64(len("hello, world6!")),
						cut:   true,
					},
					{
						ts:    7,
						str:   "hello, world7!",
						bytes: float64(len("hello, world7!")),
					},
					{
						ts:    8,
						str:   "hello, worl\nd8!",
						bytes: float64(len("hello, worl\nd8!")),
					},
					{
						ts:    8,
						str:   "hello, world 8, 2!",
						bytes: float64(len("hello, world 8, 2!")),
					},
					{
						ts:    8,
						str:   "hello, world 8, 3!",
						bytes: float64(len("hello, world 8, 3!")),
					},
					{
						ts:    9,
						str:   "",
						bytes: float64(len("")),
					},
					{
						ts:    10,
						str:   "hello, world10!",
						bytes: float64(len("hello, world10!")),
						lbs: []logproto.LabelAdapter{
							{Name: "a", Value: "a2"},
							{Name: "b", Value: "b"},
						},
					},
				}

				for _, c := range cases {
					dup, err := chk.Append(logprotoEntryWithStructuredMetadata(c.ts, c.str, c.lbs))
					require.False(t, dup)
					require.NoError(t, err)
					if c.cut {
						require.NoError(t, chk.cut())
					}
				}

				noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})

				it, err := chk.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), logproto.FORWARD, noopStreamPipeline)
				require.NoError(t, err)

				idx := 0
				for it.Next() {
					e := it.At()
					require.Equal(t, cases[idx].ts, e.Timestamp.UnixNano())
					require.Equal(t, cases[idx].str, e.Line)
					if chunkFormat < ChunkFormatV4 {
						require.Equal(t, labels.EmptyLabels().String(), it.Labels())
						require.Empty(t, e.StructuredMetadata)
					} else {
						if len(cases[idx].lbs) > 0 {
							require.Equal(t, push.LabelsAdapter(cases[idx].lbs), e.StructuredMetadata)
						}

						expectedLabels := logproto.FromLabelAdaptersToLabels(cases[idx].lbs).String()
						require.Equal(t, expectedLabels, it.Labels())
					}
					idx++
				}

				require.NoError(t, it.Err())
				require.NoError(t, it.Close())
				require.Equal(t, len(cases), idx)

				countExtractor, err := getStreamExtractor(countQuery, labels.FromStrings("app", "myapp"))
				require.NoError(t, err)
				sampleIt := chk.SampleIterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), countExtractor)
				idx = 0
				for sampleIt.Next() {
					s := sampleIt.At()
					require.Equal(t, cases[idx].ts, s.Timestamp)
					require.Equal(t, 1., s.Value)
					require.NotEmpty(t, s.Hash)
					idx++
				}

				require.NoError(t, sampleIt.Err())
				require.NoError(t, sampleIt.Close())
				require.Equal(t, len(cases), idx)

				t.Run("bounded-iteration", func(t *testing.T) {
					it, err := chk.Iterator(context.Background(), time.Unix(0, 3), time.Unix(0, 7), logproto.FORWARD, noopStreamPipeline)
					require.NoError(t, err)

					idx := 2
					for it.Next() {
						e := it.At()
						require.Equal(t, cases[idx].ts, e.Timestamp.UnixNano())
						require.Equal(t, cases[idx].str, e.Line)
						idx++
					}
					require.NoError(t, it.Err())
					require.Equal(t, 6, idx)
				})
			})

		}
	}
}

func TestCorruptChunk(t *testing.T) {
	for _, enc := range testEncodings {
		for _, format := range allPossibleFormats {
			chunkfmt, headfmt := format.chunkFormat, format.headBlockFmt

			t.Run(enc.String(), func(t *testing.T) {
				t.Parallel()

				chk := NewMemChunk(chunkfmt, enc, headfmt, testBlockSize, testTargetSize)
				cases := []struct {
					data []byte
				}{
					// Data that should not decode as lines from a chunk in any encoding.
					{data: []byte{0}},
					{data: []byte{1}},
					{data: []byte("asdfasdfasdfqwyteqwtyeq")},
				}

				ctx, start, end := context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64)
				for i, c := range cases {
					chk.blocks = []block{{b: c.data}}
					noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
					it, err := chk.Iterator(ctx, start, end, logproto.FORWARD, noopStreamPipeline)
					require.NoError(t, err, "case %d", i)

					idx := 0
					for it.Next() {
						idx++
					}
					require.Error(t, it.Err(), "case %d", i)
					require.NoError(t, it.Close())
				}
			})
		}
	}
}

func TestReadFormatV1(t *testing.T) {
	t.Parallel()

	c := NewMemChunk(ChunkFormatV3, compression.GZIP, DefaultTestHeadBlockFmt, testBlockSize, testTargetSize)
	fillChunk(c)
	// overrides to v1 for testing that specific version.
	c.format = ChunkFormatV1

	b, err := c.Bytes()
	if err != nil {
		t.Fatal(err)
	}

	r, err := NewByteChunk(b, testBlockSize, testTargetSize)
	if err != nil {
		t.Fatal(err)
	}

	noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
	it, err := r.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), logproto.FORWARD, noopStreamPipeline)
	if err != nil {
		t.Fatal(err)
	}

	i := int64(0)
	for it.Next() {
		require.Equal(t, i, it.At().Timestamp.UnixNano())
		require.Equal(t, testdata.LogString(i), it.At().Line)

		i++
	}
}

// Test all encodings by populating a memchunk, serializing it,
// re-loading with NewByteChunk, serializing it again, and re-loading into via NewByteChunk once more.
// This tests the integrity of transfer between the following:
// 1) memory populated chunks <-> []byte loaded chunks
// 2) []byte loaded chunks <-> []byte loaded chunks
func TestRoundtripV2(t *testing.T) {
	for _, testData := range allPossibleFormats {
		for _, enc := range testEncodings {
			t.Run(testNameWithFormats(enc, testData.chunkFormat, testData.headBlockFmt), func(t *testing.T) {
				t.Parallel()

				c := newMemChunkWithFormat(testData.chunkFormat, enc, testData.headBlockFmt, testBlockSize, testTargetSize)
				populated := fillChunk(c)

				assertLines := func(c *MemChunk) {
					require.Equal(t, enc, c.Encoding())
					noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
					it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), logproto.FORWARD, noopStreamPipeline)
					if err != nil {
						t.Fatal(err)
					}

					i := int64(0)
					var data int64
					for it.Next() {
						require.Equal(t, i, it.At().Timestamp.UnixNano())
						require.Equal(t, testdata.LogString(i), it.At().Line)

						data += int64(len(it.At().Line))
						i++
					}
					require.Equal(t, populated, data)
				}

				assertLines(c)

				// test MemChunk -> NewByteChunk loading
				b, err := c.Bytes()
				if err != nil {
					t.Fatal(err)
				}

				r, err := NewByteChunk(b, testBlockSize, testTargetSize)
				if err != nil {
					t.Fatal(err)
				}
				assertLines(r)

				// test NewByteChunk -> NewByteChunk loading
				rOut, err := r.Bytes()
				require.Nil(t, err)

				loaded, err := NewByteChunk(rOut, testBlockSize, testTargetSize)
				require.Nil(t, err)

				assertLines(loaded)
			})
		}
	}
}

func testNameWithFormats(enc compression.Codec, chunkFormat byte, headBlockFmt HeadBlockFmt) string {
	return fmt.Sprintf("encoding:%v chunkFormat:%v headBlockFmt:%v", enc, chunkFormat, headBlockFmt)
}

func TestRoundtripV3(t *testing.T) {
	for _, enc := range testEncodings {
		for _, format := range allPossibleFormats {
			chunkfmt, headfmt := format.chunkFormat, format.headBlockFmt
			t.Run(fmt.Sprintf("%v-%v", format, enc), func(t *testing.T) {
				t.Parallel()

				c := NewMemChunk(chunkfmt, enc, headfmt, testBlockSize, testTargetSize)
				_ = fillChunk(c)

				b, err := c.Bytes()
				require.Nil(t, err)
				r, err := NewByteChunk(b, testBlockSize, testTargetSize)
				require.Nil(t, err)

				b2, err := r.Bytes()
				require.Nil(t, err)
				require.Equal(t, b, b2)
			})
		}
	}
}

func TestSerialization(t *testing.T) {
	for _, testData := range allPossibleFormats {
		for _, enc := range testEncodings {
			// run tests with and without structured metadata since it is optional
			for _, appendWithStructuredMetadata := range []bool{false, true} {
				testName := testNameWithFormats(enc, testData.chunkFormat, testData.headBlockFmt)
				if appendWithStructuredMetadata {
					testName = fmt.Sprintf("%s - append structured metadata", testName)
				} else {
					testName = fmt.Sprintf("%s - without structured metadata", testName)
				}
				t.Run(testName, func(t *testing.T) {
					t.Parallel()

					chk := NewMemChunk(testData.chunkFormat, enc, testData.headBlockFmt, testBlockSize, testTargetSize)
					chk.format = testData.chunkFormat
					numSamples := 50000
					var entry *logproto.Entry

					for i := 0; i < numSamples; i++ {
						entry = logprotoEntry(int64(i), strconv.Itoa(i))
						if appendWithStructuredMetadata {
							entry.StructuredMetadata = []logproto.LabelAdapter{{Name: "foo", Value: strconv.Itoa(i)}}
						}
						dup, err := chk.Append(entry)
						require.False(t, dup)
						require.NoError(t, err)
					}
					require.NoError(t, chk.Close())

					byt, err := chk.Bytes()
					require.NoError(t, err)

					bc, err := NewByteChunk(byt, testBlockSize, testTargetSize)
					require.NoError(t, err)

					it, err := bc.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.Labels{}))
					require.NoError(t, err)
					for i := 0; i < numSamples; i++ {
						require.True(t, it.Next())

						e := it.At()
						require.Equal(t, int64(i), e.Timestamp.UnixNano())
						require.Equal(t, strconv.Itoa(i), e.Line)
						if appendWithStructuredMetadata && testData.chunkFormat >= ChunkFormatV4 {
							require.Equal(t, labels.FromStrings("foo", strconv.Itoa(i)).String(), it.Labels())
							require.Equal(t, labels.FromStrings("foo", strconv.Itoa(i)), logproto.FromLabelAdaptersToLabels(e.StructuredMetadata))
						} else {
							require.Equal(t, labels.EmptyLabels().String(), it.Labels())
							require.Empty(t, logproto.FromLabelAdaptersToLabels(e.StructuredMetadata))
						}
					}
					require.NoError(t, it.Err())

					countExtractor := func() log.StreamSampleExtractor {
						ex, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
						if err != nil {
							panic(err)
						}
						return ex.ForStream(labels.Labels{})
					}()
					sampleIt := bc.SampleIterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), countExtractor)
					for i := 0; i < numSamples; i++ {
						require.True(t, sampleIt.Next(), i)

						s := sampleIt.At()
						require.Equal(t, int64(i), s.Timestamp)
						require.Equal(t, 1., s.Value)
						if appendWithStructuredMetadata && testData.chunkFormat >= ChunkFormatV4 {
							require.Equal(t, labels.FromStrings("foo", strconv.Itoa(i)).String(), sampleIt.Labels())
						} else {
							require.Equal(t, labels.EmptyLabels().String(), sampleIt.Labels())
						}
					}
					require.NoError(t, sampleIt.Err())

					byt2, err := chk.Bytes()
					require.NoError(t, err)

					require.True(t, bytes.Equal(byt, byt2))
				})
			}
		}
	}
}

func TestChunkFilling(t *testing.T) {
	for _, testData := range allPossibleFormats {
		for _, enc := range testEncodings {
			t.Run(testNameWithFormats(enc, testData.chunkFormat, testData.headBlockFmt), func(t *testing.T) {
				t.Parallel()

				chk := newMemChunkWithFormat(testData.chunkFormat, enc, testData.headBlockFmt, testBlockSize, 0)
				chk.blockSize = 1024

				// We should be able to append only 10KB of logs.
				maxBytes := chk.blockSize * blocksPerChunk
				lineSize := 512
				lines := maxBytes / lineSize

				logLine := string(make([]byte, lineSize))
				entry := &logproto.Entry{
					Timestamp: time.Unix(0, 0),
					Line:      logLine,
				}

				i := int64(0)
				for ; chk.SpaceFor(entry) && i < 30; i++ {
					entry.Timestamp = time.Unix(0, i)
					dup, err := chk.Append(entry)
					require.False(t, dup)
					require.NoError(t, err)
				}

				require.Equal(t, int64(lines), i)

				noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
				it, err := chk.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, 100), logproto.FORWARD, noopStreamPipeline)
				require.NoError(t, err)
				i = 0
				for it.Next() {
					entry := it.At()
					require.Equal(t, i, entry.Timestamp.UnixNano())
					i++
				}

				require.Equal(t, int64(lines), i)
			})
		}
	}
}

func TestGZIPChunkTargetSize(t *testing.T) {
	t.Parallel()

	chk := NewMemChunk(ChunkFormatV3, compression.GZIP, DefaultTestHeadBlockFmt, testBlockSize, testTargetSize)

	lineSize := 512
	entry := &logproto.Entry{
		Timestamp: time.Unix(0, 0),
		Line:      "",
	}

	// Use a random number to generate random log data, otherwise the gzip compression is way too good
	// and the following loop has to run waaayyyyy to many times
	// Using the same seed should guarantee the same random numbers and same test data.
	r := rand.New(rand.NewSource(99))

	i := int64(0)

	for ; chk.SpaceFor(entry) && i < 5000; i++ {
		logLine := make([]byte, lineSize)
		for j := range logLine {
			logLine[j] = byte(r.Int())
		}
		entry = &logproto.Entry{
			Timestamp: time.Unix(0, 0),
			Line:      string(logLine),
		}
		entry.Timestamp = time.Unix(0, i)
		dup, err := chk.Append(entry)
		require.False(t, dup)
		require.NoError(t, err)
	}

	// 5000 is a limit ot make sure the test doesn't run away, we shouldn't need this many log lines to make 1MB chunk
	require.NotEqual(t, 5000, i)

	require.NoError(t, chk.Close())

	require.Equal(t, 0, chk.head.UncompressedSize())

	// Even though the seed is static above and results should be deterministic,
	// we will allow +/- 10% variance
	minSize := int(float64(testTargetSize) * 0.9)
	maxSize := int(float64(testTargetSize) * 1.1)
	require.Greater(t, chk.CompressedSize(), minSize)
	require.Less(t, chk.CompressedSize(), maxSize)

	// Also verify our utilization is close to 1.0
	ut := chk.Utilization()
	require.Greater(t, ut, 0.99)
	require.Less(t, ut, 1.01)
}

func TestMemChunk_AppendOutOfOrder(t *testing.T) {
	t.Parallel()

	type tester func(t *testing.T, chk *MemChunk)

	tests := map[string]tester{
		"append out of order in the same block": func(t *testing.T, chk *MemChunk) {
			dup, err := chk.Append(logprotoEntry(5, "test"))
			assert.False(t, dup)
			assert.NoError(t, err)
			dup, err = chk.Append(logprotoEntry(6, "test"))
			assert.False(t, dup)
			assert.NoError(t, err)

			if chk.headFmt == OrderedHeadBlockFmt {
				dup, err = chk.Append(logprotoEntry(1, "test"))
				assert.EqualError(t, err, ErrOutOfOrder.Error())
				assert.False(t, dup)
			} else {
				dup, err = chk.Append(logprotoEntry(1, "test"))
				assert.False(t, dup)
				assert.NoError(t, err)
			}
		},
		"append out of order in a new block right after cutting the previous one": func(t *testing.T, chk *MemChunk) {
			dup, err := chk.Append(logprotoEntry(5, "test"))
			assert.False(t, dup)
			assert.NoError(t, err)
			dup, err = chk.Append(logprotoEntry(6, "test"))
			assert.False(t, dup)
			assert.NoError(t, err)
			assert.NoError(t, chk.cut())

			if chk.headFmt == OrderedHeadBlockFmt {
				dup, err = chk.Append(logprotoEntry(1, "test"))
				assert.False(t, dup)
				assert.EqualError(t, err, ErrOutOfOrder.Error())
			} else {
				dup, err = chk.Append(logprotoEntry(1, "test"))
				assert.False(t, dup)
				assert.NoError(t, err)
			}
		},
		"append out of order in a new block after multiple cuts": func(t *testing.T, chk *MemChunk) {
			dup, err := chk.Append(logprotoEntry(5, "test"))
			assert.False(t, dup)
			assert.NoError(t, err)
			assert.NoError(t, chk.cut())

			dup, err = chk.Append(logprotoEntry(6, "test"))
			assert.False(t, dup)
			assert.NoError(t, err)
			assert.NoError(t, chk.cut())

			if chk.headFmt == OrderedHeadBlockFmt {
				dup, err = chk.Append(logprotoEntry(1, "test"))
				assert.False(t, dup)
				assert.EqualError(t, err, ErrOutOfOrder.Error())
			} else {
				dup, err = chk.Append(logprotoEntry(1, "test"))
				assert.False(t, dup)
				assert.NoError(t, err)
			}
		},
	}

	for _, f := range HeadBlockFmts {
		for testName, tester := range tests {
			t.Run(testName, func(t *testing.T) {
				t.Parallel()

				tester(t, NewMemChunk(ChunkFormatV3, compression.GZIP, f, testBlockSize, testTargetSize))
			})
		}
	}
}

func BenchmarkEncodingsAndChunkSize(b *testing.B) {
	type res struct {
		name           string
		count          uint64
		size           uint64
		compressedSize uint64
		ratio          float64
	}
	var result []res

	resBuffer := make([]byte, 0, 50*1024*1024)
	for _, enc := range testEncodings {
		for _, bs := range testBlockSizes {
			for fi, f := range allPossibleFormats {
				name := fmt.Sprintf("%s_block_size_%s_format_%d", enc.String(), humanize.Bytes(uint64(bs)), fi)
				b.Run(name, func(b *testing.B) {
					var insertedTotal, compressedTotal, count uint64
					for range b.N {
						c := newMemChunkWithFormat(f.chunkFormat, enc, f.headBlockFmt, bs, testTargetSize)
						inserted := fillChunk(c)
						insertedTotal += uint64(inserted)
						cb, err := c.BytesWith(resBuffer)
						if err != nil {
							b.Fatal(err)
						}
						compressedTotal += uint64(len(cb))
						count++
					}

					averageRatio := float64(insertedTotal) / float64(compressedTotal)
					result = append(result, res{
						name:           name,
						count:          count,
						size:           insertedTotal,
						compressedSize: compressedTotal,
						ratio:          averageRatio,
					})
					b.ReportMetric(averageRatio, "compression_ratio")
					b.ReportMetric(float64(insertedTotal)/float64(count*1024), "avg_size_kb")
					b.ReportMetric(float64(compressedTotal)/float64(count*1024), "avg_compressed_size_kb")
				})
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ratio > result[j].ratio
	})
	fmt.Printf("%s\t%s\t%s\t%s\t%s\n", "name", "count", "uncompressed", "compressed", "ratio")
	for _, r := range result {
		fmt.Printf("%s\t(count %d)\n%s\t%s\t%f\n", r.name, r.count, humanize.Bytes(r.size/r.count), humanize.Bytes(r.compressedSize/r.count), r.ratio)
	}
}

func TestChunkStats(t *testing.T) {
	c := NewMemChunk(ChunkFormatV4, compression.Snappy, DefaultTestHeadBlockFmt, testBlockSize, 0)
	first := time.Now()
	entry := &logproto.Entry{
		Timestamp: first,
		Line:      `ts=2020-03-16T13:58:33.459Z caller=dedupe.go:112 component=remote level=debug remote_name=3ea44a url=https:/blan.goo.net/api/prom/push msg=QueueManager.updateShardsLoop lowerBound=45.5 desiredShards=56.724401194003136 upperBound=84.5`,
	}
	inserted := 0
	// fill the chunk with known data size.
	for c.SpaceFor(entry) {

		if _, err := c.Append(entry); err != nil {
			t.Fatal(err)
		}
		inserted++
		entry.Timestamp = entry.Timestamp.Add(time.Nanosecond)
	}
	// For each entry: timestamp <varint>, line size <varint>, line <bytes>, num of labels in structured metadata <varint>
	expectedSize := inserted * (len(entry.Line) + 3*binary.MaxVarintLen64)
	statsCtx, ctx := stats.NewContext(context.Background())

	noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
	it, err := c.Iterator(ctx, first.Add(-time.Hour), entry.Timestamp.Add(time.Hour), logproto.BACKWARD, noopStreamPipeline)
	if err != nil {
		t.Fatal(err)
	}
	//nolint:revive
	for it.Next() {
	}
	if err := it.Close(); err != nil {
		t.Fatal(err)
	}
	// test on a chunk filling up
	s := statsCtx.Result(time.Since(first), 0, 0)
	require.Equal(t, int64(expectedSize), s.Summary.TotalBytesProcessed)
	require.Equal(t, int64(inserted), s.Summary.TotalLinesProcessed)

	require.Equal(t, int64(expectedSize), s.TotalDecompressedBytes())
	require.Equal(t, int64(inserted), s.TotalDecompressedLines())

	b, err := c.Bytes()
	if err != nil {
		t.Fatal(err)
	}

	// test on a new chunk.
	cb, err := NewByteChunk(b, testBlockSize, testTargetSize)
	if err != nil {
		t.Fatal(err)
	}
	statsCtx, ctx = stats.NewContext(context.Background())
	it, err = cb.Iterator(ctx, first.Add(-time.Hour), entry.Timestamp.Add(time.Hour), logproto.BACKWARD, noopStreamPipeline)
	if err != nil {
		t.Fatal(err)
	}
	//nolint:revive
	for it.Next() {
	}
	if err := it.Close(); err != nil {
		t.Fatal(err)
	}
	s = statsCtx.Result(time.Since(first), 0, 0)
	require.Equal(t, int64(expectedSize), s.Summary.TotalBytesProcessed)
	require.Equal(t, int64(inserted), s.Summary.TotalLinesProcessed)

	require.Equal(t, int64(expectedSize), s.TotalDecompressedBytes())
	require.Equal(t, int64(inserted), s.TotalDecompressedLines())
}

// TestPostFilterLinesCountsMatchingLinesOnly ensures that post_filter_lines counts
// only the lines a query keeps: for log and metric queries, in the head block and in
// cut blocks, across every head block format. Counting every line read reports lines
// scanned, which makes every filter look like it matched everything.
func TestPostFilterLinesCountsMatchingLinesOnly(t *testing.T) {
	const (
		matching = 3
		total    = 10
	)

	var (
		streamLabels = labels.FromStrings("app", "foo")
		logQuery     = `{app="foo"} |= "keep"`
		metricQuery  = `count_over_time({app="foo"} |= "keep" [5m])`
	)

	line := func(i int) string {
		if i < matching {
			return "keep me"
		}
		return "drop me"
	}

	// Returns post_filter_lines alongside total_lines, so a subtest can pin the ratio
	// between lines read and lines kept. The bug made the two equal, which reads as a
	// filter that matched everything.
	countLines := func(t *testing.T, drain func(ctx context.Context)) (postFilter, total int64) {
		t.Helper()
		statsCtx, ctx := stats.NewContext(context.Background())
		drain(ctx)
		res := statsCtx.Result(0, 0, 0)
		return res.Summary.TotalPostFilterLines, res.Summary.TotalLinesProcessed
	}

	for _, format := range allPossibleFormats {
		for _, cutBlock := range []bool{false, true} {
			name := fmt.Sprintf("%s/chunk=v%d/cut=%v", format.headBlockFmt, format.chunkFormat, cutBlock)
			t.Run(name, func(t *testing.T) {
				chk := newMemChunkWithFormat(format.chunkFormat, compression.None, format.headBlockFmt, testBlockSize, testTargetSize)
				for i := 0; i < total; i++ {
					dup, err := chk.Append(&logproto.Entry{Timestamp: time.Unix(0, int64(i)), Line: line(i)})
					require.False(t, dup)
					require.NoError(t, err)
				}
				// Cutting moves the entries out of the head block, so the block
				// iterators are exercised instead.
				if cutBlock {
					require.NoError(t, chk.cut())
				}

				logExpr, err := syntax.ParseLogSelector(logQuery, true)
				require.NoError(t, err)
				pipeline, err := logExpr.Pipeline()
				require.NoError(t, err)

				logLines, logTotal := countLines(t, func(ctx context.Context) {
					it, err := chk.Iterator(ctx, time.Unix(0, 0), time.Unix(0, total), logproto.FORWARD, pipeline.ForStream(streamLabels))
					require.NoError(t, err)
					for it.Next() { //nolint:revive
					}
					require.NoError(t, it.Err())
					require.NoError(t, it.Close())
				})

				extractor, err := getStreamExtractor(metricQuery, streamLabels)
				require.NoError(t, err)

				sampleLines, sampleTotal := countLines(t, func(ctx context.Context) {
					it := chk.SampleIterator(ctx, time.Unix(0, 0), time.Unix(0, total), extractor)
					for it.Next() { //nolint:revive
					}
					require.NoError(t, it.Err())
					require.NoError(t, it.Close())
				})

				assert.Equal(t, int64(matching), logLines, "log query post_filter_lines")
				assert.Equal(t, int64(matching), sampleLines, "metric query post_filter_lines")
				assert.Equal(t, int64(total), logTotal, "log query total_lines")
				assert.Equal(t, int64(total), sampleTotal, "metric query total_lines")
			})
		}
	}
}

// TestPostFilterLinesCountsLinesThatProducedSamples asserts on which rejections stop a line
// from counting.
func TestPostFilterLinesCountsLinesThatProducedSamples(t *testing.T) {
	lines := []string{
		`{"latency":"1"}`,
		`{"latency":"2"}`,
		`{"other":"3"}`, // parses, but carries no latency label
		`not json`,      // fails to parse, so the pipeline sets __error__
	}

	for _, tc := range []struct {
		query string
		want  int64
	}{
		// Every line reaches the extractor, including the one that failed to parse.
		// A parse error is not a rejection: the pipeline sets __error__ and keeps
		// the line, so it counts.
		{query: `count_over_time({app="foo"} | json [5m])`, want: 4},

		// Only the two lines carrying latency yield a sample. A missing unwrap label
		// is a rejection, so those lines do not count even though no filter excluded them.
		{query: `sum_over_time({app="foo"} | json | unwrap latency [5m])`, want: 2},
	} {
		for _, cutBlock := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cut=%v", tc.query, cutBlock), func(t *testing.T) {
				chk := newMemChunkWithFormat(ChunkFormatV4, compression.None, UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, testTargetSize)
				for i, l := range lines {
					dup, err := chk.Append(&logproto.Entry{Timestamp: time.Unix(0, int64(i)), Line: l})
					require.False(t, dup)
					require.NoError(t, err)
				}
				if cutBlock {
					require.NoError(t, chk.cut())
				}

				extractor, err := getStreamExtractor(tc.query, labels.FromStrings("app", "foo"))
				require.NoError(t, err)

				statsCtx, ctx := stats.NewContext(context.Background())
				it := chk.SampleIterator(ctx, time.Unix(0, 0), time.Unix(0, int64(len(lines))), extractor)
				samples := 0
				for it.Next() {
					samples++
				}
				require.NoError(t, it.Err())
				require.NoError(t, it.Close())

				require.Equal(t, int(tc.want), samples, "samples")
				require.Equal(t, tc.want, statsCtx.Result(0, 0, 0).Summary.TotalPostFilterLines, "post_filter_lines")
			})
		}
	}
}

func TestIteratorClose(t *testing.T) {
	for _, f := range allPossibleFormats {
		for _, enc := range testEncodings {
			t.Run(enc.String(), func(t *testing.T) {
				for _, test := range []func(iter iter.EntryIterator, t *testing.T){
					func(iter iter.EntryIterator, t *testing.T) {
						// close without iterating
						if err := iter.Close(); err != nil {
							t.Fatal(err)
						}
					},
					func(iter iter.EntryIterator, t *testing.T) {
						// close after iterating
						for iter.Next() {
							_ = iter.At()
						}
						if err := iter.Close(); err != nil {
							t.Fatal(err)
						}
					},
					func(iter iter.EntryIterator, t *testing.T) {
						// close after a single iteration
						iter.Next()
						_ = iter.At()
						if err := iter.Close(); err != nil {
							t.Fatal(err)
						}
					},
				} {
					c := newMemChunkWithFormat(f.chunkFormat, enc, f.headBlockFmt, testBlockSize, testTargetSize)
					inserted := fillChunk(c)
					noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
					iter, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, inserted), logproto.BACKWARD, noopStreamPipeline)
					if err != nil {
						t.Fatal(err)
					}
					test(iter, t)
				}
			})
		}
	}
}

func BenchmarkWrite(b *testing.B) {
	entry := &logproto.Entry{
		Timestamp: time.Unix(0, 0),
		Line:      testdata.LogString(0),
	}
	i := int64(0)

	for _, f := range HeadBlockFmts {
		for _, enc := range testEncodings {
			for _, withStructuredMetadata := range []bool{false, true} {
				name := fmt.Sprintf("%v-%v", f, enc)
				if withStructuredMetadata {
					name += "-withStructuredMetadata"
				}
				b.Run(name, func(b *testing.B) {
					uncompressedBytes, compressedBytes := 0, 0
					for n := 0; n < b.N; n++ {
						c := NewMemChunk(ChunkFormatV3, enc, f, testBlockSize, testTargetSize)
						// adds until full so we trigger cut which serialize using gzip
						for c.SpaceFor(entry) {
							_, _ = c.Append(entry)
							entry.Timestamp = time.Unix(0, i)
							entry.Line = testdata.LogString(i)
							if withStructuredMetadata {
								entry.StructuredMetadata = []logproto.LabelAdapter{
									{Name: "foo", Value: fmt.Sprint(i)},
								}
							}
							i++
						}
						uncompressedBytes += c.UncompressedSize()
						compressedBytes += c.CompressedSize()
					}
					b.SetBytes(int64(uncompressedBytes) / int64(b.N))
					b.ReportMetric(float64(compressedBytes)/float64(uncompressedBytes)*100, "%compressed")
				})
			}
		}
	}
}

type nomatchPipeline struct{}

func (nomatchPipeline) BaseLabels() log.LabelsResult { return log.EmptyLabelsResult }
func (nomatchPipeline) Process(_ int64, line log.UnsafeBytes, _ log.UnsafeLabels) (log.UnsafeBytes, log.LabelsResult, bool) {
	return line, nil, false
}

func (nomatchPipeline) ProcessString(_ int64, line string, _ log.UnsafeLabels) (string, log.LabelsResult, bool) {
	return line, nil, false
}

func (nomatchPipeline) LineFilter() func(line []byte) bool { return nil }

func (nomatchPipeline) ReferencedStructuredMetadata() bool {
	return false
}

func BenchmarkRead(b *testing.B) {
	for _, bs := range testBlockSizes {
		for _, enc := range testEncodings {
			name := fmt.Sprintf("%s_%s", enc.String(), humanize.Bytes(uint64(bs)))
			b.Run(name, func(b *testing.B) {
				chunks, size := generateData(enc, 5, bs, testTargetSize)
				_, ctx := stats.NewContext(context.Background())
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					for _, c := range chunks {
						// use forward iterator for benchmark -- backward iterator does extra allocations by keeping entries in memory
						iterator, err := c.Iterator(ctx, time.Unix(0, 0), time.Now(), logproto.FORWARD, nomatchPipeline{})
						if err != nil {
							panic(err)
						}
						for iterator.Next() {
							_ = iterator.At()
						}
						if err := iterator.Close(); err != nil {
							b.Fatal(err)
						}
					}
				}
				b.SetBytes(int64(size))
			})
		}
	}

	countExtractor, err := getStreamExtractor(countQuery, labels.FromStrings("app", "foo"))
	require.NoError(b, err)
	for _, bs := range testBlockSizes {
		for _, enc := range testEncodings {
			name := fmt.Sprintf("sample_%s_%s", enc.String(), humanize.Bytes(uint64(bs)))
			b.Run(name, func(b *testing.B) {
				chunks, size := generateData(enc, 5, bs, testTargetSize)
				_, ctx := stats.NewContext(context.Background())
				b.ResetTimer()
				bytesRead := uint64(0)
				for n := 0; n < b.N; n++ {
					for _, c := range chunks {
						iterator := c.SampleIterator(ctx, time.Unix(0, 0), time.Now(), countExtractor)
						for iterator.Next() {
							_ = iterator.At()
						}
						if err := iterator.Close(); err != nil {
							b.Fatal(err)
						}
					}
					bytesRead += size
				}
				b.SetBytes(int64(bytesRead) / int64(b.N))
			})
		}
	}
}

type noopTestPipeline struct{}

func (noopTestPipeline) BaseLabels() log.LabelsResult { return log.EmptyLabelsResult }
func (noopTestPipeline) Process(_ int64, line log.UnsafeBytes, _ log.UnsafeLabels) (log.UnsafeBytes, log.LabelsResult, bool) {
	return line, nil, false
}

func (noopTestPipeline) ProcessString(_ int64, line string, _ log.UnsafeLabels) (string, log.LabelsResult, bool) {
	return line, nil, false
}

func (noopTestPipeline) LineFilter() func(line []byte) bool { return nil }

func (noopTestPipeline) ReferencedStructuredMetadata() bool {
	return false
}

func BenchmarkBackwardIterator(b *testing.B) {
	for _, bs := range testBlockSizes {
		b.Run(humanize.Bytes(uint64(bs)), func(b *testing.B) {
			b.ReportAllocs()
			c := NewMemChunk(ChunkFormatV4, compression.Snappy, DefaultTestHeadBlockFmt, bs, testTargetSize)
			_ = fillChunk(c)
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				noop := noopTestPipeline{}
				iterator, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Now(), logproto.BACKWARD, noop)
				if err != nil {
					panic(err)
				}
				for iterator.Next() {
					_ = iterator.At()
				}
				if err := iterator.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestGenerateDataSize(t *testing.T) {
	for _, enc := range testEncodings {
		t.Run(enc.String(), func(t *testing.T) {
			chunks, size := generateData(enc, 50, testBlockSize, testTargetSize)

			bytesRead := uint64(0)
			for _, c := range chunks {
				noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
				// use forward iterator for benchmark -- backward iterator does extra allocations by keeping entries in memory
				iterator, err := c.Iterator(context.TODO(), time.Unix(0, 0), time.Now(), logproto.FORWARD, noopStreamPipeline)
				if err != nil {
					panic(err)
				}
				for iterator.Next() {
					e := iterator.At()
					bytesRead += uint64(len(e.Line))
				}
				if err := iterator.Close(); err != nil {
					t.Fatal(err)
				}
			}

			require.Equal(t, size, bytesRead)
		})
	}
}

func BenchmarkHeadBlockIterator(b *testing.B) {
	for _, j := range []int{100000, 50000, 15000, 10000} {
		for _, withStructuredMetadata := range []bool{false, true} {
			b.Run(fmt.Sprintf("size=%d structuredMetadata=%v", j, withStructuredMetadata), func(b *testing.B) {
				h := headBlock{}

				var structuredMetadata labels.Labels
				if withStructuredMetadata {
					structuredMetadata = labels.FromStrings("foo", "foo")
				}

				for i := 0; i < j; i++ {
					if _, err := h.Append(int64(i), "this is the append string", structuredMetadata); err != nil {
						b.Fatal(err)
					}
				}

				b.ResetTimer()

				for n := 0; n < b.N; n++ {
					noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
					iter := h.Iterator(context.Background(), logproto.BACKWARD, 0, math.MaxInt64, noopStreamPipeline)

					for iter.Next() {
						_ = iter.At()
					}
					iter.Close()
				}
			})
		}
	}
}

func BenchmarkHeadBlockSampleIterator(b *testing.B) {
	for _, j := range []int{20000, 10000, 8000, 5000} {
		for _, withStructuredMetadata := range []bool{false, true} {
			b.Run(fmt.Sprintf("size=%d structuredMetadata=%v", j, withStructuredMetadata), func(b *testing.B) {
				h := headBlock{}

				var structuredMetadata labels.Labels
				if withStructuredMetadata {
					structuredMetadata = labels.FromStrings("foo", "foo")
				}

				for i := 0; i < j; i++ {
					if _, err := h.Append(int64(i), "this is the append string", structuredMetadata); err != nil {
						b.Fatal(err)
					}
				}

				b.ResetTimer()

				countExtractor, err := getStreamExtractor(countQuery, labels.FromStrings("app", "foo"))
				require.NoError(b, err)

				for n := 0; n < b.N; n++ {
					iter := h.SampleIterator(context.Background(), 0, math.MaxInt64, countExtractor)

					for iter.Next() {
						_ = iter.At()
					}
					iter.Close()
				}
			})
		}
	}
}

// getStreamExtractor returns the StreamSampleExtractor a query extracts samples with.
func getStreamExtractor(query string, lbls labels.Labels) (log.StreamSampleExtractor, error) {
	expr, err := syntax.ParseSampleExpr(query)
	if err != nil {
		return nil, err
	}

	extractor, err := expr.Extractor()
	if err != nil {
		return nil, err
	}

	return extractor.ForStream(lbls), nil
}

func TestMemChunk_IteratorBounds(t *testing.T) {
	createChunk := func() *MemChunk {
		t.Helper()
		c := NewMemChunk(ChunkFormatV3, compression.None, DefaultTestHeadBlockFmt, 1e6, 1e6)

		if _, err := c.Append(&logproto.Entry{
			Timestamp: time.Unix(0, 1),
			Line:      "1",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Append(&logproto.Entry{
			Timestamp: time.Unix(0, 2),
			Line:      "2",
		}); err != nil {
			t.Fatal(err)
		}
		return c
	}

	for _, tt := range []struct {
		mint, maxt time.Time
		direction  logproto.Direction
		expect     []bool // array of expected values for next call in sequence
	}{
		{time.Unix(0, 0), time.Unix(0, 1), logproto.FORWARD, []bool{false}},
		{time.Unix(0, 1), time.Unix(0, 2), logproto.FORWARD, []bool{true, false}},
		{time.Unix(0, 1), time.Unix(0, 3), logproto.FORWARD, []bool{true, true, false}},
		{time.Unix(0, 2), time.Unix(0, 3), logproto.FORWARD, []bool{true, false}},

		{time.Unix(0, 0), time.Unix(0, 1), logproto.BACKWARD, []bool{false}},
		{time.Unix(0, 1), time.Unix(0, 2), logproto.BACKWARD, []bool{true, false}},
		{time.Unix(0, 1), time.Unix(0, 3), logproto.BACKWARD, []bool{true, true, false}},
		{time.Unix(0, 2), time.Unix(0, 3), logproto.BACKWARD, []bool{true, false}},
	} {
		t.Run(
			fmt.Sprintf("mint:%d,maxt:%d,direction:%s", tt.mint.UnixNano(), tt.maxt.UnixNano(), tt.direction),
			func(t *testing.T) {
				c := createChunk()

				noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
				// testing headchunk
				it, err := c.Iterator(context.Background(), tt.mint, tt.maxt, tt.direction, noopStreamPipeline)
				require.NoError(t, err)
				for idx, expected := range tt.expect {
					require.Equal(t, expected, it.Next(), "idx: %s", idx)
				}
				require.NoError(t, it.Close())

				// testing chunk blocks
				require.NoError(t, c.cut())
				it, err = c.Iterator(context.Background(), tt.mint, tt.maxt, tt.direction, noopStreamPipeline)
				require.NoError(t, err)
				for i := range tt.expect {
					require.Equal(t, tt.expect[i], it.Next())
				}
				require.NoError(t, it.Close())
			})
	}
}

func TestMemchunkLongLine(t *testing.T) {
	for _, enc := range testEncodings {
		t.Run(enc.String(), func(t *testing.T) {
			t.Parallel()

			c := NewMemChunk(ChunkFormatV3, enc, DefaultTestHeadBlockFmt, testBlockSize, testTargetSize)
			for i := 1; i <= 10; i++ {
				dup, err := c.Append(&logproto.Entry{Timestamp: time.Unix(0, int64(i)), Line: strings.Repeat("e", 200000)})
				require.False(t, dup)
				require.NoError(t, err)
			}
			noopStreamPipeline := log.NewNoopPipeline().ForStream(labels.Labels{})
			it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, 100), logproto.FORWARD, noopStreamPipeline)
			require.NoError(t, err)
			for i := 1; i <= 10; i++ {
				require.True(t, it.Next())
			}
			require.False(t, it.Next())
		})
	}
}

// Ensure passing a reusable []byte doesn't affect output
func TestBytesWith(t *testing.T) {
	t.Parallel()

	exp, err := NewMemChunk(ChunkFormatV3, compression.None, DefaultTestHeadBlockFmt, testBlockSize, testTargetSize).BytesWith(nil)
	require.Nil(t, err)
	out, err := NewMemChunk(ChunkFormatV3, compression.None, DefaultTestHeadBlockFmt, testBlockSize, testTargetSize).BytesWith([]byte{1, 2, 3})
	require.Nil(t, err)

	require.Equal(t, exp, out)
}

func TestCheckpointEncoding(t *testing.T) {
	t.Parallel()

	blockSize, targetSize := 256*1024, 1500*1024
	for _, f := range allPossibleFormats {
		t.Run(testNameWithFormats(compression.Snappy, f.chunkFormat, f.headBlockFmt), func(t *testing.T) {
			c := newMemChunkWithFormat(f.chunkFormat, compression.Snappy, f.headBlockFmt, blockSize, targetSize)

			// add a few entries
			for i := 0; i < 5; i++ {
				entry := &logproto.Entry{
					Timestamp: time.Unix(int64(i), 0),
					Line:      fmt.Sprintf("hi there - %d", i),
					StructuredMetadata: push.LabelsAdapter{{
						Name:  fmt.Sprintf("name%d", i),
						Value: fmt.Sprintf("val%d", i),
					}},
				}
				require.Equal(t, true, c.SpaceFor(entry))
				dup, err := c.Append(entry)
				require.False(t, dup)
				require.Nil(t, err)
			}

			// cut it
			require.Nil(t, c.cut())

			// ensure we have cut a block and head block is empty
			require.Equal(t, 1, len(c.blocks))
			require.True(t, c.head.IsEmpty())

			// check entries with empty head
			var chk, head bytes.Buffer
			var err error
			var cpy *MemChunk
			err = c.SerializeForCheckpointTo(&chk, &head)
			require.Nil(t, err)

			cpy, err = MemchunkFromCheckpoint(chk.Bytes(), head.Bytes(), f.headBlockFmt, blockSize, targetSize)
			require.Nil(t, err)

			if f.chunkFormat <= ChunkFormatV2 {
				for i := range c.blocks {
					c.blocks[i].uncompressedSize = 0
				}
			}

			require.Equal(t, c, cpy)

			// add a few more to head
			for i := 5; i < 10; i++ {
				entry := &logproto.Entry{
					Timestamp: time.Unix(int64(i), 0),
					Line:      fmt.Sprintf("hi there - %d", i),
				}
				require.Equal(t, true, c.SpaceFor(entry))
				dup, err := c.Append(entry)
				require.False(t, dup)
				require.Nil(t, err)
			}

			// ensure new blocks are not cut
			require.Equal(t, 1, len(c.blocks))

			chk.Reset()
			head.Reset()
			err = c.SerializeForCheckpointTo(&chk, &head)
			require.Nil(t, err)

			cpy, err = MemchunkFromCheckpoint(chk.Bytes(), head.Bytes(), f.headBlockFmt, blockSize, targetSize)
			require.Nil(t, err)

			if f.chunkFormat <= ChunkFormatV2 {
				for i := range c.blocks {
					c.blocks[i].uncompressedSize = 0
				}
			}

			require.Equal(t, c, cpy)
		})
	}
}

func TestNewByteChunkRejectsUnknownEncoding(t *testing.T) {
	tests := []struct {
		name    string
		badByte byte
	}{
		{
			name:    "retired codec",
			badByte: byte(compression.Dumb),
		},
		{
			name:    "first new unused",
			badByte: byte(compression.Zstd) + 1,
		},
		{
			name:    "garbage byte",
			badByte: 0xFF,
		},
	}
	for _, f := range allPossibleFormats {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s - %v - v%d/0x%02x", tt.name, f.headBlockFmt, f.chunkFormat, tt.badByte), func(t *testing.T) {
				c := newMemChunkWithFormat(f.chunkFormat, compression.Snappy, f.headBlockFmt, testBlockSize, testTargetSize)

				dup, err := c.Append(&logproto.Entry{Timestamp: time.Unix(1, 0), Line: "testing the test"})
				require.False(t, dup)
				require.NoError(t, err)
				require.NoError(t, c.cut())

				t.Run("store", func(t *testing.T) {
					b, err := c.Bytes()
					require.NoError(t, err)
					b[5] = tt.badByte

					_, err = NewByteChunk(b, testBlockSize, testTargetSize)
					require.EqualError(t, err, fmt.Sprintf("invalid encoding %d", tt.badByte))
				})

				t.Run("checkpoint", func(t *testing.T) {
					var chunk, head bytes.Buffer
					require.NoError(t, c.SerializeForCheckpointTo(&chunk, &head))
					chunk.Bytes()[5] = tt.badByte

					_, err := MemchunkFromCheckpoint(chunk.Bytes(), head.Bytes(), f.headBlockFmt, testBlockSize, testTargetSize)
					require.EqualError(t, err, fmt.Sprintf("invalid encoding %d", tt.badByte))
				})
			})
		}
	}
}

func TestNewByteChunkRejectsCorruptTrailer(t *testing.T) {
	for _, f := range allPossibleFormats {
		t.Run(fmt.Sprintf("%v - v%d", f.headBlockFmt, f.chunkFormat), func(t *testing.T) {
			c := newMemChunkWithFormat(f.chunkFormat, compression.Snappy, f.headBlockFmt, testBlockSize, testTargetSize)

			dup, err := c.Append(&logproto.Entry{Timestamp: time.Unix(1, 0), Line: "testing the test"})
			require.False(t, dup)
			require.NoError(t, err)
			require.NoError(t, c.cut())

			storeBytes, err := c.Bytes()
			require.NoError(t, err)

			var chunk, head bytes.Buffer
			require.NoError(t, c.SerializeForCheckpointTo(&chunk, &head))

			paths := []struct {
				name   string
				b      []byte
				decode func([]byte) error
			}{
				{
					name: "store",
					b:    storeBytes,
					decode: func(b []byte) error {
						_, err := NewByteChunk(b, testBlockSize, testTargetSize)
						return err
					},
				},
				{
					name: "checkpoint",
					b:    chunk.Bytes(),
					decode: func(b []byte) error {
						_, err := MemchunkFromCheckpoint(b, head.Bytes(), f.headBlockFmt, testBlockSize, testTargetSize)
						return err
					},
				},
			}

			for _, p := range paths {
				t.Run(p.name, func(t *testing.T) {
					require.NoError(t, p.decode(bytes.Clone(p.b)))

					for n := range len(p.b) {
						require.Error(t, p.decode(bytes.Clone(p.b[:n])), "truncated to %d bytes", n)
					}

					if f.chunkFormat < ChunkFormatV4 {
						return
					}

					wrapped := bytes.Clone(p.b)
					binary.BigEndian.PutUint64(wrapped[len(wrapped)-16:], 10)
					binary.BigEndian.PutUint64(wrapped[len(wrapped)-8:], math.MaxUint64-3)
					require.ErrorIs(t, p.decode(wrapped), ErrInvalidSize)

					smPair := bytes.Clone(p.b)
					for i := len(smPair) - 32; i < len(smPair)-16; i++ {
						smPair[i] = 0xFF
					}
					require.ErrorIs(t, p.decode(smPair), ErrInvalidSize)
				})
			}
		})
	}
}

// Checkpoint writing and loading must keep the live chunk size unchanged
func TestCheckpointDoesNotChangeReportedSize(t *testing.T) {
	c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, testTargetSize)
	fillChunkClose(c, false)
	require.NotEmpty(t, c.blocks)
	require.False(t, c.head.IsEmpty())

	size, utilization := c.CompressedSize(), c.Utilization()

	var chk, head bytes.Buffer
	require.NoError(t, c.SerializeForCheckpointTo(&chk, &head))
	require.Equal(t, size, c.CompressedSize())
	require.Equal(t, utilization, c.Utilization())

	restored, err := MemchunkFromCheckpoint(chk.Bytes(), head.Bytes(), UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, testTargetSize)
	require.NoError(t, err)
	require.Equal(t, size, restored.CompressedSize())
	require.Equal(t, utilization, restored.Utilization())
}

var (
	streams = []logproto.Stream{}
	series  = []logproto.Series{}
)

func BenchmarkBufferedIteratorLabels(b *testing.B) {
	for _, f := range HeadBlockFmts {
		b.Run(f.String(), func(b *testing.B) {
			c := NewMemChunk(ChunkFormatV3, compression.Snappy, f, testBlockSize, testTargetSize)
			_ = fillChunk(c)

			labelsSet := []labels.Labels{
				labels.FromStrings(
					"cluster", "us-central1",
					"stream", "stdout",
					"filename", "/var/log/pods/loki-prod_query-frontend-6894f97b98-89q2n_eac98024-f60f-44af-a46f-d099bc99d1e7/query-frontend/0.log",
					"namespace", "loki-dev",
					"job", "loki-prod/query-frontend",
					"container", "query-frontend",
					"pod", "query-frontend-6894f97b98-89q2n",
				),
				labels.FromStrings(
					"cluster", "us-central2",
					"stream", "stderr",
					"filename", "/var/log/pods/loki-prod_querier-6894f97b98-89q2n_eac98024-f60f-44af-a46f-d099bc99d1e7/query-frontend/0.log",
					"namespace", "loki-dev",
					"job", "loki-prod/querier",
					"container", "querier",
					"pod", "querier-6894f97b98-89q2n",
				),
			}
			for _, test := range []string{
				`{app="foo"}`,
				`{app="foo"} != "foo"`,
				`{app="foo"} != "foo" | logfmt `,
				`{app="foo"} != "foo" | logfmt | duration > 10ms`,
				`{app="foo"} != "foo" | logfmt | duration > 10ms and component="tsdb"`,
			} {
				b.Run(test, func(b *testing.B) {
					b.ReportAllocs()
					expr, err := syntax.ParseLogSelector(test, true)
					if err != nil {
						b.Fatal(err)
					}
					p, err := expr.Pipeline()
					if err != nil {
						b.Fatal(err)
					}
					var iters []iter.EntryIterator
					for _, lbs := range labelsSet {
						it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Now(), logproto.FORWARD, p.ForStream(lbs))
						if err != nil {
							b.Fatal(err)
						}
						iters = append(iters, it)
					}
					b.ResetTimer()
					for n := 0; n < b.N; n++ {
						for _, it := range iters {
							for it.Next() {
								streams = append(streams, logproto.Stream{Labels: it.Labels(), Entries: []logproto.Entry{it.At()}})
							}
						}
					}
					streams = streams[:0]
				})
			}

			for _, test := range []string{
				`rate({app="foo"}[1m])`,
				`sum by (cluster) (rate({app="foo"}[10s]))`,
				`sum by (cluster) (rate({app="foo"} != "foo" [10s]))`,
				`sum by (cluster) (rate({app="foo"} != "foo" | logfmt[10s]))`,
				`sum by (caller) (rate({app="foo"} != "foo" | logfmt[10s]))`,
				`sum by (cluster) (rate({app="foo"} != "foo" | logfmt | duration > 10ms[10s]))`,
				`sum by (cluster) (rate({app="foo"} != "foo" | logfmt | duration > 10ms and component="tsdb"[1m]))`,
			} {
				b.Run(test, func(b *testing.B) {
					b.ReportAllocs()
					expr, err := syntax.ParseSampleExpr(test)
					if err != nil {
						b.Fatal(err)
					}
					ex, err := expr.Extractor()
					if err != nil {
						b.Fatal(err)
					}
					var iters []iter.SampleIterator
					for _, lbs := range labelsSet {
						iters = append(
							iters,
							c.SampleIterator(
								context.Background(),
								time.Unix(0, 0),
								time.Now(),
								ex.ForStream(lbs)),
						)
					}
					b.ResetTimer()
					for n := 0; n < b.N; n++ {
						for _, it := range iters {
							for it.Next() {
								series = append(series, logproto.Series{Labels: it.Labels(), Samples: []logproto.Sample{it.At()}})
							}
						}
					}
					series = series[:0]
				})
			}
		})
	}
}

func Test_HeadIteratorReverse(t *testing.T) {
	for _, testData := range allPossibleFormats {
		t.Run(testNameWithFormats(compression.Snappy, testData.chunkFormat, testData.headBlockFmt), func(t *testing.T) {
			c := newMemChunkWithFormat(testData.chunkFormat, compression.Snappy, testData.headBlockFmt, testBlockSize, testTargetSize)
			genEntry := func(i int64) *logproto.Entry {
				return &logproto.Entry{
					Timestamp: time.Unix(0, i),
					Line:      fmt.Sprintf(`msg="%d"`, i),
				}
			}
			var i int64
			for e := genEntry(i); c.SpaceFor(e); e, i = genEntry(i+1), i+1 {
				dup, err := c.Append(e)
				require.False(t, dup)
				require.NoError(t, err)
			}

			assertOrder := func(t *testing.T, total int64) {
				expr, err := syntax.ParseLogSelector(`{app="foo"} | logfmt`, true)
				require.NoError(t, err)
				p, err := expr.Pipeline()
				require.NoError(t, err)
				it, err := c.Iterator(context.TODO(), time.Unix(0, 0), time.Unix(0, i), logproto.BACKWARD, p.ForStream(labels.FromStrings("app", "foo")))
				require.NoError(t, err)
				for it.Next() {
					total--
					require.Equal(t, total, it.At().Timestamp.UnixNano())
				}
			}

			assertOrder(t, i)
			// let's try again without the headblock.
			require.NoError(t, c.cut())
			assertOrder(t, i)
		})
	}
}

func TestMemChunk_Rewrite(t *testing.T) {
	for _, format := range allPossibleFormats {
		chunkfmt, headfmt := format.chunkFormat, format.headBlockFmt
		chkFrom := time.Unix(0, 0)
		chkThrough := chkFrom

		originalChunk := NewMemChunk(chunkfmt, compression.Snappy, headfmt, testBlockSize, testTargetSize)

		for len(originalChunk.blocks) < 4 {
			_, err := originalChunk.Append(&logproto.Entry{
				Line:      chkThrough.String(),
				Timestamp: chkThrough,
				StructuredMetadata: []logproto.LabelAdapter{
					{Name: "foo", Value: "bar"},
				},
			})
			require.NoError(t, err)
			chkThrough = chkThrough.Add(time.Second)
		}

		for _, tc := range []struct {
			name                 string
			filterFunc           filter.Func
			shouldNotChangeChunk bool
			expectedNumBlocks    int
			err                  error
		}{
			{
				name:                 "no filter",
				shouldNotChangeChunk: true,
				expectedNumBlocks:    4,
			},
			{
				name: "remove first half",
				filterFunc: func(ts time.Time, _ string, _ labels.Labels) bool {
					return ts.UnixNano() <= originalChunk.blocks[1].maxt
				},
				expectedNumBlocks: 2,
			},
			{
				name: "remove second half",
				filterFunc: func(ts time.Time, _ string, _ labels.Labels) bool {
					return ts.UnixNano() >= originalChunk.blocks[2].mint
				},
				expectedNumBlocks: 2,
			},
			{
				name: "slice in the middle",
				filterFunc: func(ts time.Time, _ string, _ labels.Labels) bool {
					unixTs := ts.UnixNano()
					return unixTs >= originalChunk.blocks[1].mint && unixTs <= originalChunk.blocks[2].maxt
				},
				expectedNumBlocks: 2,
			},
			{
				name: "remove first entry from each block",
				filterFunc: func(ts time.Time, _ string, _ labels.Labels) bool {
					for _, block := range originalChunk.blocks {
						if block.mint == ts.UnixNano() {
							return true
						}
					}
					return false
				},
				expectedNumBlocks: 4,
			},
			{
				name: "remove everything",
				err:  chunk.ErrRewriteNoDataLeft,
				filterFunc: func(_ time.Time, _ string, _ labels.Labels) bool {
					return true
				},
			},
			{
				name: "remove nothing",
				filterFunc: func(_ time.Time, _ string, _ labels.Labels) bool {
					return false
				},
				shouldNotChangeChunk: true,
				expectedNumBlocks:    4,
			},
		} {
			t.Run(fmt.Sprintf("%v - %s", format, tc.name), func(t *testing.T) {
				newChunk, err := originalChunk.Rewrite(tc.filterFunc)
				if tc.err != nil {
					require.Equal(t, tc.err, err)
					return
				}
				require.NoError(t, err)

				require.Equal(t, tc.expectedNumBlocks, newChunk.BlockCount())

				origChunkBytes, err := originalChunk.Bytes()
				require.NoError(t, err)

				newChunkBytes, err := newChunk.Bytes()
				require.NoError(t, err)

				require.Equal(t, tc.shouldNotChangeChunk, bytes.Equal(origChunkBytes, newChunkBytes))

				// iterate originalChunk from slice start to slice end + nanosecond. Adding a nanosecond here to be inclusive of sample at end time.
				originalChunkItr, err := originalChunk.Iterator(context.Background(), chkFrom, chkThrough.Add(time.Nanosecond), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.Labels{}))
				require.NoError(t, err)

				var expectedEntries []logproto.Entry
				for originalChunkItr.Next() {
					entry := originalChunkItr.At()
					if tc.filterFunc != nil && tc.filterFunc(entry.Timestamp, entry.Line, logproto.FromLabelAdaptersToLabels(entry.StructuredMetadata)) {
						continue
					}

					expectedEntries = append(expectedEntries, entry)
				}
				require.NoError(t, originalChunkItr.Err())

				// iterate newChunk for whole chunk interval which should include all the samples in the chunk and hence align it with expected values.
				newChunkItr, err := newChunk.Iterator(context.Background(), chkFrom, chkThrough.Add(time.Second), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.Labels{}))
				require.NoError(t, err)

				for _, expectedEntry := range expectedEntries {
					require.True(t, newChunkItr.Next())
					require.Equal(t, expectedEntry, newChunkItr.At())
				}
				require.NoError(t, newChunkItr.Err())
			})
		}
	}
}

func TestMemChunk_Rewrite_WithFilter(t *testing.T) {
	chkFrom := time.Unix(1, 0) // headBlock.Append treats Unix time 0 as not set so we have to use a later time
	chkFromPlus5 := chkFrom.Add(5 * time.Second)
	chkThrough := chkFrom.Add(10 * time.Second)
	chkThroughPlus1 := chkThrough.Add(1 * time.Second)

	for _, tc := range []struct {
		name          string
		testMemChunk  *MemChunk
		filterFunc    filter.Func
		err           error
		nrMatching    int
		nrNotMatching int
	}{
		{
			name:         "no matches",
			testMemChunk: buildFilterableTestMemChunk(t, chkFrom, chkThrough, nil, nil, false),
			filterFunc: func(_ time.Time, in string, _ labels.Labels) bool {
				return strings.HasPrefix(in, "matching")
			},
			nrMatching:    0,
			nrNotMatching: 10,
		},
		{
			name:         "some lines removed",
			testMemChunk: buildFilterableTestMemChunk(t, chkFrom, chkThrough, &chkFrom, &chkFromPlus5, false),
			filterFunc: func(_ time.Time, in string, _ labels.Labels) bool {
				return strings.HasPrefix(in, "matching")
			},
			nrMatching:    5,
			nrNotMatching: 5,
		},
		{
			name:         "all lines match",
			testMemChunk: buildFilterableTestMemChunk(t, chkFrom, chkThrough, &chkFrom, &chkThroughPlus1, false),
			filterFunc: func(_ time.Time, in string, _ labels.Labels) bool {
				return strings.HasPrefix(in, "matching")
			},
			err: chunk.ErrRewriteNoDataLeft,
		},

		// Test cases with structured metadata
		{
			name:         "no matches - chunk without structured metadata",
			testMemChunk: buildFilterableTestMemChunk(t, chkFrom, chkThrough, &chkFrom, &chkThroughPlus1, false),
			filterFunc: func(_ time.Time, _ string, structuredMetadata labels.Labels) bool {
				return structuredMetadata.Get(lblPing) == lblPong
			},
			nrMatching:    0,
			nrNotMatching: 10,
		},
		{
			name:         "structured metadata not matching",
			testMemChunk: buildFilterableTestMemChunk(t, chkFrom, chkThrough, &chkFrom, &chkThroughPlus1, true),
			filterFunc: func(_ time.Time, _ string, structuredMetadata labels.Labels) bool {
				return structuredMetadata.Get("ding") == "dong"
			},
			nrMatching:    0,
			nrNotMatching: 10,
		},
		{
			name:         "some lines removed - with structured metadata",
			testMemChunk: buildFilterableTestMemChunk(t, chkFrom, chkThrough, &chkFrom, &chkFromPlus5, true),
			filterFunc: func(_ time.Time, _ string, structuredMetadata labels.Labels) bool {
				return structuredMetadata.Get(lblPing) == lblPong
			},
			nrMatching:    5,
			nrNotMatching: 5,
		},
		{
			name:         "all lines match -  with structured metadata",
			testMemChunk: buildFilterableTestMemChunk(t, chkFrom, chkThrough, &chkFrom, &chkThroughPlus1, true),
			filterFunc: func(_ time.Time, in string, structuredMetadata labels.Labels) bool {
				return structuredMetadata.Get(lblPing) == lblPong && strings.HasPrefix(in, "matching")
			},
			err: chunk.ErrRewriteNoDataLeft,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalChunk := tc.testMemChunk
			newChunk, err := originalChunk.Rewrite(tc.filterFunc)
			if tc.err != nil {
				require.Equal(t, tc.err, err)
				return
			}
			require.NoError(t, err)

			// iterate originalChunk from slice start to slice end + nanosecond. Adding a nanosecond here to be inclusive of sample at end time.
			originalChunkItr, err := originalChunk.Iterator(context.Background(), chkFrom, chkThrough.Add(time.Nanosecond), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.Labels{}))
			require.NoError(t, err)
			originalChunkSamples := 0
			for originalChunkItr.Next() {
				originalChunkSamples++
			}
			require.Equal(t, tc.nrMatching+tc.nrNotMatching, originalChunkSamples)

			// iterate newChunk for whole chunk interval which should include all the samples in the chunk and hence align it with expected values.
			newChunkItr, err := newChunk.Iterator(context.Background(), chkFrom, chkThrough.Add(time.Nanosecond), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.Labels{}))
			require.NoError(t, err)
			newChunkSamples := 0
			for newChunkItr.Next() {
				newChunkSamples++
			}
			require.Equal(t, tc.nrNotMatching, newChunkSamples)
		})
	}
}

// lineFor names the entry at index i. Fixed width so no line is a prefix of
// another and the removal sets below stay readable.
func lineFor(i int) string { return fmt.Sprintf("line-%02d", i) }

// distinctMetadata gives an entry metadata no other entry shares. Shared
// metadata resolves to the same symbols and hides any renumbering.
func distinctMetadata(i int) []logproto.LabelAdapter {
	return []logproto.LabelAdapter{{Name: fmt.Sprintf("name_%02d", i), Value: fmt.Sprintf("value_%02d", i)}}
}

// unnormalizedMetadata uses names normalization rewrites, so the stored form
// differs from what reads return.
func unnormalizedMetadata(i int) []logproto.LabelAdapter {
	return []logproto.LabelAdapter{{Name: fmt.Sprintf("name.%02d", i), Value: fmt.Sprintf("value_%02d", i)}}
}

// collidingMetadata uses two names that normalize alike, so one entry holds two
// symbols that read back under a single name.
func collidingMetadata(i int) []logproto.LabelAdapter {
	return []logproto.LabelAdapter{
		{Name: "a.b", Value: fmt.Sprintf("value_%02d", i)},
		{Name: "a__b", Value: fmt.Sprintf("other_%02d", i)},
	}
}

// valueNotALabelNameMetadata stores values that are not valid label names, so a
// name symbol pointed at one fails the read outright rather than return the
// wrong string.
func valueNotALabelNameMetadata(i int) []logproto.LabelAdapter {
	values := []string{"/", "-", "1", "", "a/b/c"}
	return []logproto.LabelAdapter{{Name: fmt.Sprintf("name_%02d", i), Value: values[i%len(values)]}}
}

func buildMetadataChunk(t *testing.T, blockSize, numEntries int, metadata func(int) []logproto.LabelAdapter) *MemChunk {
	t.Helper()

	chk := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, blockSize, testTargetSize)
	for i := 0; i < numEntries; i++ {
		_, err := chk.Append(&logproto.Entry{
			Timestamp:          time.Unix(0, int64(i+1)),
			Line:               lineFor(i),
			StructuredMetadata: metadata(i),
		})
		require.NoError(t, err)
	}
	require.NoError(t, chk.Close())

	return chk
}

// reloadFromStorage round-trips a chunk the way the compactor receives one: the
// symbolizer comes back read-only and without the symbolsMap add() dedupes
// through, which is a different half of clone() than an in-memory chunk.
func reloadFromStorage(t *testing.T, chk *MemChunk, blockSize int) *MemChunk {
	t.Helper()

	b, err := chk.Bytes()
	require.NoError(t, err)

	reloaded, err := NewByteChunk(b, blockSize, testTargetSize)
	require.NoError(t, err)

	// Pin the shape this is here to cover.
	require.True(t, reloaded.symbolizer.readOnly, "a chunk read back from storage should have a read-only symbolizer")
	require.Empty(t, reloaded.symbolizer.symbolsMap, "a chunk read back from storage should have no symbolsMap")

	return reloaded
}

func readEntries(t *testing.T, chk Chunk) []logproto.Entry {
	t.Helper()

	entries, err := readEntriesErr(chk)
	require.NoError(t, err)

	return entries
}

// A chunk the buggy rewrite already touched cites positions past the end of its
// own shrunken table. Rewriting one has to keep working -- those are the chunks
// this fix exists for, and an error fails the delete request and the table's
// retention pass, which no retry clears. A missing position resolves to the
// empty string, which is what it already read back as.
func TestMemChunk_Rewrite_SourceCitesPositionsPastItsTable(t *testing.T) {
	// distinctMetadata puts entry i's name at position 2i and its value at 2i+1,
	// so trimming an even number of positions loses whole pairs and an odd
	// number leaves the last entry's name addressable but not its value.
	for _, tc := range []struct {
		name      string
		blockSize int
		metadata  func(int) []logproto.LabelAdapter
		trim      int
		// symbols the rewrite files for the empty string.
		filed int
	}{
		{
			// One block, so removing an entry re-encodes the rest.
			name:      "whole pair lost, nothing interns the empty string",
			blockSize: 1 << 20,
			metadata:  distinctMetadata,
			trim:      2,
			filed:     1,
		},
		{
			name:      "whole pair lost, empty string already interned",
			blockSize: 1 << 20,
			metadata: func(i int) []logproto.LabelAdapter {
				if i == 0 {
					return []logproto.LabelAdapter{{Name: "empty_valued", Value: ""}}
				}
				return distinctMetadata(i)
			},
			trim:  2,
			filed: 0,
		},
		{
			// One entry per block, so the damaged entry's block is copied over
			// untouched and keeps citing the name. Blanking it would lose a name
			// that still read back. The filed empty string lands exactly on the
			// position that block cites for the lost value, so it reads the same.
			name:      "half a pair lost, block copied verbatim",
			blockSize: 1,
			metadata:  distinctMetadata,
			trim:      1,
			filed:     1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalChunk := buildMetadataChunk(t, tc.blockSize, 5, tc.metadata)

			// Stand in for the renumbering the old code did: drop the tail of the
			// table while the blocks carry on citing it.
			symbols := originalChunk.symbolizer.labels
			require.Equal(t, []string{"name_04", "value_04"}, symbols[len(symbols)-2:])
			originalChunk.symbolizer.labels = symbols[:len(symbols)-tc.trim]

			originalChunk = reloadFromStorage(t, originalChunk, tc.blockSize)

			var expected []logproto.Entry
			for _, e := range readEntries(t, originalChunk) {
				if e.Line != lineFor(0) {
					expected = append(expected, e)
				}
			}
			require.Len(t, expected, 4)

			rewritten, err := originalChunk.Rewrite(func(_ time.Time, s string, _ labels.Labels) bool {
				return s == lineFor(0)
			})
			require.NoError(t, err, "a chunk damaged by the old rewrite must still be rewritable")

			requireEntriesEqual(t, expected, readEntries(t, rewritten))

			// One symbol at most, and only ever the empty string.
			rewrittenSymbols := rewritten.(*MemChunk).symbolizer.labels
			require.Len(t, rewrittenSymbols, len(originalChunk.symbolizer.labels)+tc.filed)
			if tc.filed == 1 {
				require.Empty(t, rewrittenSymbols[len(rewrittenSymbols)-1])
			}

			// The result carries a blank per erased symbol plus, where one was
			// filed, the empty string itself. Rewriting a table holding several
			// has to work and leave the rest alone.
			second := rewritten.(*MemChunk)
			require.Greater(t, blankSymbols(second), 1, "expected the first rewrite to leave several empty symbols")

			var expectedAgain []logproto.Entry
			for _, e := range readEntries(t, second) {
				if e.Line != lineFor(1) {
					expectedAgain = append(expectedAgain, e)
				}
			}

			rewrittenAgain, err := second.Rewrite(func(_ time.Time, s string, _ labels.Labels) bool {
				return s == lineFor(1)
			})
			require.NoError(t, err)
			requireEntriesEqual(t, expectedAgain, readEntries(t, rewrittenAgain))
		})
	}
}

// Rewriting again starts from a table holding blanks, where clone() maps the
// empty string to the first of them. An undamaged chunk must not grow, and the
// table has to survive each trip through storage.
func TestMemChunk_Rewrite_RepeatedRewritesOfACleanChunk(t *testing.T) {
	chk := reloadFromStorage(t, buildMetadataChunk(t, 1<<20, 8, distinctMetadata), 1<<20)
	symbolCount := len(chk.symbolizer.labels)

	for round := 1; round <= 4; round++ {
		var expected []logproto.Entry
		for _, e := range readEntries(t, chk) {
			if e.Line != lineFor(round) {
				expected = append(expected, e)
			}
		}

		rewritten, err := chk.Rewrite(func(_ time.Time, s string, _ labels.Labels) bool {
			return s == lineFor(round)
		})
		require.NoError(t, err)
		next := rewritten.(*MemChunk)

		require.Len(t, next.symbolizer.labels, symbolCount, "round %d changed the size of the symbol table", round)
		requireEntriesEqual(t, expected, readEntries(t, next))

		seen := map[string]struct{}{}
		for _, lbl := range liveSymbols(next) {
			_, dup := seen[lbl]
			require.False(t, dup, "round %d stored %q twice", round, lbl)
			seen[lbl] = struct{}{}
		}

		// Round-trip the way the compactor would get it next time.
		b, err := next.Bytes()
		require.NoError(t, err)
		reloaded, err := NewByteChunk(b, 1<<20, testTargetSize)
		require.NoError(t, err)
		require.Equal(t, next.symbolizer.labels, reloaded.symbolizer.labels, "round %d: the table changed through storage", round)
		requireEntriesEqual(t, expected, readEntries(t, reloaded))

		chk = reloaded
	}
}

// requireEntriesEqual compares entry by entry: comparing the slices wholesale
// makes a failure render a diff of every entry in the chunk.
func requireEntriesEqual(t *testing.T, expected, actual []logproto.Entry) {
	t.Helper()

	require.Len(t, actual, len(expected))
	for i := range expected {
		require.Equal(t, expected[i].Timestamp, actual[i].Timestamp, "entry %d", i)
		require.Equal(t, expected[i].Line, actual[i].Line, "entry %d", i)
		require.Equal(t, expected[i].StructuredMetadata, actual[i].StructuredMetadata, "entry %d (%q)", i, expected[i].Line)
	}
}

// Blocks Rewrite did not change are copied over still citing the positions they
// were encoded with, so the new chunk has to number its symbols the same way.
// Removing an entry used to drop the symbols only it cited, shifting every later
// position down: entries came back with another entry's metadata, or none.
func TestMemChunk_Rewrite_PreservesSurvivingStructuredMetadata(t *testing.T) {
	// A block size of 1 cuts a block after every entry, so each one is either
	// copied over untouched or dropped. Larger sizes pack several entries per
	// block, so a block loses some of its entries and is re-encoded while its
	// neighbours are still copied verbatim.
	const (
		blockPerEntry   = 1
		entriesPerBlock = 60
	)

	for _, tc := range []struct {
		name       string
		blockSize  int
		numEntries int
		metadata   func(int) []logproto.LabelAdapter
		remove     []int
		minBlocks  int
	}{
		{
			name:       "no removals",
			blockSize:  blockPerEntry,
			numEntries: 5,
			minBlocks:  5,
		},
		{
			name:       "removal in the middle",
			blockSize:  blockPerEntry,
			numEntries: 5,
			remove:     []int{2},
			minBlocks:  5,
		},
		{
			name:       "removal at the front",
			blockSize:  blockPerEntry,
			numEntries: 5,
			remove:     []int{0},
			minBlocks:  5,
		},
		{
			name:       "removal at the end",
			blockSize:  blockPerEntry,
			numEntries: 5,
			remove:     []int{4},
			minBlocks:  5,
		},
		{
			name:       "adjacent removals",
			blockSize:  blockPerEntry,
			numEntries: 6,
			remove:     []int{2, 3},
			minBlocks:  6,
		},
		{
			name:       "scattered removals",
			blockSize:  blockPerEntry,
			numEntries: 12,
			remove:     []int{1, 4, 5, 9},
			minBlocks:  12,
		},
		{
			name:       "all but one removed",
			blockSize:  blockPerEntry,
			numEntries: 5,
			remove:     []int{0, 1, 2, 4},
			minBlocks:  5,
		},
		{
			name:       "everything removed",
			blockSize:  blockPerEntry,
			numEntries: 5,
			remove:     []int{0, 1, 2, 3, 4},
			minBlocks:  5,
		},
		{
			name:       "partial removal from a block of several entries",
			blockSize:  entriesPerBlock,
			numEntries: 12,
			remove:     []int{1},
			minBlocks:  3,
		},
		{
			name:       "partial removal from several blocks",
			blockSize:  entriesPerBlock,
			numEntries: 12,
			remove:     []int{1, 8},
			minBlocks:  3,
		},
		{
			name:       "names that do not survive normalization untouched",
			blockSize:  blockPerEntry,
			numEntries: 12,
			metadata:   unnormalizedMetadata,
			remove:     []int{1, 4, 9},
			minBlocks:  12,
		},
		{
			name:       "names that normalize onto each other",
			blockSize:  blockPerEntry,
			numEntries: 8,
			metadata:   collidingMetadata,
			remove:     []int{1, 4},
			minBlocks:  8,
		},
		{
			name:       "values that are not valid label names",
			blockSize:  blockPerEntry,
			numEntries: 10,
			metadata:   valueNotALabelNameMetadata,
			remove:     []int{1, 3, 6},
			minBlocks:  10,
		},
		{
			name:       "values that are not valid label names, re-encoded blocks",
			blockSize:  entriesPerBlock,
			numEntries: 12,
			metadata:   valueNotALabelNameMetadata,
			remove:     []int{2, 7},
			minBlocks:  3,
		},
	} {
		for _, fromStorage := range []bool{false, true} {
			name := tc.name
			if fromStorage {
				name += ", read back from storage"
			}

			t.Run(name, func(t *testing.T) {
				metadata := tc.metadata
				if metadata == nil {
					metadata = distinctMetadata
				}

				originalChunk := buildMetadataChunk(t, tc.blockSize, tc.numEntries, metadata)
				if fromStorage {
					originalChunk = reloadFromStorage(t, originalChunk, tc.blockSize)
				}
				require.GreaterOrEqual(t, originalChunk.BlockCount(), tc.minBlocks, "chunk is not laid out the way this case assumes")

				removed := make(map[string]bool, len(tc.remove))
				for _, i := range tc.remove {
					removed[lineFor(i)] = true
				}

				// Take what the chunk holds as the baseline rather than the metadata
				// handed to Append, so whatever the write path did to it is already
				// accounted for and this only measures what the rewrite changed.
				var expected []logproto.Entry
				for _, e := range readEntries(t, originalChunk) {
					if !removed[e.Line] {
						expected = append(expected, e)
					}
				}
				require.Len(t, expected, tc.numEntries-len(tc.remove))

				rewritten, err := originalChunk.Rewrite(func(_ time.Time, s string, _ labels.Labels) bool {
					return removed[s]
				})
				if len(expected) == 0 {
					require.Equal(t, chunk.ErrRewriteNoDataLeft, err)
					return
				}
				require.NoError(t, err)
				newChunk := rewritten.(*MemChunk)

				requireEntriesEqual(t, expected, readEntries(t, newChunk))

				// The rewritten chunk is what gets uploaded, so it has to survive the
				// encoding too.
				b, err := newChunk.Bytes()
				require.NoError(t, err)
				roundTripped, err := NewByteChunk(b, tc.blockSize, testTargetSize)
				require.NoError(t, err)

				actual := readEntries(t, roundTripped)
				requireEntriesEqual(t, expected, actual)

				// No surviving entry resolves a name to a blanked or out of range symbol.
				for _, e := range actual {
					for _, lbl := range e.StructuredMetadata {
						require.NotEmpty(t, lbl.Name, "entry %q resolved a name to a blanked symbol", e.Line)
					}
				}

				// Keeping the positions stable must not grow the table or file a second
				// copy of a symbol: reads normalize label names, so re-encoding from
				// what a read returns rather than from what is stored would do both.
				require.Len(t, newChunk.symbolizer.labels, len(originalChunk.symbolizer.labels), "rewrite changed the size of the symbol table")

				seen := map[string]struct{}{}
				for _, lbl := range liveSymbols(newChunk) {
					_, dup := seen[lbl]
					require.False(t, dup, "symbol %q stored twice", lbl)
					seen[lbl] = struct{}{}
				}
			})
		}
	}
}

// Keeping positions stable must not keep the removed entries' names and values
// with them: a delete request has to erase those.
func TestMemChunk_Rewrite_DropsStructuredMetadataOfRemovedEntries(t *testing.T) {
	const secret = "alice@example.com"

	// Uncompressed so the assertions below can look for the value in the bytes
	// the compactor would upload.
	originalChunk := NewMemChunk(ChunkFormatV4, compression.None, UnorderedWithStructuredMetadataHeadBlockFmt, 1, testTargetSize)
	for i, sm := range [][]logproto.LabelAdapter{
		{{Name: "aaa", Value: "0"}},
		{{Name: "user_email", Value: secret}},
		{{Name: "ccc", Value: "2"}},
	} {
		_, err := originalChunk.Append(&logproto.Entry{
			Timestamp:          time.Unix(0, int64(i+1)),
			Line:               lineFor(i),
			StructuredMetadata: sm,
		})
		require.NoError(t, err)
	}
	require.NoError(t, originalChunk.Close())
	require.Greater(t, originalChunk.BlockCount(), 1)

	originalBytes, err := originalChunk.Bytes()
	require.NoError(t, err)
	require.Contains(t, string(originalBytes), secret, "test needs the value to be findable before the rewrite")

	rewritten, err := originalChunk.Rewrite(func(_ time.Time, s string, _ labels.Labels) bool {
		return s == lineFor(1)
	})
	require.NoError(t, err)
	newChunk := rewritten.(*MemChunk)

	require.NotContains(t, liveSymbols(newChunk), secret, "removed entry's value is still in the symbol table")
	require.NotContains(t, liveSymbols(newChunk), "user_email", "removed entry's name is still in the symbol table")

	newBytes, err := newChunk.Bytes()
	require.NoError(t, err)
	require.NotContains(t, string(newBytes), secret, "removed entry's value is still in the chunk")
	require.NotContains(t, string(newBytes), "user_email", "removed entry's name is still in the chunk")

	// Symbols an entry that survived still refers to are left alone.
	require.Contains(t, string(newBytes), "aaa")
	require.Contains(t, string(newBytes), "ccc")
}

func buildFilterableTestMemChunk(t *testing.T, from, through time.Time, matchingFrom, matchingTo *time.Time, withStructuredMetadata bool) *MemChunk {
	chk := NewMemChunk(ChunkFormatV4, compression.GZIP, DefaultTestHeadBlockFmt, testBlockSize, 0)
	t.Logf("from   : %v", from.String())
	t.Logf("through: %v", through.String())
	var structuredMetadata push.LabelsAdapter
	if withStructuredMetadata {
		structuredMetadata = push.LabelsAdapter{{Name: lblPing, Value: lblPong}}
	}
	for from.Before(through) {
		// If a line is between matchingFrom and matchingTo add the prefix "matching"
		if matchingFrom != nil && matchingTo != nil &&
			(from.Equal(*matchingFrom) || (from.After(*matchingFrom) && (from.Before(*matchingTo)))) {
			t.Logf("%v matching line", from.String())
			_, err := chk.Append(&logproto.Entry{
				Line:               fmt.Sprintf("matching %v", from.String()),
				Timestamp:          from,
				StructuredMetadata: structuredMetadata,
			})
			require.NoError(t, err)
		} else {
			t.Logf("%v non-match line", from.String())
			var structuredMetadata push.LabelsAdapter
			if withStructuredMetadata {
				structuredMetadata = push.LabelsAdapter{{Name: "ding", Value: "dong"}}
			}
			_, err := chk.Append(&logproto.Entry{
				Line:               from.String(),
				Timestamp:          from,
				StructuredMetadata: structuredMetadata,
			})
			require.NoError(t, err)
		}
		from = from.Add(time.Second)
	}

	// Rewrite only reads cut blocks, so the head block has to be cut before the chunk is
	// usable. This also matches what Rewrite sees in production, where chunks come from
	// storage and never carry head block data.
	require.NoError(t, chk.Close())

	return chk
}

func TestMemChunk_SpaceFor(t *testing.T) {
	for _, tc := range []struct {
		desc string

		nBlocks      int
		targetSize   int
		headSize     int
		cutBlockSize int
		entry        logproto.Entry

		expect     bool
		expectFunc func(chunkFormat byte, headFmt HeadBlockFmt) bool
	}{
		{
			desc:    "targetSize not defined",
			nBlocks: blocksPerChunk - 1,
			entry: logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      "a",
			},
			expect: true,
		},
		{
			desc:    "targetSize not defined and too many blocks",
			nBlocks: blocksPerChunk + 1,
			entry: logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      "a",
			},
			expect: false,
		},
		{
			desc:         "head too big",
			targetSize:   10,
			headSize:     100,
			cutBlockSize: 0,
			entry: logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      "a",
			},
			expect: false,
		},
		{
			desc:         "cut blocks too big",
			targetSize:   10,
			headSize:     0,
			cutBlockSize: 100,
			entry: logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      "a",
			},
			expect: false,
		},
		{
			desc:         "entry fits",
			targetSize:   10,
			headSize:     0,
			cutBlockSize: 0,
			entry: logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      strings.Repeat("a", 9),
			},
			expect: true,
		},
		{
			desc:         "entry fits with structured metadata",
			targetSize:   10,
			headSize:     0,
			cutBlockSize: 0,
			entry: logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      strings.Repeat("a", 2),
				StructuredMetadata: []logproto.LabelAdapter{
					{Name: "foo", Value: strings.Repeat("a", 2)},
				},
			},
			expect: true,
		},
		{
			desc:         "entry too big",
			targetSize:   10,
			headSize:     0,
			cutBlockSize: 0,
			entry: logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      strings.Repeat("a", 100),
			},
			expect: false,
		},
		{
			desc:         "entry too big because structured metadata",
			targetSize:   10,
			headSize:     0,
			cutBlockSize: 0,
			entry: logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      strings.Repeat("a", 5),
				StructuredMetadata: []logproto.LabelAdapter{
					{Name: "foo", Value: strings.Repeat("a", 5)},
				},
			},

			expectFunc: func(chunkFormat byte, _ HeadBlockFmt) bool {
				// Succeed unless we're using chunk format v4, which should
				// take the structured metadata into account.
				return chunkFormat < ChunkFormatV4
			},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			for _, format := range allPossibleFormats {
				t.Run(fmt.Sprintf("chunk_v%d_head_%s", format.chunkFormat, format.headBlockFmt), func(t *testing.T) {
					chk := newMemChunkWithFormat(format.chunkFormat, compression.None, format.headBlockFmt, 1024, tc.targetSize)

					chk.blocks = make([]block, tc.nBlocks)
					chk.cutBlockSize = tc.cutBlockSize
					for i := 0; i < tc.headSize; i++ {
						dup, err := chk.head.Append(int64(i), "a", labels.EmptyLabels())
						require.False(t, dup)
						require.NoError(t, err)
					}

					expect := tc.expect
					if tc.expectFunc != nil {
						expect = tc.expectFunc(format.chunkFormat, format.headBlockFmt)
					}

					require.Equal(t, expect, chk.SpaceFor(&tc.entry))
				})
			}
		})
	}
}

func TestMemChunk_IteratorWithStructuredMetadata(t *testing.T) {
	for _, enc := range testEncodings {
		t.Run(enc.String(), func(t *testing.T) {
			streamLabels := labels.FromStrings("job", "fake")
			chk := newMemChunkWithFormat(ChunkFormatV4, enc, UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, testTargetSize)
			dup, err := chk.Append(logprotoEntryWithStructuredMetadata(1, "lineA", []logproto.LabelAdapter{
				{Name: "traceID", Value: "123"},
				{Name: "user", Value: "a"},
			}))
			require.False(t, dup)
			require.NoError(t, err)
			dup, err = chk.Append(logprotoEntryWithStructuredMetadata(2, "lineB", []logproto.LabelAdapter{
				{Name: "traceID", Value: "456"},
				{Name: "user", Value: "b"},
			}))
			require.False(t, dup)
			require.NoError(t, err)
			require.NoError(t, chk.cut())
			dup, err = chk.Append(logprotoEntryWithStructuredMetadata(3, "lineC", []logproto.LabelAdapter{
				{Name: "traceID", Value: "789"},
				{Name: "user", Value: "c"},
			}))
			require.False(t, dup)
			require.NoError(t, err)
			dup, err = chk.Append(logprotoEntryWithStructuredMetadata(4, "lineD", []logproto.LabelAdapter{
				{Name: "traceID", Value: "123"},
				{Name: "user", Value: "d"},
			}))
			require.False(t, dup)
			require.NoError(t, err)

			// The expected bytes is the sum of bytes decompressed and bytes read from the head chunk.
			// First we add the bytes read from the store (aka decompressed). That's
			// structuredMetadataBytes = n. lines * (n. labels <int> + (2 * n. structuredMetadataSymbols * symbol <int>))
			// lineBytes = n. lines * (ts <int> + line length <int> + line)
			expectedStructuredMetadataBytes := 2 * (binary.MaxVarintLen64 + (2 * 2 * binary.MaxVarintLen64))
			lineBytes := 2 * (2*binary.MaxVarintLen64 + len("lineA"))
			// Now we add the bytes read from the head chunk. That's
			// structuredMetadataBytes = n. lines * (2 * n. structuredMetadataSymbols * symbol <uint32>)
			// lineBytes = n. lines * (line)
			expectedStructuredMetadataBytes += 2 * (2 * 2 * 4)
			lineBytes += 2 * (len("lineC"))
			// Finally, the expected total bytes is the line bytes + structured metadata bytes
			expectedBytes := lineBytes + expectedStructuredMetadataBytes

			for _, tc := range []struct {
				name                       string
				query                      string
				expectedLines              []string
				expectedStreams            []string
				expectedStructuredMetadata [][]logproto.LabelAdapter
			}{
				{
					name:          "no-filter",
					query:         `{job="fake"}`,
					expectedLines: []string{"lineA", "lineB", "lineC", "lineD"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "traceID", "123", "user", "a").String(),
						labels.FromStrings("job", "fake", "traceID", "456", "user", "b").String(),
						labels.FromStrings("job", "fake", "traceID", "789", "user", "c").String(),
						labels.FromStrings("job", "fake", "traceID", "123", "user", "d").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123", "user", "a")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "456", "user", "b")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "789", "user", "c")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123", "user", "d")),
					},
				},
				{
					name:          "filter",
					query:         `{job="fake"} | traceID="789"`,
					expectedLines: []string{"lineC"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "traceID", "789", "user", "c").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "789", "user", "c")),
					},
				},
				{
					name:          "filter-regex-or",
					query:         `{job="fake"} | traceID=~"456|789"`,
					expectedLines: []string{"lineB", "lineC"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "traceID", "456", "user", "b").String(),
						labels.FromStrings("job", "fake", "traceID", "789", "user", "c").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "456", "user", "b")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "789", "user", "c")),
					},
				},
				{
					name:          "filter-regex-contains",
					query:         `{job="fake"} | traceID=~".*5.*"`,
					expectedLines: []string{"lineB"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "traceID", "456", "user", "b").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "456", "user", "b")),
					},
				},
				{
					name:          "filter-regex-complex",
					query:         `{job="fake"} | traceID=~"^[0-9]2.*"`,
					expectedLines: []string{"lineA", "lineD"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "traceID", "123", "user", "a").String(),
						labels.FromStrings("job", "fake", "traceID", "123", "user", "d").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123", "user", "a")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123", "user", "d")),
					},
				},
				{
					name:          "multiple-filters",
					query:         `{job="fake"} | traceID="123" | user="d"`,
					expectedLines: []string{"lineD"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "traceID", "123", "user", "d").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "123", "user", "d")),
					},
				},
				{
					name:          "keep",
					query:         `{job="fake"} | keep job, user`,
					expectedLines: []string{"lineA", "lineB", "lineC", "lineD"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "user", "a").String(),
						labels.FromStrings("job", "fake", "user", "b").String(),
						labels.FromStrings("job", "fake", "user", "c").String(),
						labels.FromStrings("job", "fake", "user", "d").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "a")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "b")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "c")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "d")),
					},
				},
				{
					name:          "keep-filter",
					query:         `{job="fake"} | keep job, user="b"`,
					expectedLines: []string{"lineA", "lineB", "lineC", "lineD"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake").String(),
						labels.FromStrings("job", "fake", "user", "b").String(),
						labels.FromStrings("job", "fake").String(),
						labels.FromStrings("job", "fake").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "b")),
					},
				},
				{
					name:          "drop",
					query:         `{job="fake"} | drop traceID`,
					expectedLines: []string{"lineA", "lineB", "lineC", "lineD"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "user", "a").String(),
						labels.FromStrings("job", "fake", "user", "b").String(),
						labels.FromStrings("job", "fake", "user", "c").String(),
						labels.FromStrings("job", "fake", "user", "d").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "a")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "b")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "c")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "d")),
					},
				},
				{
					name:          "drop-filter",
					query:         `{job="fake"} | drop traceID="123"`,
					expectedLines: []string{"lineA", "lineB", "lineC", "lineD"},
					expectedStreams: []string{
						labels.FromStrings("job", "fake", "user", "a").String(),
						labels.FromStrings("job", "fake", "traceID", "456", "user", "b").String(),
						labels.FromStrings("job", "fake", "traceID", "789", "user", "c").String(),
						labels.FromStrings("job", "fake", "user", "d").String(),
					},
					expectedStructuredMetadata: [][]logproto.LabelAdapter{
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "a")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "456", "user", "b")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("traceID", "789", "user", "c")),
						logproto.FromLabelsToLabelAdapters(labels.FromStrings("user", "d")),
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Run("log", func(t *testing.T) {
						expr, err := syntax.ParseLogSelector(tc.query, true)
						require.NoError(t, err)

						pipeline, err := expr.Pipeline()
						require.NoError(t, err)

						// We will run the test twice so the iterator will be created twice.
						// This is to ensure that the iterator is correctly closed.
						for i := 0; i < 2; i++ {
							sts, ctx := stats.NewContext(context.Background())
							it, err := chk.Iterator(ctx, time.Unix(0, 0), time.Unix(0, math.MaxInt64), logproto.FORWARD, pipeline.ForStream(streamLabels))
							require.NoError(t, err)

							var lines []string
							var streams []string
							var structuredMetadata [][]logproto.LabelAdapter
							for it.Next() {
								require.NoError(t, it.Err())
								e := it.At()
								lines = append(lines, e.Line)
								streams = append(streams, it.Labels())

								if len(e.StructuredMetadata) > 0 {
									structuredMetadata = append(structuredMetadata, e.StructuredMetadata)
								}
								require.Empty(t, e.Parsed)
							}
							assert.ElementsMatch(t, tc.expectedLines, lines)
							assert.ElementsMatch(t, tc.expectedStreams, streams)
							assert.ElementsMatch(t, tc.expectedStructuredMetadata, structuredMetadata)

							resultStats := sts.Result(0, 0, len(lines))
							require.Equal(t, int64(expectedBytes), resultStats.Summary.TotalBytesProcessed)
							require.Equal(t, int64(expectedStructuredMetadataBytes), resultStats.Summary.TotalStructuredMetadataBytesProcessed)
						}
					})

					t.Run("metric", func(t *testing.T) {
						query := fmt.Sprintf(`count_over_time(%s [1d])`, tc.query)
						expr, err := syntax.ParseSampleExpr(query)
						require.NoError(t, err)

						extractor, err := expr.Extractor()
						require.NoError(t, err)

						// We will run the test twice so the iterator will be created twice.
						// This is to ensure that the iterator is correctly closed.
						for i := 0; i < 2; i++ {
							sts, ctx := stats.NewContext(context.Background())

							it := chk.SampleIterator(
								ctx,
								time.Unix(0, 0),
								time.Unix(0, math.MaxInt64),
								extractor.ForStream(streamLabels))

							var sumValues int
							var streams []string
							for it.Next() {
								require.NoError(t, it.Err())
								e := it.At()
								sumValues += int(e.Value)
								streams = append(streams, it.Labels())
							}
							require.Equal(t, len(tc.expectedLines), sumValues)
							assert.ElementsMatch(t, tc.expectedStreams, streams)

							resultStats := sts.Result(0, 0, 0)
							require.Equal(t, int64(expectedBytes), resultStats.Summary.TotalBytesProcessed)
							require.Equal(t, int64(expectedStructuredMetadataBytes), resultStats.Summary.TotalStructuredMetadataBytesProcessed)
						}
					})
				})
			}
		})
	}
}

func TestDecodeChunkIncorrectBlockOffset(t *testing.T) {
	// use small block size to build multiple blocks in the test chunk
	blockSize := 10

	for _, format := range allPossibleFormats {
		t.Run(fmt.Sprintf("chunkFormat:%v headBlockFmt:%v", format.chunkFormat, format.headBlockFmt), func(t *testing.T) {
			for incorrectOffsetBlockNum := 0; incorrectOffsetBlockNum < 3; incorrectOffsetBlockNum++ {
				t.Run(fmt.Sprintf("inorrect offset block: %d", incorrectOffsetBlockNum), func(t *testing.T) {
					chk := NewMemChunk(format.chunkFormat, compression.None, format.headBlockFmt, blockSize, testTargetSize)
					ts := time.Now().Unix()
					for i := 0; i < 3; i++ {
						dup, err := chk.Append(&logproto.Entry{
							Timestamp: time.Now(),
							Line:      fmt.Sprintf("%d-%d", ts, i),
							StructuredMetadata: []logproto.LabelAdapter{
								{Name: "foo", Value: fmt.Sprintf("%d-%d", ts, i)},
							},
						})
						require.NoError(t, err)
						require.False(t, dup)
					}

					require.Len(t, chk.blocks, 3)

					b, err := chk.Bytes()
					require.NoError(t, err)

					metasOffset := binary.BigEndian.Uint64(b[len(b)-8:])

					w := bytes.NewBuffer(nil)
					eb := EncodeBufferPool.Get().(*encbuf)
					defer EncodeBufferPool.Put(eb)

					crc32Hash := crc32HashPool.Get().(hash.Hash32)
					defer crc32HashPool.Put(crc32Hash)

					crc32Hash.Reset()
					eb.reset()

					// BEGIN - code copied from writeTo func starting from encoding of block metas to change offset of a block
					eb.putUvarint(len(chk.blocks))

					for i, b := range chk.blocks {
						eb.putUvarint(b.numEntries)
						eb.putVarint64(b.mint)
						eb.putVarint64(b.maxt)
						// change offset of one block
						blockOffset := b.offset
						if i == incorrectOffsetBlockNum {
							blockOffset += 5
						}
						eb.putUvarint(blockOffset)
						if chk.format >= ChunkFormatV3 {
							eb.putUvarint(b.uncompressedSize)
						}
						eb.putUvarint(len(b.b))
					}
					metasLen := len(eb.get())
					eb.putHash(crc32Hash)

					_, err = w.Write(eb.get())
					require.NoError(t, err)

					if chk.format >= ChunkFormatV4 {
						// Write structured metadata offset and length
						eb.reset()

						eb.putBE64int(int(binary.BigEndian.Uint64(b[len(b)-32:])))
						eb.putBE64int(int(binary.BigEndian.Uint64(b[len(b)-24:])))
						_, err = w.Write(eb.get())
						require.NoError(t, err)
					}

					// Write the metasOffset.
					eb.reset()
					if chk.format >= ChunkFormatV4 {
						eb.putBE64int(metasLen)
					}
					eb.putBE64int(int(metasOffset))
					_, err = w.Write(eb.get())
					require.NoError(t, err)
					// END - code copied from writeTo func

					// build chunk using pre-block meta section + rewritten remainder of the chunk with incorrect offset for a block
					chkWithIncorrectOffset := make([]byte, int(metasOffset)+w.Len())
					copy(chkWithIncorrectOffset, b[:metasOffset])
					copy(chkWithIncorrectOffset[metasOffset:], w.Bytes())

					// decoding the problematic chunk should succeed
					decodedChkWithIncorrectOffset, err := newByteChunk(chkWithIncorrectOffset, blockSize, testTargetSize, false)
					require.NoError(t, err)

					require.Len(t, decodedChkWithIncorrectOffset.blocks, len(chk.blocks))

					// both chunks should have same log lines
					origChunkItr, err := chk.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.Labels{}))
					require.NoError(t, err)

					corruptChunkItr, err := decodedChkWithIncorrectOffset.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.Labels{}))
					require.NoError(t, err)

					numEntriesFound := 0
					for origChunkItr.Next() {
						numEntriesFound++
						require.True(t, corruptChunkItr.Next())
						require.Equal(t, origChunkItr.At(), corruptChunkItr.At())
					}

					require.False(t, corruptChunkItr.Next())
					require.Equal(t, 3, numEntriesFound)
				})
			}
		})
	}
}

func TestChunk_reorder(t *testing.T) {
	t.Run("data already ordered", func(t *testing.T) {
		var expectedEntries []logproto.Entry
		c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, testTargetSize)
		for i := 1; i <= 10; i++ {
			entry := logprotoEntry(int64(i), fmt.Sprintf("test-%d", i))
			dup, err := c.Append(entry)
			assert.False(t, dup)
			assert.NoError(t, err)
			if i%2 == 0 {
				require.NoError(t, c.cut())
			}
			expectedEntries = append(expectedEntries, *entry)
		}

		// the chunk should have same number of blocks before and after closing it
		require.Len(t, c.blocks, 5)
		require.NoError(t, c.Close())
		require.Len(t, c.blocks, 5)

		actualEntries := readAllChunkEntries(t, c)
		require.Equal(t, expectedEntries, actualEntries)
	})

	t.Run("overlapping blocks require reordering", func(t *testing.T) {
		var expectedEntries []logproto.Entry
		c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, testBlockSize, testTargetSize)
		appendEntry := func(ts int64) {
			entry := logprotoEntry(ts, fmt.Sprintf("test-%d", ts))
			dup, err := c.Append(entry)
			require.False(t, dup)
			require.NoError(t, err)
			expectedEntries = append(expectedEntries, *entry)
		}
		appendEntry(1)
		appendEntry(5)
		require.NoError(t, c.cut())

		appendEntry(3)
		appendEntry(7)
		require.NoError(t, c.cut())

		appendEntry(6)
		appendEntry(9)
		require.NoError(t, c.cut())

		require.Len(t, c.blocks, 3)
		// Closing the chunk should reorder the entries which should also
		// reduce the blocks to a single block while reordering since
		// a single block has enough capacity to hold all the entries
		require.NoError(t, c.Close())
		require.Len(t, c.blocks, 1)

		actualEntries := readAllChunkEntries(t, c)
		slices.SortFunc(expectedEntries, func(a, b logproto.Entry) int {
			if a.Timestamp.Before(b.Timestamp) {
				return -1
			} else if a.Timestamp.After(b.Timestamp) {
				return 1
			}

			return 0
		})
		require.Equal(t, expectedEntries, actualEntries)
	})
}

func readAllChunkEntries(t *testing.T, c *MemChunk) []logproto.Entry {
	from, to := c.Bounds()
	itr, err := c.Iterator(context.Background(), from, to.Add(time.Millisecond), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.Labels{}))
	require.NoError(t, err)

	var allEntries []logproto.Entry
	for itr.Next() {
		allEntries = append(allEntries, itr.At())
	}

	return allEntries
}

func BenchmarkChunkRewrite(b *testing.B) {
	enc := compression.Snappy
	for _, format := range allPossibleFormats {
		chunkfmt, headfmt := format.chunkFormat, format.headBlockFmt
		b.Run(fmt.Sprintf("%v", format), func(b *testing.B) {
			c := NewMemChunk(chunkfmt, enc, headfmt, testBlockSize, testTargetSize)
			_ = fillChunk(c)

			b.ResetTimer()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				newChunk, err := c.Rewrite(nil)
				require.NoError(b, err)

				o, err := c.Bytes()
				require.NoError(b, err)

				n, err := newChunk.Bytes()
				require.NoError(b, err)

				require.Equal(b, o, n)
			}
		})
	}
}
