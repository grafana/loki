package chunkbuilder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/testutils"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

// headStart is the start of the head in most indexer tests.
var headStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// The tables of base, 2024-01-01, and of the two days after it.
const (
	table0 = "index_19723"
	table1 = "index_19724"
	table2 = "index_19725"
)

func TestIndexer_ShipsOneFilePerDailyTableWithEveryTenant(t *testing.T) {
	ix, objects, m := newTestIndexer(t, testSchemaConfig("2020-10-24:v13"))
	ix.head.reset(headStart)

	a := labels.FromStrings("app", "a")
	b := labels.FromStrings("app", "b")
	// Chunks of two tenants on two days, and one across midnight.
	ix.head.append("tenant-a", a, 1, testMeta(1, base, base.Add(time.Hour)))
	ix.head.append("tenant-b", b, 2, testMeta(2, base.Add(2*time.Hour), base.Add(3*time.Hour)))
	ix.head.append("tenant-a", a, 1, testMeta(3, base.Add(23*time.Hour), base.Add(25*time.Hour)))
	ix.head.append("tenant-b", b, 2, testMeta(4, base.Add(26*time.Hour), base.Add(27*time.Hour)))
	require.Equal(t, float64(4), testutil.ToFloat64(m.tsdbHeadChunks))

	keys, err := ix.rotate(context.Background(), headStart.Add(time.Minute), true)
	require.NoError(t, err)
	require.Equal(t, []string{
		shippedObjectKey(table0, headStart, "chunk-builder-3"),
		shippedObjectKey(table1, headStart, "chunk-builder-3"),
	}, keys)
	require.Equal(t, map[string][]shippedSeries{
		keys[0]: {
			{labels: `{__loki_tenant__="tenant-a", app="a"}`, fp: 1, chunks: []index.ChunkMeta{testMeta(1, base, base.Add(time.Hour)), testMeta(3, base.Add(23*time.Hour), base.Add(25*time.Hour))}},
			{labels: `{__loki_tenant__="tenant-b", app="b"}`, fp: 2, chunks: []index.ChunkMeta{testMeta(2, base.Add(2*time.Hour), base.Add(3*time.Hour))}},
		},
		keys[1]: {
			// The chunk across midnight is in both tables, as ingesters index it.
			{labels: `{__loki_tenant__="tenant-a", app="a"}`, fp: 1, chunks: []index.ChunkMeta{testMeta(3, base.Add(23*time.Hour), base.Add(25*time.Hour))}},
			{labels: `{__loki_tenant__="tenant-b", app="b"}`, fp: 2, chunks: []index.ChunkMeta{testMeta(4, base.Add(26*time.Hour), base.Add(27*time.Hour))}},
		},
	}, readShipped(t, objects))

	require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbHeadRotations))
	require.Equal(t, float64(2), testutil.ToFloat64(m.tsdbShippedFiles))
	require.Zero(t, testutil.ToFloat64(m.tsdbHeadChunks))
	require.Zero(t, testutil.ToFloat64(m.tsdbPendingChunks))
	require.Zero(t, testutil.ToFloat64(m.tsdbShipFailures))
	require.NotZero(t, testutil.ToFloat64(m.tsdbLastShipped))
	var size int
	for _, key := range keys {
		size += len(getObject(t, objects, key))
	}
	require.Equal(t, float64(size), testutil.ToFloat64(m.tsdbShippedBytes))
}

// TestIndexer_ShipsBelowTheIndexPathPrefixOfEachPeriod checks that each file
// goes to the live index of its table's schema period, as the ingester's index
// shipper uploads it, so the compactor and queriers find it.
func TestIndexer_ShipsBelowTheIndexPathPrefixOfEachPeriod(t *testing.T) {
	schemaCfg := testSchemaConfig("2020-10-24:v13", "2024-01-02:v14")
	schemaCfg.Configs[1].IndexTables.PathPrefix = "index-v14/"
	ix, objects, _ := newTestIndexer(t, schemaCfg)
	ix.head.reset(headStart)

	a := labels.FromStrings("app", "a")
	ix.head.append("tenant", a, 1, testMeta(1, base, base.Add(time.Hour)))
	ix.head.append("tenant", a, 1, testMeta(2, base.Add(25*time.Hour), base.Add(26*time.Hour)))

	keys, err := ix.rotate(context.Background(), headStart.Add(time.Minute), true)
	require.NoError(t, err)
	name := fmt.Sprintf("%d-chunk-builder-3.tsdb.gz", headStart.Unix())
	require.Equal(t, []string{"index/" + table0 + "/" + name, "index-v14/" + table1 + "/" + name}, keys)
	for _, key := range keys {
		require.NotEmpty(t, getObject(t, objects, key))
	}
}

// TestIndexer_MarksAHeadShippedOnceAllItsFilesShipped checks that the shipped
// generation, which makes the refs of a head durable, moves only once every
// file of the head is uploaded, and in the order of the generations.
func TestIndexer_MarksAHeadShippedOnceAllItsFilesShipped(t *testing.T) {
	objects := newFlakyObjectClient()
	ix, _ := newTestIndexerWithClient(t, testSchemaConfig("2020-10-24:v13"), objects)
	ix.head.reset(headStart)
	ctx := context.Background()
	a := labels.FromStrings("app", "a")

	require.Equal(t, uint64(1), ix.head.append("tenant", a, 1, testMeta(1, base, base)))
	require.Equal(t, uint64(1), ix.head.append("tenant", a, 1, testMeta(2, base.Add(25*time.Hour), base.Add(25*time.Hour))))
	require.Zero(t, ix.shipped.Load())

	objects.failKeysWith(table1)
	_, err := ix.rotate(ctx, headStart.Add(time.Minute), true)
	require.Error(t, err)
	require.Zero(t, ix.shipped.Load(), "one file of the head shipped, the other did not")
	require.Equal(t, uint64(2), ix.head.append("tenant", a, 1, testMeta(3, base, base)), "the next head has the next generation")

	objects.failKeysWith("")
	_, err = ix.rotate(ctx, headStart.Add(2*time.Minute), false)
	require.NoError(t, err)
	require.Equal(t, uint64(1), ix.shipped.Load(), "the failed file shipped, so head 1 did")

	_, err = ix.rotate(ctx, headStart.Add(3*time.Minute), true)
	require.NoError(t, err)
	require.Equal(t, uint64(2), ix.shipped.Load())
}

func TestIndexer_NamesFilesAsIngesters(t *testing.T) {
	ix, _, _ := newTestIndexer(t, testSchemaConfig("2020-10-24:v13"))
	ix.head.reset(headStart)
	ctx := context.Background()

	ix.head.append("tenant", labels.FromStrings("app", "a"), 1, testMeta(1, base, base))
	keys, err := ix.rotate(ctx, headStart, true)
	require.NoError(t, err)
	// The name has the start of the head in seconds and the node name, as the
	// multi-tenant files of ingesters.
	require.Equal(t, []string{"index/index_19723/1767225600-chunk-builder-3.tsdb.gz"}, keys)
	id := tsdb.MultitenantTSDBIdentifier{NodeName: "chunk-builder-3", Ts: headStart}
	require.Equal(t, "index/"+table0+"/"+id.Name()+".gz", keys[0])

	// A rotation in the same second starts the next head a second later, so
	// the names never repeat.
	ix.head.append("tenant", labels.FromStrings("app", "a"), 1, testMeta(2, base, base))
	keys, err = ix.rotate(ctx, headStart, true)
	require.NoError(t, err)
	require.Equal(t, []string{"index/index_19723/1767225601-chunk-builder-3.tsdb.gz"}, keys)
}

func TestShipper_UploadsABodyThatCanSeek(t *testing.T) {
	objects := newFlakyObjectClient()
	ix, _ := newTestIndexerWithClient(t, testSchemaConfig("2020-10-24:v13"), objects)
	ix.head.reset(headStart)
	ix.head.append("tenant", labels.FromStrings("app", "a"), 1, testMeta(1, base, base))

	keys, err := ix.rotate(context.Background(), headStart.Add(time.Minute), true)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	// The S3 client retries an upload only if its body can seek.
	require.Zero(t, objects.unseekableBodies(), "every shipped upload has a body that can seek")
}

// TestShipper_FailsAnUploadThatStalls checks that an upload that stalls fails
// once the flush op timeout passes, so the next check tries again instead of
// waiting for it forever.
func TestShipper_FailsAnUploadThatStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		objects := newFlakyObjectClient()
		ix, m := newTestIndexerWithClient(t, testSchemaConfig("2020-10-24:v13"), objects)
		start := time.Now()
		ix.head.reset(start)
		ix.head.append("tenant", labels.FromStrings("app", "a"), 1, testMeta(1, base, base))

		objects.stallNext(1)
		_, err := ix.rotate(context.Background(), start.Add(time.Minute), true)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, testBuilderConfig(t).FlushOpTimeout, time.Since(start), "the upload fails once the flush op timeout passes")
		require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbShipFailures))
		require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbPendingChunks))

		keys, err := ix.rotate(context.Background(), time.Now(), false)
		require.NoError(t, err)
		require.Equal(t, []string{shippedObjectKey(table0, start, "chunk-builder-3")}, keys, "the next check ships the rotated head")
	})
}

func TestIndexer_ShipsNothingForAnEmptyHead(t *testing.T) {
	ix, objects, m := newTestIndexer(t, testSchemaConfig("2020-10-24:v13"))
	ix.head.reset(headStart)

	keys, err := ix.rotate(context.Background(), headStart.Add(time.Minute), true)
	require.NoError(t, err)
	require.Empty(t, keys)
	require.Empty(t, readShipped(t, objects))
	require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbHeadRotations))
	require.NotZero(t, testutil.ToFloat64(m.tsdbLastShipped))
}

func TestIndexer_RotatesOnTheWallClockPeriod(t *testing.T) {
	ix, _, _ := newTestIndexer(t, testSchemaConfig("2020-10-24:v13"))
	// The head started in the middle of a period, as the first head after a
	// start does.
	start := headStart.Add(14*time.Minute + 30*time.Second)
	for _, tc := range []struct {
		now time.Time
		due bool
	}{
		{now: start, due: false},
		{now: headStart.Add(15*time.Minute - time.Nanosecond), due: false},
		// As ingesters, at the first period boundary after the start.
		{now: headStart.Add(15 * time.Minute), due: true},
		{now: headStart.Add(time.Hour), due: true},
	} {
		t.Run(tc.now.Format(time.TimeOnly), func(t *testing.T) {
			ix.head.reset(start)
			require.Equal(t, tc.due, ix.due(tc.now))
		})
	}
}

func TestIndexer_LoopRotatesEveryPeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ix, objects, m := newTestIndexer(t, testSchemaConfig("2020-10-24:v13"))
		// The bubble's clock starts at 2000-01-01T00:00:00Z, a period boundary.
		start := time.Now()
		ix.head.reset(start)
		ix.head.append("tenant", labels.FromStrings("app", "a"), 1, testMeta(1, base, base))

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			ix.loop(ctx)
		}()

		// The loop checks every minute, and rotates at the end of the period.
		time.Sleep(14*time.Minute + 30*time.Second)
		synctest.Wait()
		require.Zero(t, testutil.ToFloat64(m.tsdbHeadRotations))
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbHeadRotations))
		require.Equal(t, []string{shippedObjectKey(table0, start, "chunk-builder-3")}, sortedKeys(readShipped(t, objects)))

		cancel()
		<-done
	})
}

func TestIndexer_ShipsAFailedRotationBeforeRotatingAgain(t *testing.T) {
	objects := newFlakyObjectClient()
	ix, m := newTestIndexerWithClient(t, testSchemaConfig("2020-10-24:v13"), objects)
	ix.head.reset(headStart)
	ctx := context.Background()
	a := labels.FromStrings("app", "a")

	// The file of the second table fails to upload.
	objects.failKeysWith(table1)
	ix.head.append("tenant", a, 1, testMeta(1, base, base))
	ix.head.append("tenant", a, 1, testMeta(2, base.Add(24*time.Hour), base.Add(24*time.Hour)))
	first := headStart.Add(time.Minute)
	keys, err := ix.rotate(ctx, first, true)
	require.ErrorContains(t, err, "failed to ship the rotated head")
	require.Equal(t, []string{shippedObjectKey(table0, headStart, "chunk-builder-3")}, keys)
	require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbHeadRotations))
	require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbShipFailures))
	require.Equal(t, float64(2), testutil.ToFloat64(m.tsdbPendingChunks))

	// While the earlier rotation fails, the head does not rotate again, even
	// when forced, and keeps the chunks that arrive.
	ix.head.append("tenant", a, 1, testMeta(3, base, base))
	keys, err = ix.rotate(ctx, headStart.Add(2*time.Minute), true)
	require.ErrorContains(t, err, "failed to ship the head of an earlier rotation")
	require.Empty(t, keys)
	require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbHeadRotations))
	require.Equal(t, float64(2), testutil.ToFloat64(m.tsdbShipFailures))
	require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbHeadChunks))

	// The next check ships only the file that failed, without rotating, since
	// no new period started.
	objects.failKeysWith("")
	keys, err = ix.rotate(ctx, headStart.Add(3*time.Minute), false)
	require.NoError(t, err)
	require.Equal(t, []string{shippedObjectKey(table1, headStart, "chunk-builder-3")}, keys)
	require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbHeadRotations))
	require.Zero(t, testutil.ToFloat64(m.tsdbPendingChunks))
	require.Equal(t, float64(1), testutil.ToFloat64(m.tsdbHeadChunks))
	require.Equal(t, 1, objects.puts(shippedObjectKey(table0, headStart, "chunk-builder-3")), "a shipped file is not uploaded again")

	// The next period rotates the chunk that arrived meanwhile.
	keys, err = ix.rotate(ctx, headStart.Add(15*time.Minute), false)
	require.NoError(t, err)
	require.Equal(t, []string{shippedObjectKey(table0, first, "chunk-builder-3")}, keys)
	require.Equal(t, map[string][]shippedSeries{
		shippedObjectKey(table0, headStart, "chunk-builder-3"): {{labels: `{__loki_tenant__="tenant", app="a"}`, fp: 1, chunks: []index.ChunkMeta{testMeta(1, base, base)}}},
		shippedObjectKey(table1, headStart, "chunk-builder-3"): {{labels: `{__loki_tenant__="tenant", app="a"}`, fp: 1, chunks: []index.ChunkMeta{testMeta(2, base.Add(24*time.Hour), base.Add(24*time.Hour))}}},
		shippedObjectKey(table0, first, "chunk-builder-3"):     {{labels: `{__loki_tenant__="tenant", app="a"}`, fp: 1, chunks: []index.ChunkMeta{testMeta(3, base, base)}}},
	}, readShipped(t, objects.InMemoryObjectClient))
}

func TestIndexer_DiscardsTheHeadAndThePendingHead(t *testing.T) {
	objects := newFlakyObjectClient()
	ix, m := newTestIndexerWithClient(t, testSchemaConfig("2020-10-24:v13"), objects)
	ix.head.reset(headStart)
	a := labels.FromStrings("app", "a")

	objects.failKeysWith(table0)
	ix.head.append("tenant", a, 1, testMeta(1, base, base))
	_, err := ix.rotate(context.Background(), headStart.Add(time.Minute), true)
	require.Error(t, err)
	ix.head.append("tenant", a, 1, testMeta(2, base, base))

	head, pending := ix.discard()
	require.Equal(t, 1, head)
	require.Equal(t, 1, pending)
	require.Zero(t, testutil.ToFloat64(m.tsdbHeadChunks))
	require.Zero(t, testutil.ToFloat64(m.tsdbPendingChunks))

	objects.failKeysWith("")
	keys, err := ix.rotate(context.Background(), headStart.Add(2*time.Minute), true)
	require.NoError(t, err)
	require.Empty(t, keys, "nothing is left to ship")
	require.Empty(t, readShipped(t, objects.InMemoryObjectClient))
}

// TestIndexer_ShipsEveryChunkOnceWhileAppendsAndRotationsRun checks, with
// -race, that a rotation cuts the head between two appends: every chunk is
// in exactly one shipped file.
func TestIndexer_ShipsEveryChunkOnceWhileAppendsAndRotationsRun(t *testing.T) {
	ix, objects, _ := newTestIndexer(t, testSchemaConfig("2020-10-24:v13"))
	ix.head.reset(headStart)
	ctx := context.Background()

	const appenders, chunksPerAppender = 8, 500
	var wg sync.WaitGroup
	for p := range appenders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ls := labels.FromStrings("app", fmt.Sprintf("app-%d", p))
			for i := range chunksPerAppender {
				ix.head.append("tenant", ls, model.Fingerprint(p), testMeta(uint32(p*chunksPerAppender+i), base, base.Add(time.Hour)))
			}
		}()
	}
	stopRotations := make(chan struct{})
	rotations := make(chan error)
	go func() {
		now := headStart
		for {
			select {
			case <-stopRotations:
				close(rotations)
				return
			default:
				now = now.Add(time.Second)
				if _, err := ix.rotate(ctx, now, true); err != nil {
					rotations <- err
				}
			}
		}
	}()
	wg.Wait()
	close(stopRotations)
	for err := range rotations {
		require.NoError(t, err)
	}
	_, err := ix.rotate(ctx, headStart.Add(time.Hour), true)
	require.NoError(t, err)

	seen := map[uint32]int{}
	for _, series := range readShipped(t, objects) {
		for _, s := range series {
			for _, chk := range s.chunks {
				seen[chk.Checksum]++
			}
		}
	}
	require.Len(t, seen, appenders*chunksPerAppender)
	for checksum, n := range seen {
		require.Equal(t, 1, n, "chunk %d is shipped once", checksum)
	}
}

// newTestIndexer returns the indexer of partition 3, which ships to an
// in-memory object store below the index path prefix.
func newTestIndexer(t *testing.T, schemaCfg config.SchemaConfig) (*indexer, *testutils.InMemoryObjectClient, *metrics) {
	t.Helper()
	objects := testutils.NewInMemoryObjectClient()
	ix, m := newTestIndexerWithClient(t, schemaCfg, objects)
	return ix, objects, m
}

// newTestIndexerWithClient returns the indexer of partition 3, which ships
// with objects below the index path prefix.
func newTestIndexerWithClient(t *testing.T, schemaCfg config.SchemaConfig, objects client.ObjectClient) (*indexer, *metrics) {
	t.Helper()
	clients := map[config.DayTime]client.ObjectClient{}
	for _, p := range schemaCfg.Configs {
		clients[p.From] = objects
	}
	m := newMetrics(prometheus.NewRegistry())
	ix, err := newIndexer(testBuilderConfig(t), schemaCfg, clients, "chunk-builder-3", m, log.NewNopLogger())
	require.NoError(t, err)
	return ix, m
}

// testMeta returns the index entry of a chunk from from to through with
// checksum.
func testMeta(checksum uint32, from, through time.Time) index.ChunkMeta {
	return index.ChunkMeta{
		Checksum: checksum,
		MinTime:  from.UnixMilli(),
		MaxTime:  through.UnixMilli(),
		KB:       checksum%7 + 1,
		Entries:  checksum%11 + 1,
	}
}

// shippedObjectKey returns the object key of the file of table from the head
// that started at start, on node.
func shippedObjectKey(table string, start time.Time, node string) string {
	return fmt.Sprintf("index/%s/%d-%s.tsdb.gz", table, start.Unix(), node)
}

// A shippedSeries is a series of a shipped file.
type shippedSeries struct {
	labels string
	fp     model.Fingerprint
	chunks []index.ChunkMeta
}

// readShipped returns the series of every shipped file in objects, by key, as a
// TSDB reader reads them, sorted by labels.
func readShipped(t *testing.T, objects *testutils.InMemoryObjectClient) map[string][]shippedSeries {
	t.Helper()
	files, _ := readShippedFiles(t, objects)
	return files
}

// readShippedFiles returns the series of every shipped file in objects and the
// TSDB format of each, by key.
func readShippedFiles(t *testing.T, objects *testutils.InMemoryObjectClient) (map[string][]shippedSeries, map[string]int) {
	t.Helper()
	stored, _, err := objects.List(context.Background(), "index/", "")
	require.NoError(t, err)
	files := map[string][]shippedSeries{}
	formats := map[string]int{}
	for _, obj := range stored {
		files[obj.Key], formats[obj.Key] = readShippedFile(t, objects, obj.Key)
	}
	return files, formats
}

// readShippedFile returns the series of the shipped file at key in objects,
// sorted by labels, and its TSDB format.
func readShippedFile(t *testing.T, objects client.ObjectClient, key string) ([]shippedSeries, int) {
	t.Helper()
	r, err := compression.GetReaderPool(compression.GZIP).GetReader(bytes.NewReader(getObject(t, objects, key)))
	require.NoError(t, err)
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	reader, err := index.NewByteSliceReader(index.RealByteSlice(data))
	require.NoError(t, err)

	var series []shippedSeries
	err = tsdb.NewTSDBIndex(reader).ForSeries(context.Background(), "", nil, 0, math.MaxInt64, func(ls labels.Labels, fp model.Fingerprint, chks []index.ChunkMeta) bool {
		series = append(series, shippedSeries{labels: ls.String(), fp: fp, chunks: append([]index.ChunkMeta(nil), chks...)})
		return false
	}, labels.MustNewMatcher(labels.MatchEqual, "", ""))
	require.NoError(t, err)
	sort.Slice(series, func(i, j int) bool { return series[i].labels < series[j].labels })
	return series, reader.Version()
}

func getObject(t *testing.T, objects client.ObjectClient, key string) []byte {
	t.Helper()
	r, _, err := objects.GetObject(context.Background(), key)
	require.NoError(t, err)
	defer r.Close()
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	return data
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// A flakyObjectClient is an in-memory object store that fails the uploads of
// keys that contain what failKeysWith sets, and stalls the number of uploads
// that stallNext sets until their context ends. It counts the uploads of each
// key, and the uploads whose body cannot seek.
type flakyObjectClient struct {
	*testutils.InMemoryObjectClient

	mtx        sync.Mutex
	failWith   string
	stalls     int
	putCount   map[string]int
	unseekable int
}

func newFlakyObjectClient() *flakyObjectClient {
	return &flakyObjectClient{InMemoryObjectClient: testutils.NewInMemoryObjectClient(), putCount: map[string]int{}}
}

func (c *flakyObjectClient) PutObject(ctx context.Context, key string, object io.Reader) error {
	c.mtx.Lock()
	fail := c.failWith != "" && strings.Contains(key, c.failWith)
	if _, ok := object.(io.Seeker); !ok {
		c.unseekable++
	}
	stall := c.stalls > 0
	if stall {
		c.stalls--
	}
	c.mtx.Unlock()
	if stall {
		<-ctx.Done()
		return ctx.Err()
	}
	if fail {
		return errors.New("injected upload failure")
	}
	if err := c.InMemoryObjectClient.PutObject(ctx, key, object); err != nil {
		return err
	}
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.putCount[key]++
	return nil
}

// failKeysWith fails the uploads of keys that contain s, or none if s is
// empty.
func (c *flakyObjectClient) failKeysWith(s string) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.failWith = s
}

// stallNext stalls the next n uploads until their context ends.
func (c *flakyObjectClient) stallNext(n int) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.stalls = n
}

func (c *flakyObjectClient) unseekableBodies() int {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	return c.unseekable
}

func (c *flakyObjectClient) puts(key string) int {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	return c.putCount[key]
}
