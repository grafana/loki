package chunkbuilder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/modules"
	"github.com/grafana/dskit/services"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	chunkclient "github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/testutils"
)

// A testNode is a chunk-builder of partition 0 on test storage. The test
// feeds its records through its consumer, as the partition reader does.
type testNode struct {
	t        *testing.T
	s        *Service
	consumer *consumer
	storage  *testStorage
	offsets  *fakeOffsets
}

func newTestNode(t *testing.T, cfg Config, storage *testStorage, offsets *fakeOffsets) *testNode {
	t.Helper()
	require.NoError(t, cfg.Validate())
	logger := log.NewNopLogger()
	m := newMetrics(prometheus.NewRegistry())
	writer, err := newPeriodWriter(storage.schemaCfg, storage.clients)
	require.NoError(t, err)
	run := ulid.Make().String()
	ix, err := newIndexer(cfg, storage.schemaCfg, storage.indexClients, "chunk-builder-0-"+run, m, logger)
	require.NoError(t, err)
	b := newBuilder(cfg, storage.schemaCfg, m, logger)
	f := newFlusher(cfg, b, writer, m, logger)
	b.enqueue = f.enqueue
	f.index = ix.head.append
	lifecycler, ringKV, err := newPartitionLifecycler(cfg, 0, prometheus.NewRegistry(), logger)
	require.NoError(t, err)
	ownership := newOwnershipService(0, newFakePartitionRing(nil), b, cfg.OwnedStreamsCheckInterval, logger)
	pos := newPosition(-1)
	store := newCheckpointStore(storage.checkpoints, cfg.CheckpointPathPrefix, cfg.Topic, 0)
	cp := newCheckpointer(store, b, f, ix, nil, pos, cfg.Topic, 0, run, int64(cfg.CheckpointMaxConsumedBytes), m, logger)
	pos.notify = cp.consumed

	n := &testNode{t: t, storage: storage, offsets: offsets}
	newReader := func() (services.Service, error) { return newFakeReader(), nil }
	newOffsets := func() (partitionOffsets, error) { return offsets, nil }
	n.s = newService(newReader, newOffsets, b, f, ix, cp, lifecycler, ownership, pos, cfg.FlushCheckPeriod, logger)
	n.s.shutdownMarkerPath = cfg.ShutdownMarkerPath
	n.s.ringKV, n.s.instanceID, n.s.partitionID = ringKV, cfg.InstanceID, 0
	c, err := newConsumerFactory(b, 2, pos, n.s.fail, m, logger)(nil, logger)
	require.NoError(t, err)
	n.consumer = c.(*consumer)
	return n
}

// feed consumes records from the next offset of the node to to, in batches
// of batch records, and calls each after every batch.
func (n *testNode) feed(records []partition.Record, to, batch int, each func()) {
	for from := int(n.s.pos.next.Load()); from < to; from += batch {
		n.consumer.consume(context.Background(), records[from:min(from+batch, to)], time.Now())
		each()
	}
}

// stopPrepared stops the node after prepare-shutdown, which flushes and
// checkpoints everything.
func (n *testNode) stopPrepared() {
	n.s.setPrepareShutdown()
	n.s.StopAsync()
	require.ErrorIs(n.t, n.s.AwaitTerminated(context.Background()), modules.ErrStopProcess)
}

// testRecords returns n records of 3 tenants of 4 streams each, a minute
// apart from 18:00 on, so the chunks span two daily tables.
func testRecords(t *testing.T, n int) []partition.Record {
	t.Helper()
	rng := rand.New(rand.NewPCG(1, 2))
	start := base.Add(18 * time.Hour)
	out := make([]partition.Record, 0, n)
	for i := range n {
		tenant := fmt.Sprintf("tenant-%d", i%3)
		ls := fmt.Sprintf(`{app="app-%d"}`, (i/3)%4)
		rec := toRecord(flatRecord(t, 0, tenant, ls, start.Add(time.Duration(i)*time.Minute), fmt.Sprintf("line %d %s", i, randomLine(rng, 80))))
		rec.Offset = int64(i)
		out = append(out, rec)
	}
	return out
}

// crashConfig returns a config whose chunks fill after a few dozen entries,
// so chunks are flushed and indexed between checkpoints.
func crashConfig(t *testing.T) Config {
	cfg := testConfig(t, 0)
	cfg.BlockSize = 512
	cfg.TargetChunkSize = 2048
	cfg.ShutdownMarkerPath = t.TempDir()
	return cfg
}

// entriesOf returns "<tenant> <labels> <line>" for every entry of records.
func entriesOf(t *testing.T, records []partition.Record) []string {
	t.Helper()
	decoder, err := kafka.NewDecoder()
	require.NoError(t, err)
	var out []string
	for i := range records {
		stream, ls, err := decode(decoder, &records[i])
		require.NoError(t, err)
		for _, e := range stream.Entries {
			out = append(out, records[i].TenantID+" "+ls.String()+" "+e.Line)
		}
	}
	return out
}

var (
	tenantLabel = regexp.MustCompile(`__loki_tenant__="([^"]*)"`)
	appLabel    = regexp.MustCompile(`app="([^"]*)"`)
)

// requireIndexedExactlyOnce checks the gates of crash safety on storage, once a
// node consumed records to the end and stopped after prepare-shutdown:
//   - the checkpoints form one lineage, and the last one holds every record
//     and no chunk;
//   - every staged file that a checkpoint lists exists, and only one lists
//     it;
//   - each chunk ref is in the listed files of each table once;
//   - the chunks that the refs point to hold every entry of records once.
//
// Staged files that no checkpoint lists are orphans, which are never
// published, so they do not count.
func requireIndexedExactlyOnce(t *testing.T, storage *testStorage, records []partition.Record) {
	t.Helper()
	ctx := context.Background()
	store := newCheckpointStore(storage.checkpoints, DefaultCheckpointPathPrefix, testTopic, 0)
	latest, err := store.latest(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(len(records)), latest.NextOffset)
	require.Zero(t, latest.Snapshot.Chunks, "the prepared stop flushed every chunk")

	staged := readStaged(t, storage.objects)
	listed := map[string]bool{}
	for seq := uint64(1); seq <= latest.Seq; seq++ {
		cp, err := store.read(ctx, seq)
		require.NoError(t, err, "the lineage has every sequence number")
		for _, f := range cp.Staged {
			require.False(t, listed[f.Key], "only one checkpoint lists %s", f.Key)
			listed[f.Key] = true
			require.Contains(t, staged, f.Key, "a listed file exists")
			require.Equal(t, f.Table, strings.Split(strings.TrimPrefix(f.Key, DefaultTSDBStagingPathPrefix), "/")[0])
		}
	}

	type ref struct {
		tenant, app string
		fp          model.Fingerprint
		from        int64
		through     int64
		checksum    uint32
	}
	refs := map[ref]struct{}{}
	perTable := map[string]int{}
	for key := range listed {
		table := strings.Split(strings.TrimPrefix(key, DefaultTSDBStagingPathPrefix), "/")[0]
		for _, series := range staged[key] {
			r := ref{tenant: tenantLabel.FindStringSubmatch(series.labels)[1], app: appLabel.FindStringSubmatch(series.labels)[1], fp: series.fp}
			for _, meta := range series.chunks {
				r.from, r.through, r.checksum = meta.MinTime, meta.MaxTime, meta.Checksum
				refs[r] = struct{}{}
				perTable[fmt.Sprintf("%s %v", table, r)]++
			}
		}
	}
	for k, n := range perTable {
		require.Equal(t, 1, n, "the ref %s is listed %d times in its table", k, n)
	}

	var got []string
	for r := range refs {
		c := chunk.Chunk{ChunkRef: logproto.ChunkRef{UserID: r.tenant, Fingerprint: uint64(r.fp), From: model.Time(r.from), Through: model.Time(r.through), Checksum: r.checksum}}
		fetched, err := storage.clients[storage.schemaCfg.Configs[0].From].GetChunks(ctx, []chunk.Chunk{c})
		require.NoError(t, err, "a listed ref points to an uploaded chunk")
		require.Len(t, fetched, 1)
		for _, e := range chunkEntries(t, fetched[0]) {
			got = append(got, fmt.Sprintf(`%s {app="%s"} %s`, r.tenant, r.app, e.Line))
		}
	}
	require.ElementsMatch(t, entriesOf(t, records), got, "every entry is indexed exactly once")
}

// A crashPoint captures the storage at the n-th time that an event happens,
// as a crash then leaves it.
type crashPoint struct {
	event string
	n     int

	mtx     sync.Mutex
	seen    int
	storage *testStorage
	offsets *fakeOffsets
	from    *testStorage
	kafka   *fakeOffsets
}

func (p *crashPoint) happened(event string) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	if event != p.event || p.storage != nil {
		return
	}
	p.seen++
	if p.seen == p.n {
		p.storage = cloneStorage(p.from)
		p.offsets = cloneOffsets(p.kafka)
	}
}

// cloneStorage returns a copy of st.
func cloneStorage(st *testStorage) *testStorage {
	ctx := context.Background()
	objects := testutils.NewInMemoryObjectClient()
	all, _, err := st.objects.List(ctx, "", "")
	if err != nil {
		panic(err)
	}
	for _, o := range all {
		r, _, err := st.objects.GetObject(ctx, o.Key)
		if err != nil {
			panic(err)
		}
		data, _ := io.ReadAll(r)
		_ = r.Close()
		_ = objects.PutObject(ctx, o.Key, bytes.NewReader(data))
	}
	checkpoints := objstore.NewInMemBucket()
	err = st.checkpoints.Iter(ctx, "", func(name string) error {
		r, err := st.checkpoints.Get(ctx, name)
		if err != nil {
			return err
		}
		defer r.Close()
		return checkpoints.Upload(ctx, name, r)
	}, objstore.WithRecursiveIter())
	if err != nil {
		panic(err)
	}
	return storageOn(st.schemaCfg, objects, checkpoints)
}

func cloneOffsets(o *fakeOffsets) *fakeOffsets {
	o.mtx.Lock()
	defer o.mtx.Unlock()
	c := newFakeOffsets(nil)
	c.committedOffset, c.start, c.end = o.committedOffset, o.start, o.end
	return c
}

// hookedObjectClient calls hook with "stage" after each upload of a staged
// file.
type hookedObjectClient struct {
	chunkclient.ObjectClient
	hook func(event string)
}

func (c hookedObjectClient) PutObject(ctx context.Context, key string, r io.Reader) error {
	if err := c.ObjectClient.PutObject(ctx, key, r); err != nil {
		return err
	}
	if strings.HasPrefix(key, DefaultTSDBStagingPathPrefix) {
		c.hook("stage")
	}
	return nil
}

// hookedBucket calls hook with "snapshot_part" after each upload of a part of
// a snapshot.
type hookedBucket struct {
	objstore.Bucket
	hook func(event string)
}

func (b hookedBucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	if err := b.Bucket.Upload(ctx, name, r, opts...); err != nil {
		return err
	}
	if strings.Contains(name, "/snapshots/") {
		b.hook("snapshot_part")
	}
	return nil
}

// TestCheckpointer_IndexesEveryOffsetOnceWhereverItCrashes is the crash safety
// gate. A chunk-builder consumes the records with a checkpoint every 96, and
// crashes between two steps of a checkpoint, or in the middle of one. Another
// one restores what the crash left and consumes the rest. Every offset must
// end up indexed exactly once, and no file outside a checkpoint counts.
func TestCheckpointer_IndexesEveryOffsetOnceWhereverItCrashes(t *testing.T) {
	defer func(size int) { snapshotPartSize = size }(snapshotPartSize)
	// Small parts, so a crash can land between two of them.
	snapshotPartSize = 4 << 10
	records := testRecords(t, 480)

	var points []*crashPoint
	for _, event := range []string{stepPendingStaged, stepCut, "stage", stepStaged, "snapshot_part", stepSnapshot, stepCommitted, stepOffsetCommit} {
		// The first checkpoints, and the last one of the first chunk-builder,
		// the one of its stop. The claim of the start is the first commit.
		for _, n := range []int{1, 2, 3, 5} {
			points = append(points, &crashPoint{event: event, n: n})
		}
	}
	for _, p := range points {
		t.Run(fmt.Sprintf("%s %d", p.event, p.n), func(t *testing.T) {
			cfg := crashConfig(t)
			original := newTestStorage(testSchemaConfig("2020-10-24:v13"))
			kafka := newFakeOffsets(nil)
			kafka.end = int64(len(records))
			p.from, p.kafka = original, kafka
			// The crash point watches the uploads of staged files and of
			// snapshot parts, and the steps of the checkpointer.
			watched := storageOn(original.schemaCfg, original.objects, hookedBucket{Bucket: original.checkpoints, hook: p.happened})
			for from, c := range watched.indexClients {
				watched.indexClients[from] = hookedObjectClient{ObjectClient: c, hook: p.happened}
			}
			first := newTestNode(t, cfg, watched, kafka)
			first.s.checkpointer.hook = p.happened
			ctx := testContext(t)
			require.NoError(t, services.StartAndAwaitRunning(ctx, first.s))
			consumed := 0
			first.feed(records, 400, 16, func() {
				consumed += 16
				if consumed%96 == 0 {
					require.NoError(t, first.s.checkpointer.checkpointOnce(ctx))
				}
			})
			require.NoError(t, services.StopAndAwaitTerminated(ctx, first.s))
			if p.storage == nil {
				t.Skipf("the first chunk-builder did not reach %s %d times", p.event, p.n)
			}

			second := newTestNode(t, cfg, p.storage, p.offsets)
			require.NoError(t, services.StartAndAwaitRunning(ctx, second.s))
			second.feed(records, len(records), 16, func() {})
			second.stopPrepared()

			requireIndexedExactlyOnce(t, p.storage, records)
		})
	}
}

// TestCheckpointer_OnlyOneLineageAdvances is the fencing gate. Two
// chunk-builders consume one partition, as in a bad rollout: the second one
// starts while the first one runs. Only one lineage of checkpoints advances,
// the first one stops at its next checkpoint, and every offset is indexed
// once.
func TestCheckpointer_OnlyOneLineageAdvances(t *testing.T) {
	ctx := testContext(t)
	records := testRecords(t, 480)
	cfg := crashConfig(t)
	storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
	kafka := newFakeOffsets(nil)
	kafka.end = int64(len(records))

	first := newTestNode(t, cfg, storage, kafka)
	require.NoError(t, services.StartAndAwaitRunning(ctx, first.s))
	first.feed(records, 192, 16, func() {})
	require.NoError(t, first.s.checkpointer.checkpointOnce(ctx))
	require.Equal(t, uint64(2), first.s.checkpointer.last.Seq)

	// The second one claims the checkpoints, and restores the first one's.
	second := newTestNode(t, cfg, storage, kafka)
	require.NoError(t, services.StartAndAwaitRunning(ctx, second.s))
	require.Equal(t, int64(192), second.s.pos.next.Load())

	// The first one goes on, and its next checkpoint fails.
	first.feed(records, 288, 16, func() {})
	require.ErrorIs(t, first.s.checkpointer.checkpointOnce(ctx), errFenced)
	first.s.fail(first.s.checkpointer.fenced)
	require.ErrorIs(t, first.s.AwaitTerminated(ctx), errFenced)
	require.NotContains(t, kafka.commitsSoFar(), int64(287), "a fenced chunk-builder never commits")

	second.feed(records, len(records), 16, func() {})
	second.stopPrepared()

	requireIndexedExactlyOnce(t, storage, records)
	store := newCheckpointStore(storage.checkpoints, DefaultCheckpointPathPrefix, testTopic, 0)
	latest, err := store.latest(ctx)
	require.NoError(t, err)
	for seq := uint64(3); seq <= latest.Seq; seq++ {
		cp, err := store.read(ctx, seq)
		require.NoError(t, err)
		require.Equal(t, second.s.checkpointer.run, cp.Run, "only the second lineage advances after its claim")
	}
}

// newCheckpointTestNode returns a started node on new storage, whose
// checkpoint bucket is bkt if not nil, and 480 records to feed it.
func newCheckpointTestNode(t *testing.T, cfg Config, bkt objstore.Bucket) (*testNode, []partition.Record) {
	t.Helper()
	storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
	if bkt != nil {
		storage.checkpoints = bkt
	}
	records := testRecords(t, 480)
	kafka := newFakeOffsets(nil)
	kafka.end = int64(len(records))
	n := newTestNode(t, cfg, storage, kafka)
	// The context of the start is the service's until it stops, so it must
	// not end with the test's timeout.
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), n.s))
	t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), n.s) })
	// The test checkpoints itself.
	n.s.stopCheckpoints()
	return n, records
}

func TestCheckpointer_ClaimsANewLineageAtTheStartOfThePartition(t *testing.T) {
	storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
	kafka := newFakeOffsets(nil)
	kafka.start, kafka.end = 17, 30
	n := newTestNode(t, testConfig(t, 0), storage, kafka)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, n.s))
	t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), n.s) })

	cp := n.s.checkpointer.last
	require.Equal(t, uint64(1), cp.Seq)
	require.Equal(t, int64(17), cp.NextOffset, "retention deleted the records before 17")
	require.Equal(t, int64(17), n.s.pos.next.Load())
	require.Equal(t, []int64{16}, kafka.commitsSoFar(), "the reader resumes after the consumer group's offset")
	require.Equal(t, float64(1), testutil.ToFloat64(n.s.builder.metrics.checkpoints))
}

func TestCheckpointer_CommitsTheOffsetAfterTheCheckpoint(t *testing.T) {
	n, records := newCheckpointTestNode(t, testConfig(t, 0), nil)
	ctx := testContext(t)
	cp := n.s.checkpointer
	n.feed(records, 40, 10, func() {})
	n.offsets.commitErr = errors.New("brokers unreachable")
	require.NoError(t, cp.checkpointOnce(ctx), "the commit is not the commit point")
	require.Equal(t, float64(1), testutil.ToFloat64(n.s.builder.metrics.offsetCommitFailures))
	require.Empty(t, n.offsets.commitsSoFar())

	// The next checkpoint commits again, although nothing came since.
	n.offsets.commitErr = nil
	seq := cp.last.Seq
	require.NoError(t, cp.checkpointOnce(ctx))
	require.Equal(t, seq, cp.last.Seq, "nothing came since, so there is no new checkpoint")
	require.Equal(t, []int64{39}, n.offsets.commitsSoFar())
	require.NoError(t, cp.checkpointOnce(ctx))
	require.Equal(t, []int64{39}, n.offsets.commitsSoFar(), "a committed offset is not committed again")

	n.feed(records, 50, 10, func() {})
	require.NoError(t, cp.checkpointOnce(ctx))
	require.Equal(t, []int64{39, 49}, n.offsets.commitsSoFar())
	require.Equal(t, float64(50), testutil.ToFloat64(n.s.builder.metrics.lastCheckpointOffset))
}

func TestCheckpointer_AnIdleChunkBuilderLearnsThatAnotherTookOver(t *testing.T) {
	ctx := testContext(t)
	records := testRecords(t, 480)
	// Its chunks do not fill, so no flush indexes a chunk between the
	// checkpoints.
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
	kafka := newFakeOffsets(nil)
	kafka.end = int64(len(records))

	first := newTestNode(t, cfg, storage, kafka)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), first.s))
	first.s.stopCheckpoints()
	first.feed(records, 48, 16, func() {})
	require.NoError(t, first.s.checkpointer.checkpointOnce(ctx))
	seq := first.s.checkpointer.last.Seq
	require.NoError(t, first.s.checkpointer.checkpointOnce(ctx), "nothing came since, and no other chunk-builder took over")
	require.Equal(t, seq, first.s.checkpointer.last.Seq)

	second := newTestNode(t, cfg, storage, kafka)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), second.s))
	second.s.stopCheckpoints()

	// The first one consumes nothing, so it writes no checkpoint, but it
	// finds the claim of the second one.
	require.ErrorIs(t, first.s.checkpointer.checkpointOnce(ctx), errFenced)
	require.Equal(t, seq, first.s.checkpointer.last.Seq)
	first.s.fail(first.s.checkpointer.fenced)
	require.ErrorIs(t, first.s.AwaitTerminated(ctx), errFenced)

	second.feed(records, len(records), 16, func() {})
	second.stopPrepared()
	requireIndexedExactlyOnce(t, storage, records)
}

func TestCheckpointer_AWriteResolvedAfterATakeoverCommitsNoOffset(t *testing.T) {
	ctx := testContext(t)
	records := testRecords(t, 480)
	cfg := crashConfig(t)
	storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
	bkt := &failingBucket{Bucket: storage.checkpoints}
	storage.checkpoints = bkt
	kafka := newFakeOffsets(nil)
	kafka.end = int64(len(records))

	first := newTestNode(t, cfg, storage, kafka)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), first.s))
	first.s.stopCheckpoints()
	first.feed(records, 48, 16, func() {})
	// The write lands, but its outcome is unknown, so it stays pending.
	bkt.unknownOutcome = 1
	require.ErrorIs(t, first.s.checkpointer.checkpointOnce(ctx), context.DeadlineExceeded)
	require.NotNil(t, first.s.checkpointer.pending)

	// The second one claims the checkpoint after the pending one, and
	// checkpoints further.
	second := newTestNode(t, cfg, storage, kafka)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), second.s))
	second.s.stopCheckpoints()
	require.Equal(t, int64(48), second.s.pos.next.Load())
	second.feed(records, 96, 16, func() {})
	require.NoError(t, second.s.checkpointer.checkpointOnce(ctx))
	commits := kafka.commitsSoFar()
	require.Equal(t, int64(95), commits[len(commits)-1])

	// The first one learns that its write landed, then that it is fenced,
	// so it does not move the consumer group's offset back to 47.
	require.ErrorIs(t, first.s.checkpointer.checkpointOnce(ctx), errFenced)
	require.Nil(t, first.s.checkpointer.pending)
	require.Equal(t, commits, kafka.commitsSoFar(), "a fenced chunk-builder never commits")
	first.s.fail(first.s.checkpointer.fenced)
	require.ErrorIs(t, first.s.AwaitTerminated(ctx), errFenced)

	second.feed(records, len(records), 16, func() {})
	second.stopPrepared()
	requireIndexedExactlyOnce(t, storage, records)
}

func TestCheckpointer_SkipsACheckpointThatWouldChangeNothing(t *testing.T) {
	n, records := newCheckpointTestNode(t, testConfig(t, 0), nil)
	ctx := testContext(t)
	n.feed(records, 10, 10, func() {})
	require.NoError(t, n.s.checkpointer.checkpointOnce(ctx))
	seq := n.s.checkpointer.last.Seq
	require.NoError(t, n.s.checkpointer.checkpointOnce(ctx))
	require.Equal(t, seq, n.s.checkpointer.last.Seq)
}

func TestCheckpointer_ChecksOnTheIntervalAndTheCap(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.CheckpointMaxConsumedBytes = 4 << 10
	n, records := newCheckpointTestNode(t, cfg, nil)
	ctx := testContext(t)
	cp := n.s.checkpointer
	start := n.s.indexer.head.startTime()
	seq := cp.last.Seq

	n.feed(records, 5, 5, func() {})
	require.False(t, cp.overCap())
	require.NoError(t, cp.maybeCheckpoint(ctx, start, false))
	require.Equal(t, seq, cp.last.Seq, "not due before the next period")

	// The cap wakes the loop once the records hold enough bytes.
	n.feed(records, 60, 5, func() {})
	require.True(t, cp.overCap())
	select {
	case <-cp.trigger:
	default:
		t.Fatal("the cap did not wake the loop")
	}
	require.NoError(t, cp.maybeCheckpoint(ctx, start, true))
	require.Equal(t, seq+1, cp.last.Seq)
	require.False(t, cp.overCap(), "the bytes up to the checkpoint count no more")

	// Once a new period starts on the wall clock.
	n.feed(records, 65, 5, func() {})
	require.NoError(t, cp.maybeCheckpoint(ctx, n.s.indexer.head.startTime().Add(cfg.CheckpointInterval), false))
	require.Equal(t, seq+2, cp.last.Seq)
}

func TestCheckpointer_LoopCheckpointsEveryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig(t, 0)
		cfg.CheckpointInterval = 15 * time.Minute
		cfg.lifecyclerPollingInterval = time.Minute
		n, records := newCheckpointTestNode(t, cfg, nil)
		n.s.startCheckpoints()
		cp := n.s.checkpointer
		n.feed(records, 10, 10, func() {})
		cp.mtx.Lock()
		seq := cp.last.Seq
		cp.mtx.Unlock()

		// The bubble's clock starts at a period boundary, and the loop of the
		// service checks every minute.
		time.Sleep(14*time.Minute + 30*time.Second)
		synctest.Wait()
		cp.mtx.Lock()
		require.Equal(t, seq, cp.last.Seq)
		cp.mtx.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		cp.mtx.Lock()
		require.Equal(t, seq+1, cp.last.Seq)
		cp.mtx.Unlock()
	})
}

func TestCheckpointer_RetriesAfterAFailureAtTheNextCheckOnly(t *testing.T) {
	cfg := crashConfig(t)
	cfg.CheckpointMaxConsumedBytes = 1
	bkt := &failingBucket{Bucket: objstore.NewInMemBucket()}
	n, records := newCheckpointTestNode(t, cfg, bkt)
	ctx := testContext(t)
	cp := n.s.checkpointer
	start := n.s.indexer.head.startTime()
	seq := cp.last.Seq

	bkt.failSnapshots(true)
	// Full chunks flush, so the failed attempt stages the files of their
	// head.
	n.feed(records, 480, 16, func() {})
	require.Eventually(t, func() bool { return n.s.indexer.head.chunkCount() > 0 }, 10*time.Second, time.Millisecond)
	require.Error(t, cp.maybeCheckpoint(ctx, start, true))
	require.NoError(t, cp.maybeCheckpoint(ctx, start, true), "the cap waits for the next check after a failure")
	require.Equal(t, seq, cp.last.Seq)
	require.Equal(t, float64(1), testutil.ToFloat64(n.s.builder.metrics.checkpointFailures))

	bkt.failSnapshots(false)
	n.feed(records, len(records), 16, func() {})
	require.NoError(t, cp.maybeCheckpoint(ctx, start, false), "the next check retries")
	require.Equal(t, seq+1, cp.last.Seq)
	got, err := cp.store.read(ctx, seq+1)
	require.NoError(t, err)
	require.NotEmpty(t, got.Staged, "the files that the failed attempt staged")
}

// failingBucket fails the uploads of snapshot parts while failing, and the
// uploads of checkpoints as unknownOutcome says.
type failingBucket struct {
	objstore.Bucket
	mtx       sync.Mutex
	snapshots bool
	// unknownOutcome makes the next n checkpoint writes land, then fail as if
	// their response was lost; lostResponse makes them land, then report the
	// conflict of a retry; notYetVisible fails them with a conflict before
	// they land, and fails the reads of the checkpoint once.
	unknownOutcome, lostResponse, notYetVisible int
	hiddenReads                                 int
}

func (b *failingBucket) failSnapshots(fail bool) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	b.snapshots = fail
}

func (b *failingBucket) take(n *int) bool {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	if *n == 0 {
		return false
	}
	*n--
	return true
}

func (b *failingBucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	b.mtx.Lock()
	failSnapshot := b.snapshots && strings.Contains(name, "/snapshots/")
	b.mtx.Unlock()
	if failSnapshot {
		return errors.New("injected snapshot failure")
	}
	if !strings.Contains(name, "/checkpoints/") {
		return b.Bucket.Upload(ctx, name, r, opts...)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	switch {
	case b.take(&b.notYetVisible):
		b.mtx.Lock()
		b.hiddenReads++
		b.mtx.Unlock()
		// A conflict with another write in progress, as S3's 409: the
		// condition of a write that cannot land fails without writing.
		return b.Bucket.Upload(ctx, name, bytes.NewReader(data), objstore.WithIfMatch(&objstore.ObjectVersion{Type: objstore.Generation, Value: "999"}))
	case b.take(&b.unknownOutcome):
		if err := b.Bucket.Upload(ctx, name, bytes.NewReader(data), opts...); err != nil {
			return err
		}
		return context.DeadlineExceeded
	case b.take(&b.lostResponse):
		if err := b.Bucket.Upload(ctx, name, bytes.NewReader(data), opts...); err != nil {
			return err
		}
		return b.Bucket.Upload(ctx, name, bytes.NewReader(data), opts...)
	}
	return b.Bucket.Upload(ctx, name, bytes.NewReader(data), opts...)
}

func (b *failingBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	if strings.Contains(name, "/checkpoints/") && b.take(&b.hiddenReads) {
		return b.Bucket.Get(ctx, name+".missing")
	}
	return b.Bucket.Get(ctx, name)
}

func TestCheckpointer_TellsItsOwnWriteFromAnother(t *testing.T) {
	t.Run("a write whose response was lost", func(t *testing.T) {
		bkt := &failingBucket{Bucket: objstore.NewInMemBucket()}
		n, records := newCheckpointTestNode(t, testConfig(t, 0), bkt)
		ctx := testContext(t)
		seq := n.s.checkpointer.last.Seq

		bkt.lostResponse = 1
		n.feed(records, 10, 10, func() {})
		require.NoError(t, n.s.checkpointer.checkpointOnce(ctx), "the conflict of a retry finds this write")
		require.Equal(t, seq+1, n.s.checkpointer.last.Seq)
	})

	t.Run("a write whose outcome is unknown", func(t *testing.T) {
		bkt := &failingBucket{Bucket: objstore.NewInMemBucket()}
		n, records := newCheckpointTestNode(t, testConfig(t, 0), bkt)
		ctx := testContext(t)
		cp := n.s.checkpointer
		seq := cp.last.Seq

		bkt.unknownOutcome = 1
		n.feed(records, 10, 10, func() {})
		require.ErrorIs(t, cp.checkpointOnce(ctx), context.DeadlineExceeded)
		require.NotNil(t, cp.pending)
		attempt := cp.pending.Attempt
		rotations := testutil.ToFloat64(n.s.builder.metrics.tsdbHeadRotations)

		// The next attempt writes the same checkpoint again before it cuts.
		n.feed(records, 20, 10, func() {})
		require.NoError(t, cp.checkpointOnce(ctx))
		first, err := cp.store.read(ctx, seq+1)
		require.NoError(t, err)
		require.Equal(t, attempt, first.Attempt)
		require.Equal(t, int64(10), first.NextOffset)
		require.Equal(t, seq+2, cp.last.Seq, "then it checkpoints what came since")
		require.Equal(t, int64(20), cp.last.NextOffset)
		require.Equal(t, rotations+1, testutil.ToFloat64(n.s.builder.metrics.tsdbHeadRotations))
	})

	t.Run("a conflict with a write that is not visible yet", func(t *testing.T) {
		bkt := &failingBucket{Bucket: objstore.NewInMemBucket()}
		n, records := newCheckpointTestNode(t, testConfig(t, 0), bkt)
		ctx := testContext(t)
		cp := n.s.checkpointer
		seq := cp.last.Seq

		bkt.notYetVisible = 1
		n.feed(records, 10, 10, func() {})
		require.ErrorContains(t, cp.checkpointOnce(ctx), "it cannot be read to tell whether this chunk-builder wrote it")
		require.NotErrorIs(t, cp.checkpointOnce(ctx), errFenced)
		require.Equal(t, seq+1, cp.last.Seq)
	})
}

func TestCheckpointer_StopAfterPrepareShutdownTriesUntilACheckpointCommits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bkt := &failingBucket{Bucket: objstore.NewInMemBucket()}
		cfg := testConfig(t, 0)
		cfg.ShutdownMarkerPath = t.TempDir()
		n, records := newCheckpointTestNode(t, cfg, bkt)
		n.feed(records, 10, 10, func() {})

		bkt.failSnapshots(true)
		n.s.setPrepareShutdown()
		n.s.StopAsync()
		synctest.Wait()
		require.Equal(t, services.Stopping, n.s.State(), "the stop waits for a checkpoint")

		bkt.failSnapshots(false)
		time.Sleep(shutdownCheckpointRetryPeriod)
		require.ErrorIs(t, n.s.AwaitTerminated(context.Background()), modules.ErrStopProcess)
		latest, err := n.s.checkpointer.store.latest(context.Background())
		require.NoError(t, err)
		require.Equal(t, int64(10), latest.NextOffset)
		require.Zero(t, latest.Snapshot.Chunks)
	})
}

func TestService_ReconcilesTheConsumerGroupWithTheCheckpoint(t *testing.T) {
	// start writes the first checkpoint at offset 40 on storage, then starts a
	// node whose consumer group holds committed.
	start := func(t *testing.T, committed, first, end int64) (*testNode, error) {
		t.Helper()
		storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
		records := testRecords(t, 40)
		kafka := newFakeOffsets(nil)
		kafka.end = 40
		n := newTestNode(t, testConfig(t, 0), storage, kafka)
		require.NoError(t, services.StartAndAwaitRunning(testContext(t), n.s))
		n.feed(records, 40, 10, func() {})
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), n.s))

		kafka = newFakeOffsets(nil)
		kafka.committedOffset, kafka.start, kafka.end = committed, first, end
		n = newTestNode(t, testConfig(t, 0), storage, kafka)
		err := services.StartAndAwaitRunning(testContext(t), n.s)
		if err == nil {
			t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), n.s) })
		}
		return n, err
	}

	for _, tc := range []struct {
		name               string
		committed          int64
		first, end         int64
		err                string
		wantCommit         []int64
		wantNext           int64
		wantRestoredChunks bool
	}{
		{name: "behind the checkpoint", committed: 9, end: 50, wantCommit: []int64{39}, wantNext: 40},
		{name: "ahead of the checkpoint", committed: 45, end: 50, wantCommit: []int64{39}, wantNext: 40},
		{name: "at the checkpoint", committed: 39, end: 50, wantNext: 40},
		{name: "past retention", committed: 39, first: 41, end: 50, err: "but the partition starts at offset 41, so retention deleted records that the chunk-builder never consumed"},
		{name: "beyond the end of the partition", committed: 39, end: 30, err: "but the partition ends at offset 30, as if the topic was recreated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, err := start(t, tc.committed, tc.first, tc.end)
			if tc.err != "" {
				require.Error(t, err)
				require.ErrorContains(t, n.s.FailureCase(), tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantCommit, n.offsets.commitsSoFar())
			require.Equal(t, tc.wantNext, n.s.pos.next.Load())
			require.Positive(t, testutil.ToFloat64(n.s.builder.metrics.openChunks), "the open chunks of the checkpoint are restored")
		})
	}

	t.Run("fails if the commit fails", func(t *testing.T) {
		storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
		kafka := newFakeOffsets(nil)
		kafka.start = 5
		kafka.commitErr = errors.New("brokers unreachable")
		n := newTestNode(t, testConfig(t, 0), storage, kafka)
		require.Error(t, services.StartAndAwaitRunning(testContext(t), n.s))
		require.ErrorContains(t, n.s.FailureCase(), "failed to commit offset 4 of checkpoint 1 to the consumer group: brokers unreachable")
	})

	t.Run("fails if the store ignores conditional writes", func(t *testing.T) {
		storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
		storage.checkpoints = ignoringBucket{objstore.NewInMemBucket()}
		n := newTestNode(t, testConfig(t, 0), storage, newFakeOffsets(nil))
		require.Error(t, services.StartAndAwaitRunning(testContext(t), n.s))
		require.ErrorIs(t, n.s.FailureCase(), errConditionIgnored)
	})
}
