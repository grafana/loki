package chunkbuilder

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/logproto"
	chunkclient "github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/testutils"
	"github.com/grafana/loki/v3/pkg/storage/config"

	"github.com/grafana/loki/pkg/push"
)

func TestResolveStart(t *testing.T) {
	rec := func(low, next int64, positions map[uint64]position) *positionsRecord {
		return &positionsRecord{topic: testTopic, low: low, next: next, positions: positions}
	}
	for _, tc := range []struct {
		name                    string
		committed               int64
		rec                     *positionsRecord
		partitionStart, partEnd int64
		want                    startPlan
	}{
		{
			name: "a new partition starts at its start", committed: -1, partEnd: 10,
			want: startPlan{start: 0, path: startFromPartitionStart},
		},
		{
			name: "retention moved the start of a new partition", committed: -1, partitionStart: 5, partEnd: 10,
			want: startPlan{start: 5, path: startFromPartitionStart},
		},
		{
			name: "without a record, it resumes after the commit and skips nothing", committed: 4, partEnd: 10,
			want: startPlan{start: 5, path: startFromCommitted},
		},
		{
			name: "a record ahead of the commit, whose commit failed, decides the start", committed: 4, partEnd: 10,
			rec:  rec(7, 9, map[uint64]position{1: {offset: 8, index: 2}, 2: {offset: 7}, 3: {offset: 6, index: 1}}),
			want: startPlan{start: 7, path: startFromRecord, replayed: 2, skips: &skipMap{positions: map[uint64]position{1: {offset: 8, index: 2}}, max: 8}},
		},
		{
			name: "a record behind the commit still skips what is durable", committed: 8, partEnd: 10,
			rec:  rec(7, 9, map[uint64]position{1: {offset: 9, index: 1}, 2: {offset: 8, index: 3}}),
			want: startPlan{start: 9, path: startFromRecord, skips: &skipMap{positions: map[uint64]position{1: {offset: 9, index: 1}}, max: 9}},
		},
		{
			name: "retention deleted records after the commit", committed: 2, partitionStart: 5, partEnd: 10,
			want: startPlan{start: 5, path: startFromCommitted, lost: 2},
		},
		{
			name: "retention deleted records after the record's W", committed: -1, partitionStart: 5, partEnd: 10,
			rec:  rec(3, 4, nil),
			want: startPlan{start: 5, path: startFromRecord, lost: 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStart(tc.committed, tc.rec, tc.partitionStart, tc.partEnd, false)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("start from end", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			committed int64
			rec       *positionsRecord
			want      startPlan
		}{
			{
				name: "a new partition starts at its end", committed: -1,
				want: startPlan{start: 10, path: startFromPartitionEnd},
			},
			{
				name: "a commit does not decide the start", committed: 4,
				want: startPlan{start: 10, path: startFromPartitionEnd},
			},
			{
				name: "a record does not decide the start", committed: 4, rec: rec(7, 9, map[uint64]position{1: {offset: 9}}),
				want: startPlan{start: 10, path: startFromPartitionEnd},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := resolveStart(tc.committed, tc.rec, 5, 10, true)
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			})
		}
	})

	t.Run("a commit past the end of the partition fails, as after the topic was recreated", func(t *testing.T) {
		_, err := resolveStart(20, nil, 0, 10, false)
		require.ErrorContains(t, err, "past the end 10 of the partition")
	})
}

func TestUsableRecord(t *testing.T) {
	id := [16]byte{9}
	header := positionsRecord{topic: testTopic, topicID: id, partition: 2, group: "group"}
	good := positionsRecord{topic: testTopic, topicID: id, partition: 2, group: "group", low: 5}
	require.Empty(t, usableRecord(&good, header, 10))
	for reason, rec := range map[string]positionsRecord{
		"consumer_group": {topic: testTopic, topicID: id, partition: 2, group: "other", low: 5},
		"topic":          {topic: "other", topicID: id, partition: 2, group: "group", low: 5},
		"topic_id":       {topic: testTopic, topicID: [16]byte{8}, partition: 2, group: "other", low: 5},
		"partition":      {topic: testTopic, topicID: id, partition: 3, group: "group", low: 5},
		"past_end":       {topic: testTopic, topicID: id, partition: 2, group: "group", low: 11},
	} {
		require.Equal(t, reason, usableRecord(&rec, header, 10))
	}
	// A record whose next offset is past the end, after the log was
	// truncated, has records at the same offsets that it does not describe.
	for reason, rec := range map[string]positionsRecord{
		"past_end": {topic: testTopic, topicID: id, partition: 2, group: "group", low: 5, next: 11},
	} {
		require.Equal(t, reason, usableRecord(&rec, header, 10))
	}
}

// After the topic was recreated, the newest record is of the old topic, and a
// commit made after it is the old topic's: resuming after it would skip the
// new topic's records before it, so the start fails until the commit is
// deleted. Then the start commits nothing while the newest record is still of
// the old topic, so a restart never takes its commit for the old one.
func TestResolveRestore_FailsOnACommitOfARecreatedTopic(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, _ := newPositionsTestBuilder(t, cfg)
	old := positionsRecord{topic: testTopic, topicID: [16]byte{1}, partition: 0, run: "old", low: 100, next: 120, positions: map[uint64]position{}}
	data, _, err := old.encode(defaultPositionsMaxBytes)
	require.NoError(t, err)
	store := &fakePositions{records: [][]byte{data}}
	header := positionsRecord{topic: testTopic, topicID: [16]byte{2}, partition: 0, run: "new"}

	resolve := func(offsets *fakeOffsets, store *fakePositions, header positionsRecord) (int64, error) {
		next := atomic.NewInt64(-1)
		_, _, err := resolveRestore(context.Background(), offsets, store, header, b.builder, &indexer{}, next, defaultPositionsMaxBytes, false, nil, log.NewNopLogger())
		return next.Load(), err
	}

	offsets := &fakeOffsets{committedOffset: 99, start: 10, end: 5000}
	_, err = resolve(offsets, store, header)
	require.ErrorContains(t, err, "another incarnation of the topic")

	offsets = &fakeOffsets{committedOffset: -1, start: 10, end: 5000, id: header.topicID}
	next, err := resolve(offsets, store, header)
	require.NoError(t, err)
	require.Equal(t, int64(10), next, "the start resumes at the start of the partition")
	require.Empty(t, offsets.commits, "nor commits while the newest record is of the old topic")

	// The newest record of another consumer group tells the same, as the
	// group shares the positions topic, and the commit names no topic.
	other := old
	other.group = "other"
	data, _, err = other.encode(defaultPositionsMaxBytes)
	require.NoError(t, err)
	_, err = resolve(&fakeOffsets{committedOffset: 99, start: 10, end: 5000}, &fakePositions{records: [][]byte{data}}, header)
	require.ErrorContains(t, err, "another incarnation of the topic")

	// A commit that names the old topic fails the start whatever the
	// records say, and one that names this topic is of this topic.
	_, err = resolve(&fakeOffsets{committedOffset: 99, start: 10, end: 5000, commitTopic: old.topicID, commitNamesTopic: true}, &fakePositions{}, header)
	require.ErrorContains(t, err, "was made on another incarnation of the topic")
	next, err = resolve(&fakeOffsets{committedOffset: 99, start: 10, end: 5000, commitTopic: header.topicID, commitNamesTopic: true}, store, header)
	require.NoError(t, err)
	require.Equal(t, int64(100), next)
}

// Without topic IDs, a newest record past the end of the partition means the
// topic was recreated or its log truncated, which look the same, so a commit,
// which names no topic, may be the old topic's: the start fails.
func TestResolveRestore_FailsOnACommitWithARecordPastTheEndWithoutTopicIDs(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, _ := newPositionsTestBuilder(t, cfg)
	rec := positionsRecord{topic: testTopic, partition: 0, run: "old", low: 100, next: 300, positions: map[uint64]position{}}
	data, _, err := rec.encode(defaultPositionsMaxBytes)
	require.NoError(t, err)
	header := positionsRecord{topic: testTopic, partition: 0, run: "new"}
	_, _, err = resolveRestore(context.Background(), &fakeOffsets{committedOffset: 99, end: 200}, &fakePositions{records: [][]byte{data}}, header, b.builder, &indexer{}, atomic.NewInt64(-1), defaultPositionsMaxBytes, false, nil, log.NewNopLogger())
	require.ErrorContains(t, err, "another incarnation of the topic")

	next := atomic.NewInt64(-1)
	_, _, err = resolveRestore(context.Background(), &fakeOffsets{committedOffset: -1, end: 200}, &fakePositions{records: [][]byte{data}}, header, b.builder, &indexer{}, next, defaultPositionsMaxBytes, false, nil, log.NewNopLogger())
	require.NoError(t, err)
	require.Zero(t, next.Load())
}

// A commit carries the ID of its topic in its metadata, which a start reads.
func TestKafkaOffsets_CommitsNameTheirTopic(t *testing.T) {
	ctx := testContext(t)
	_, kafkaCfg := testkafka.CreateCluster(t, 1, testTopic)
	kafkaCfg.ConsumerGroup = "test-commit-metadata"
	c, err := client.NewReaderClient("test", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	t.Cleanup(c.Close)
	o := &kafkaOffsets{client: c, manager: partition.NewKafkaOffsetManagerFromClient(c, kafkaCfg, "test", log.NewNopLogger()), topic: testTopic, partition: 0}
	id, _, err := o.describe(ctx)
	require.NoError(t, err)
	require.NotEqual(t, [16]byte{}, id)
	require.NoError(t, o.commit(ctx, 41))
	committed, err := o.committed(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(41), committed)
	got, ok, err := o.committedTopic(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, id, got)
}

func TestSkipMap_Skip(t *testing.T) {
	m := newSkipMap(map[uint64]position{1: {offset: 5, index: 2}, 2: {offset: 3}}, 3)
	require.Equal(t, &skipMap{positions: map[uint64]position{1: {offset: 5, index: 2}}, max: 5}, m, "a position at the start of the record at the start skips nothing")
	require.Equal(t, 4, m.skip(1, 4, 4), "a record before the position is durable")
	require.Equal(t, 2, m.skip(1, 5, 4), "the entries of the record before the position are durable")
	require.Equal(t, 1, m.skip(1, 5, 1))
	require.Zero(t, m.skip(1, 6, 4))
	require.Zero(t, m.skip(2, 4, 4), "a stream without a position skips nothing")
	require.Nil(t, newSkipMap(map[uint64]position{1: {offset: 3}}, 3))
	var none *skipMap
	require.Zero(t, none.skip(1, 4, 4))
}

// fakePositions is a positionsStore in memory. maxMessage is what
// maxMessageBytes returns.
type fakePositions struct {
	mtx        sync.Mutex
	records    [][]byte
	putErr     error
	maxMessage int
}

func (p *fakePositions) maxMessageBytes(context.Context) (int, error) { return p.maxMessage, nil }

func (p *fakePositions) ensure(context.Context, int32) error { return nil }

func (p *fakePositions) put(_ context.Context, data []byte) error {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	if p.putErr != nil {
		return p.putErr
	}
	p.records = append(p.records, data)
	return nil
}

func (p *fakePositions) latest(context.Context) ([]byte, error) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	if len(p.records) == 0 {
		return nil, nil
	}
	return p.records[len(p.records)-1], nil
}

func (p *fakePositions) close() {}

// newestRecord returns the newest record in p, decoded.
func (p *fakePositions) newestRecord(t *testing.T) *positionsRecord {
	t.Helper()
	data, err := p.latest(context.Background())
	require.NoError(t, err)
	require.NotNil(t, data)
	rec, err := decodePositionsRecord(data)
	require.NoError(t, err)
	return rec
}

func TestCommitter_CommitsOnceTheRecordIsAcknowledged(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, shipped := newPositionsTestBuilder(t, cfg)
	m := b.metrics
	store := &fakePositions{}
	offsets := &fakeOffsets{committedOffset: -1}
	next := atomic.NewInt64(-1)
	c := &committer{builder: b.builder, indexer: &indexer{}, store: store, offsets: offsets, next: next, header: positionsRecord{topic: testTopic, partition: 0, run: "run"}, maxBytes: defaultPositionsMaxBytes, committed: -1, metrics: m, logger: log.NewNopLogger()}
	b.shipped = func() uint64 { return *shipped }
	c.indexer.shipped.Store(0)

	require.NoError(t, c.commit(context.Background(), testNow))
	require.Empty(t, store.records, "nothing is consumed yet")

	a, d := labels.FromStrings("app", "a"), labels.FromStrings("app", "d")
	b.offset = 3
	pushEntriesAt(t, b, testNow, "tenant", a, base, entry(base, "a1")) // offset 3
	pushEntriesAt(t, b, testNow, "tenant", d, base, entry(base, "d1")) // offset 4
	next.Store(6)
	require.NoError(t, c.commit(context.Background(), testNow))
	rec := store.newestRecord(t)
	require.Equal(t, int64(3), rec.low)
	require.Equal(t, int64(6), rec.next)
	require.Equal(t, "run", rec.run)
	require.Equal(t, map[uint64]position{testKey(d): {offset: 4}}, rec.positions)
	require.Equal(t, []int64{2}, offsets.commits, "the commit is W - 1, once the record is acknowledged")
	require.Equal(t, 2.0, testutil.ToFloat64(m.committedOffset))

	store.putErr = errors.New("brokers unreachable")
	next.Store(7)
	require.Error(t, c.commit(context.Background(), testNow))
	require.Equal(t, []int64{2}, offsets.commits, "no record, no commit")
	require.Equal(t, 1.0, testutil.ToFloat64(m.positionsFailures))

	store.putErr = nil
	require.NoError(t, c.commit(context.Background(), testNow))
	require.Equal(t, []int64{2}, offsets.commits, "W did not move, so nothing commits again")

	offsets.commitErr = errors.New("coordinator unavailable")
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)
	*shipped = 1
	c.indexer.shipped.Store(1)
	require.Error(t, c.commit(context.Background(), testNow))
	require.Equal(t, 1.0, testutil.ToFloat64(m.offsetCommitFailures))
	require.Equal(t, int64(7), store.newestRecord(t).low, "the record is produced, and a start uses it although the commit failed")
}

func TestKafkaPositions_KeepsTheNewestRecordOfThePartition(t *testing.T) {
	ctx := testContext(t)
	_, kafkaCfg := testkafka.CreateCluster(t, 1, testTopic)
	kafkaCfg.Topic = testTopic + ".positions"
	p, err := newKafkaPositions(kafkaCfg, 1, defaultPositionsMaxBytes, time.Hour, true, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(p.close)

	require.NoError(t, p.ensure(ctx, 2))
	data, err := p.latest(ctx)
	require.NoError(t, err)
	require.Nil(t, data, "a new topic holds no record")

	// A client of its own: the writer's caches the metadata.
	adm := kadm.NewClient(newTestProducer(t, kafkaCfg))
	topics, err := adm.ListTopics(ctx, kafkaCfg.Topic)
	require.NoError(t, err)
	require.Len(t, topics[kafkaCfg.Topic].Partitions, 2)
	configs, err := adm.DescribeTopicConfigs(ctx, kafkaCfg.Topic)
	require.NoError(t, err)
	policy, err := configs.On(kafkaCfg.Topic, nil)
	require.NoError(t, err)
	var cleanup string
	for _, c := range policy.Configs {
		if c.Key == "cleanup.policy" && c.Value != nil {
			cleanup = *c.Value
		}
	}
	require.Equal(t, "compact", cleanup)

	require.NoError(t, p.put(ctx, []byte("first")))
	require.NoError(t, p.put(ctx, []byte("second")))
	data, err = p.latest(ctx)
	require.NoError(t, err)
	require.Equal(t, []byte("second"), data)

	// A start of a partition that the topic lacks grows it.
	other, err := newKafkaPositions(kafkaCfg, 3, defaultPositionsMaxBytes, time.Hour, true, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(other.close)
	require.NoError(t, other.ensure(ctx, 2))
	topics, err = kadm.NewClient(newTestProducer(t, kafkaCfg)).ListTopics(ctx, kafkaCfg.Topic)
	require.NoError(t, err)
	require.Len(t, topics[kafkaCfg.Topic].Partitions, 4)
	data, err = other.latest(ctx)
	require.NoError(t, err)
	require.Nil(t, data)
}

// TestService_ResumesAtTheLowWatermarkOfItsLastRecord runs a chunk-builder
// that makes the first chunk of a record durable and stops, then another one
// that resumes at the low watermark of the first one's last record and skips
// the durable entry of that record.
func TestService_ResumesAtTheLowWatermarkOfItsLastRecord(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 1)
	producer := newTestProducer(t, kafkaCfg)
	schemaCfg := testSchemaConfig("2020-10-24:v13")
	objects := testutils.NewInMemoryObjectClient()

	cfg := testConfig(t, 0)
	cfg.PositionsInterval = 20 * time.Millisecond
	cfg.TSDBRotationPeriod = time.Second
	run := func() *Service {
		clients, indexClients := inMemoryClientsOn(objects, schemaCfg)
		s, err := New(kafkaCfg, cfg, schemaCfg, clients, indexClients, newFakePartitionRing(nil), prometheus.NewRegistry(), log.NewNopLogger())
		require.NoError(t, err)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		return s
	}

	// Stream b keeps a chunk open at offset 0. The record of stream a at
	// offset 1 spans more than the max chunk age, so its first entry's chunk
	// is finalized, uploaded and shipped, and its second entry's stays open.
	produce(t, producer, flatRecord(t, 0, "tenant", `{app="b"}`, base, "b1"))
	recs, err := kafka.EncodeWithTopic(testTopic, 0, "tenant", logproto.Stream{
		Labels:  `{app="a"}`,
		Entries: []push.Entry{{Timestamp: base, Line: "a1"}, {Timestamp: base.Add(3 * time.Hour), Line: "a2"}},
	}, 1<<20)
	require.NoError(t, err)
	produce(t, producer, recs...)

	s1 := run()
	m1 := s1.builder.metrics
	require.Eventually(t, func() bool { return testutil.ToFloat64(m1.positionStreams) == 1 }, 10*time.Second, 5*time.Millisecond,
		"once the first chunk of a ships, a restart skips its entry")
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s1))

	s2 := run()
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s2)) })
	m2 := s2.builder.metrics
	require.Equal(t, 1.0, testutil.ToFloat64(m2.restartStarts.WithLabelValues(startFromRecord)))
	require.Zero(t, testutil.ToFloat64(m2.startOffset), "W is at b's open chunk")
	require.Equal(t, 2.0, testutil.ToFloat64(m2.restartReplayedOffsets))
	require.Eventually(t, func() bool { return testutil.ToFloat64(m2.lastOffset) == 1 }, 10*time.Second, time.Millisecond)
	require.Equal(t, 2.0, testutil.ToFloat64(m2.records), "the start consumes again from W, at b's open chunk")
	require.Equal(t, 1.0, testutil.ToFloat64(m2.replaySkippedEntries), "a1 is durable, so the start skips it")
	require.Equal(t, 2.0, testutil.ToFloat64(m2.openChunks), "b's and a's open chunks are built again")
	require.Zero(t, testutil.ToFloat64(m2.unflushedChunks))
}

// inMemoryClientsOn returns a chunk client and an index object client for
// every period of schemaCfg, on objects.
func inMemoryClientsOn(objects *testutils.InMemoryObjectClient, schemaCfg config.SchemaConfig) (map[config.DayTime]chunkclient.Client, map[config.DayTime]chunkclient.ObjectClient) {
	clients := map[config.DayTime]chunkclient.Client{}
	indexClients := map[config.DayTime]chunkclient.ObjectClient{}
	for _, p := range schemaCfg.Configs {
		clients[p.From] = chunkclient.NewClient(objects, nil, schemaCfg)
		indexClients[p.From] = objects
	}
	return clients, indexClients
}

// A chunk-builder that creates the positions topic while another one does, as
// after the topic was deleted, may find it created with the partitions that
// the other one saw, fewer than its own needs, so it grows it.
func TestKafkaPositions_GrowsATopicThatAnotherChunkBuilderCreated(t *testing.T) {
	ctx := testContext(t)
	cluster, kafkaCfg := testkafka.CreateCluster(t, 1, testTopic)
	kafkaCfg.Topic = testTopic + ".positions"
	p, err := newKafkaPositions(kafkaCfg, 3, defaultPositionsMaxBytes, time.Hour, true, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(p.close)
	// The other chunk-builder's create wins, with one partition.
	cluster.ControlKey(kmsg.CreateTopics.Int16(), func(kreq kmsg.Request) (kmsg.Response, error, bool) {
		req := kreq.(*kmsg.CreateTopicsRequest)
		for i := range req.Topics {
			req.Topics[i].NumPartitions = 1
		}
		return nil, nil, false
	})

	require.NoError(t, p.ensure(ctx, 4))
	topics, err := kadm.NewClient(newTestProducer(t, kafkaCfg)).ListTopics(ctx, kafkaCfg.Topic)
	require.NoError(t, err)
	require.Len(t, topics[kafkaCfg.Topic].Partitions, 4)
	require.NoError(t, p.put(ctx, []byte("first")))
	data, err := p.latest(ctx)
	require.NoError(t, err)
	require.Equal(t, []byte("first"), data)
}

// A produce to a partition that the topic lacks fails without the client
// looking the topic up again, so put grows the topic after any failure, and
// the next produce succeeds.
func TestKafkaPositions_RecoversFromATopicWithoutItsPartition(t *testing.T) {
	ctx := testContext(t)
	_, kafkaCfg := testkafka.CreateCluster(t, 1, testTopic)
	kafkaCfg.Topic = testTopic + ".positions"
	resp, err := kadm.NewClient(newTestProducer(t, kafkaCfg)).CreateTopic(ctx, 1, -1, nil, kafkaCfg.Topic)
	require.NoError(t, err)
	require.NoError(t, resp.Err)
	p, err := newKafkaPositions(kafkaCfg, 3, defaultPositionsMaxBytes, time.Hour, true, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(p.close)
	// What the start's ensure asked, as if another chunk-builder created
	// the topic again since.
	p.partitions = 4

	require.Error(t, p.put(ctx, []byte("first")))
	require.Eventually(t, func() bool { return p.put(ctx, []byte("second")) == nil }, 20*time.Second, 50*time.Millisecond)
	data, err := p.latest(ctx)
	require.NoError(t, err)
	require.Equal(t, []byte("second"), data)

	// Without creation, a topic without the partition fails the start.
	other, err := newKafkaPositions(kafkaCfg, 9, defaultPositionsMaxBytes, time.Hour, false, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(other.close)
	require.EqualError(t, other.ensure(ctx, 10), "the positions topic "+kafkaCfg.Topic+" has no partition 9, and -chunk-builder.positions-topic-create is off, so no positions record could be written: create it with at least 10 partitions")
	require.NoError(t, p.ensure(ctx, 4), "partition 3 exists")
}

// A cluster whose policy caps max.message.bytes below the max record, as some
// managed clusters do, gets a compacted topic with its own max message size,
// to which a start caps the records.
func TestKafkaPositions_CreatesItsTopicUnderACappedMaxMessageSize(t *testing.T) {
	ctx := testContext(t)
	cluster, kafkaCfg := testkafka.CreateCluster(t, 1, testTopic)
	kafkaCfg.Topic = testTopic + ".positions"
	refused := 0
	cluster.KeepControl()
	cluster.ControlKey(kmsg.CreateTopics.Int16(), func(kreq kmsg.Request) (kmsg.Response, error, bool) {
		req := kreq.(*kmsg.CreateTopicsRequest)
		for _, topic := range req.Topics {
			for _, c := range topic.Configs {
				if c.Name == "max.message.bytes" && c.Value != nil && *c.Value != "8388608" {
					refused++
					resp := req.ResponseKind().(*kmsg.CreateTopicsResponse)
					rt := kmsg.NewCreateTopicsResponseTopic()
					rt.Topic = topic.Topic
					rt.ErrorCode = kerr.PolicyViolation.Code
					rt.ErrorMessage = kadm.StringPtr("max.message.bytes is capped at 8388608")
					resp.Topics = append(resp.Topics, rt)
					return resp, nil, true
				}
			}
		}
		return nil, nil, false
	})
	p, err := newKafkaPositions(kafkaCfg, 0, defaultPositionsMaxBytes, time.Hour, true, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(p.close)

	require.NoError(t, p.ensure(ctx, 1))
	require.Equal(t, 1, refused)
	configs, err := kadm.NewClient(newTestProducer(t, kafkaCfg)).DescribeTopicConfigs(ctx, kafkaCfg.Topic)
	require.NoError(t, err)
	rc, err := configs.On(kafkaCfg.Topic, nil)
	require.NoError(t, err)
	got := map[string]string{}
	for _, c := range rc.Configs {
		if c.Value != nil {
			got[c.Key] = *c.Value
		}
	}
	require.Equal(t, "compact", got["cleanup.policy"])
	require.NotEqual(t, strconv.Itoa(defaultPositionsMaxBytes+1<<20), got["max.message.bytes"], "the cluster's own size")
	require.NoError(t, p.put(ctx, []byte("first")))
}

// TestKafkaPositions_CreatesItsTopicCompactedWithAutoCreation checks that the
// positions client never lets the brokers auto-create its topic, which would
// give it the cluster's defaults, as with -kafka.auto-create-topic-enabled,
// which partition ingesters use: then the check of ensure, a metadata request,
// would create the topic, uncompacted, before ensure could create it.
func TestKafkaPositions_CreatesItsTopicCompactedWithAutoCreation(t *testing.T) {
	ctx := testContext(t)
	_, kafkaCfg := testkafka.CreateCluster(t, 1, testTopic, kfake.AllowAutoTopicCreation())
	kafkaCfg.AutoCreateTopicEnabled = true
	kafkaCfg.Topic = testTopic + ".positions"
	p, err := newKafkaPositions(kafkaCfg, 0, defaultPositionsMaxBytes, time.Hour, true, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(p.close)

	require.NoError(t, p.ensure(ctx, 2))
	configs, err := kadm.NewClient(newTestProducer(t, kafkaCfg)).DescribeTopicConfigs(ctx, kafkaCfg.Topic)
	require.NoError(t, err)
	rc, err := configs.On(kafkaCfg.Topic, nil)
	require.NoError(t, err)
	var cleanup string
	for _, c := range rc.Configs {
		if c.Key == "cleanup.policy" && c.Value != nil {
			cleanup = *c.Value
		}
	}
	require.Equal(t, "compact", cleanup)
}

// A positions topic that the chunk-builder did not create may accept
// messages of about 1MB, the cluster's default, so records are capped below
// its max.message.bytes.
func TestKafkaPositions_ReadsTheMaxMessageBytesOfItsTopic(t *testing.T) {
	ctx := testContext(t)
	_, kafkaCfg := testkafka.CreateCluster(t, 1, testTopic)
	kafkaCfg.Topic = testTopic + ".positions"
	resp, err := kadm.NewClient(newTestProducer(t, kafkaCfg)).CreateTopic(ctx, 1, -1, map[string]*string{"max.message.bytes": kadm.StringPtr("1048588")}, kafkaCfg.Topic)
	require.NoError(t, err)
	require.NoError(t, resp.Err)
	p, err := newKafkaPositions(kafkaCfg, 0, defaultPositionsMaxBytes, time.Hour, false, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(p.close)
	limit, err := p.maxMessageBytes(ctx)
	require.NoError(t, err)
	require.Equal(t, 1048588, limit)
	require.Equal(t, 1048588-positionsRecordSlack, recordBytesFor(limit, defaultPositionsMaxBytes))
	require.Equal(t, 4096, recordBytesFor(limit, 4096), "a smaller max stays")
	require.Equal(t, minPositionsMaxBytes, recordBytesFor(1024, defaultPositionsMaxBytes))
}

// The newest record is read within a timeout, with offsets listed through the
// reader, which fetches it, and a tombstone at the end is no record.
func TestKafkaPositions_ReadsTheNewestRecordFromTheReader(t *testing.T) {
	ctx := testContext(t)
	_, readerCfg := testkafka.CreateCluster(t, 1, testTopic)
	_, writerCfg := testkafka.CreateCluster(t, 1, testTopic)
	topic := testTopic + ".positions"
	readerCfg.Topic, writerCfg.Topic = topic, topic
	for _, cfg := range []kafka.Config{readerCfg, writerCfg} {
		resp, err := kadm.NewClient(newTestProducer(t, cfg)).CreateTopic(ctx, 1, -1, nil, topic)
		require.NoError(t, err)
		require.NoError(t, resp.Err)
	}
	put := func(cfg kafka.Config, values ...[]byte) {
		t.Helper()
		producer := newTestProducer(t, cfg)
		for _, v := range values {
			require.NoError(t, producer.ProduceSync(ctx, &kgo.Record{Topic: topic, Partition: 0, Value: v}).FirstErr())
		}
	}
	// The writer's cluster holds more records than the reader's, so its end
	// offset is one that the reader never serves.
	put(readerCfg, []byte("newest"))
	put(writerCfg, []byte("a"), []byte("b"), []byte("c"))
	cfg := readerCfg
	cfg.WriterConfig = writerCfg.WriterConfig
	p, err := newKafkaPositions(cfg, 0, defaultPositionsMaxBytes, time.Hour, false, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(p.close)
	p.latestTimeout = 5 * time.Second
	data, err := p.latest(ctx)
	require.NoError(t, err)
	require.Equal(t, []byte("newest"), data)

	put(readerCfg, nil)
	data, err = p.latest(ctx)
	require.NoError(t, err)
	require.Nil(t, data, "a tombstone is no record")
}

// A topic that refuses a record as too large makes the next records smaller,
// so commits start again.
func TestCommitter_ShrinksRecordsThatTheTopicRefuses(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, _ := newPositionsTestBuilder(t, cfg)
	store := &fakePositions{putErr: kerr.MessageTooLarge}
	offsets := &fakeOffsets{committedOffset: -1}
	next := atomic.NewInt64(0)
	c := &committer{builder: b.builder, indexer: &indexer{}, store: store, offsets: offsets, next: next, header: positionsRecord{topic: testTopic}, maxBytes: defaultPositionsMaxBytes, committed: -1, metrics: b.metrics, logger: log.NewNopLogger()}
	require.ErrorIs(t, c.commit(context.Background(), testNow), kerr.MessageTooLarge)
	require.Equal(t, defaultPositionsMaxBytes/2, c.maxBytes)
	require.Error(t, c.commit(context.Background(), testNow))
	require.Equal(t, defaultPositionsMaxBytes/4, c.maxBytes)
	store.putErr = nil
	require.NoError(t, c.commit(context.Background(), testNow))
}

// TestKafkaPositions_RecoversFromATopicThatIsDeletedOrCreatedAgain checks that
// a deleted positions topic, or one deleted and created again, fails only the
// produces until the client looks it up again: the client would otherwise keep
// the old topic's ID and fail every produce, so nothing would commit.
func TestKafkaPositions_RecoversFromATopicThatIsDeletedOrCreatedAgain(t *testing.T) {
	ctx := testContext(t)
	_, kafkaCfg := testkafka.CreateCluster(t, 1, testTopic)
	kafkaCfg.Topic = testTopic + ".positions"
	p, err := newKafkaPositions(kafkaCfg, 0, defaultPositionsMaxBytes, time.Hour, true, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(p.close)
	require.NoError(t, p.ensure(ctx, 1))
	require.NoError(t, p.put(ctx, []byte("first")))
	adm := kadm.NewClient(newTestProducer(t, kafkaCfg))

	putEventually := func(value string) {
		t.Helper()
		require.Eventually(t, func() bool { return p.put(ctx, []byte(value)) == nil }, 20*time.Second, 50*time.Millisecond)
		data, err := p.latest(ctx)
		require.NoError(t, err)
		require.Equal(t, []byte(value), data)
	}

	// Deleted: a produce fails and creates it again.
	_, err = adm.DeleteTopics(ctx, kafkaCfg.Topic)
	require.NoError(t, err)
	putEventually("second")

	// Deleted and created again by someone else, under another ID.
	_, err = adm.DeleteTopics(ctx, kafkaCfg.Topic)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		resp, err := adm.CreateTopic(ctx, 1, -1, nil, kafkaCfg.Topic)
		return err == nil && resp.Err == nil
	}, 10*time.Second, 50*time.Millisecond)
	putEventually("third")
}
