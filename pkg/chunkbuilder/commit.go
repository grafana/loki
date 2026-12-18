package chunkbuilder

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/client"
)

// A skipMap holds the durable positions that a start resumes with. The
// consumers skip each stream's entries before its position, before they
// create the stream, and the walks keep the positions until W passes them, so
// a second restart skips the entries of the streams that this run did not see
// yet. It never changes, so the consumers read it without a lock.
type skipMap struct {
	positions map[uint64]position
	// max is the highest offset of the positions.
	max int64
}

// newSkipMap returns the positions after the start of the record at start, or
// nil if there are none.
func newSkipMap(positions map[uint64]position, start int64) *skipMap {
	m := &skipMap{positions: map[uint64]position{}, max: -1}
	floor := position{offset: start}
	for key, p := range positions {
		if floor.before(p) {
			m.positions[key] = p
			m.max = max(m.max, p.offset)
		}
	}
	if len(m.positions) == 0 {
		return nil
	}
	return m
}

// skip returns how many of the first entries of the record at offset, which
// holds n entries of the stream with key, are durable, so a start skips them.
func (m *skipMap) skip(key uint64, offset int64, n int) int {
	if m == nil || offset > m.max {
		return 0
	}
	p, ok := m.positions[key]
	switch {
	case !ok || offset > p.offset:
		return 0
	case offset < p.offset:
		return n
	default:
		return min(p.index, n)
	}
}

// Where a start resumes.
const (
	startFromRecord         = "record"
	startFromCommitted      = "committed"
	startFromPartitionStart = "partition_start"
	startFromPartitionEnd   = "partition_end"
	startFromCheckpoint     = "checkpoint"
)

// A startPlan is where a start resumes, and what it skips.
type startPlan struct {
	// start is the first offset to consume, and path what decided it.
	start int64
	path  string
	// skips are the durable positions after start, or nil.
	skips *skipMap
	// lost is the number of records before start that retention deleted
	// before they were durable.
	lost int64
	// replayed is the number of records from start to the next offset of
	// the record, which a start consumes again.
	replayed int64
}

// resolveStart returns where a start resumes, from the consumer group's
// committed offset (negative if none), the newest usable positions record
// (nil if none), and the start and end offsets of the partition. With
// fromEnd, every start resumes at the end of the partition, whatever was
// committed or recorded, and skips nothing.
//
// The commit is W - 1 once the record of W is acknowledged, so the record's W
// is at least the committed offset plus one, unless the commit failed after an
// older record or the record was lost. The start takes the higher, and the
// record's positions in any case, since positions only describe what object
// storage holds. Without a record, it resumes after the commit, or at the start
// of the partition, and skips nothing, which costs duplicates, never data.
func resolveStart(committed int64, rec *positionsRecord, partitionStart, partitionEnd int64, fromEnd bool) (startPlan, error) {
	if committed >= 0 && committed+1 > partitionEnd {
		// The reader's client would reset to the end of the partition and skip
		// every record, so fail instead.
		return startPlan{}, fmt.Errorf("the committed offset %d of the consumer group is past the end %d of the partition, as after the topic was recreated: delete the consumer group's offset of the partition", committed, partitionEnd)
	}
	if fromEnd {
		// The records that the partition holds are not wanted.
		return startPlan{start: partitionEnd, path: startFromPartitionEnd}, nil
	}
	plan := startPlan{start: -1, path: startFromPartitionStart}
	if committed >= 0 {
		plan.start, plan.path = committed+1, startFromCommitted
	}
	if rec != nil {
		plan.start = max(plan.start, rec.low)
		plan.path = startFromRecord
	}
	switch {
	case plan.start < 0:
		// Nothing was committed or recorded, so nothing is known to be lost.
		plan.start = partitionStart
	case plan.start < partitionStart:
		// Retention deleted records that were never durable. Failing would not
		// bring them back.
		plan.lost = partitionStart - plan.start
		plan.start = partitionStart
	}
	if rec != nil {
		plan.skips = newSkipMap(rec.positions, plan.start)
		plan.replayed = max(rec.next-plan.start, 0)
	}
	return plan, nil
}

// usableRecord returns why a start with header cannot use rec, the newest
// record of the positions partition, or "" if it can: a record of another
// topic, of a topic that was recreated, of another partition, or of another
// consumer group, which builds into another store, would skip entries that
// are not durable. A record of version 1 has no consumer group.
func usableRecord(rec *positionsRecord, header positionsRecord, partitionEnd int64) string {
	topic, topicID, partition := header.topic, header.topicID, header.partition
	switch {
	case rec.topic != topic:
		return "topic"
	case rec.topicID != topicID:
		return "topic_id"
	case rec.partition != partition:
		return "partition"
	case rec.group != header.group:
		return "consumer_group"
	case rec.low > partitionEnd || rec.next > partitionEnd:
		// The partition lost records after the record was written: the
		// broker has no topic IDs and the topic was recreated, or the log was
		// truncated. New records at the same offsets are not those the
		// positions describe.
		return "past_end"
	}
	return ""
}

// A positionsStore holds the positions records of the chunk-builder's
// partition. A start reads only the newest one.
type positionsStore interface {
	// ensure creates the positions topic if it is missing, and grows it to
	// at least partitions partitions, or, without creation, fails unless it
	// has the chunk-builder's partition.
	ensure(ctx context.Context, partitions int32) error
	// put produces data and returns once every in-sync replica has it.
	put(ctx context.Context, data []byte) error
	// latest returns the newest record, or nil if there is none.
	latest(ctx context.Context) ([]byte, error)
	// maxMessageBytes returns the largest message that the topic accepts,
	// or 0 if it cannot tell.
	maxMessageBytes(ctx context.Context) (int, error)
	// close releases the Kafka client.
	close()
}

// positionsPutTimeout bounds each produce of a positions record, and the
// creation of a topic that it finds missing, so a cluster that does not answer
// fails the attempt instead of blocking the next ones.
const positionsPutTimeout = 30 * time.Second

// positionsLatestTimeout bounds the read of the newest positions record at a
// start, which then fails rather than hang.
const positionsLatestTimeout = time.Minute

// positionsTopicSegment is the segment.ms of a compacted positions topic, so
// compaction keeps about an hour of records besides the newest one.
const positionsTopicSegment = time.Hour

// kafkaPositions implements positionsStore with partition partition of the
// positions topic, keyed by the partition. One chunk-builder writes a
// partition, so the newest record is the last one, whether the topic is
// compacted or not: compaction only bounds what the topic keeps.
type kafkaPositions struct {
	cfg       kafka.Config
	partition int32
	maxBytes  int
	retention time.Duration
	// createTopic creates the topic if it is missing, at the start and when
	// a produce finds it deleted, with at least partitions partitions, as the
	// last ensure asked.
	createTopic bool
	partitions  int32
	writer      *kgo.Client
	// latestTimeout bounds latest.
	latestTimeout time.Duration
	logger        log.Logger
}

func newKafkaPositions(cfg kafka.Config, partition int32, maxBytes int, retention time.Duration, create bool, reg prometheus.Registerer, logger log.Logger) (*kafkaPositions, error) {
	// The brokers must never auto-create the topic, which would give it the
	// cluster's defaults, uncompacted and with a small max message size: with
	// -kafka.auto-create-topic-enabled, the metadata request of ensure would
	// create it before ensure could. ensure creates it, or it must exist.
	cfg.AutoCreateTopicEnabled = false
	writer, err := client.NewWriterClient("chunk-builder-positions", cfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("failed to create the positions writer: %w", err)
	}
	return &kafkaPositions{cfg: cfg, partition: partition, maxBytes: maxBytes, retention: retention, createTopic: create, writer: writer, latestTimeout: positionsLatestTimeout, logger: logger}, nil
}

// ensure implements positionsStore. It creates the topic if it is missing,
// then grows it to the partitions, since another chunk-builder may have
// created it meanwhile with the partitions that it saw, fewer than this one
// needs, and a produce to a partition that the topic lacks always fails.
// Without creation, it only checks that the topic has the chunk-builder's
// partition, so a start fails rather than run without commits.
func (p *kafkaPositions) ensure(ctx context.Context, partitions int32) error {
	partitions = max(partitions, p.partition+1)
	p.partitions = partitions
	adm := kadm.NewClient(p.writer)
	have, err := p.topicPartitions(ctx, adm)
	if err != nil {
		return err
	}
	if !p.createTopic {
		if have <= p.partition {
			return fmt.Errorf("the positions topic %s has no partition %d, and -chunk-builder.positions-topic-create is off, so no positions record could be written: create it with at least %d partitions", p.cfg.Topic, p.partition, p.partition+1)
		}
		return nil
	}
	if have < 0 {
		if err := p.create(ctx, adm, partitions); err != nil {
			return err
		}
		// The client answers a list from what it cached for a few seconds,
		// which says the topic is missing. A topic that is just created may
		// not show yet either, and the next produce that fails on it ensures
		// it again.
		p.writer.PurgeTopicsFromClient(p.cfg.Topic)
		if have, err = p.topicPartitions(ctx, adm); err != nil || have < 0 {
			return nil
		}
	}
	if have >= partitions {
		return nil
	}
	resp, err := adm.UpdatePartitions(ctx, int(partitions), p.cfg.Topic)
	if err == nil {
		err = resp.Error()
	}
	// Another chunk-builder may have grown it meanwhile.
	if err != nil && !errors.Is(err, kerr.InvalidPartitions) {
		return fmt.Errorf("failed to add partitions to the positions topic: %w", err)
	}
	return nil
}

// topicPartitions returns the partitions of the positions topic, or -1 if it
// is missing or its metadata has an error, as a topic that is being created
// may have.
func (p *kafkaPositions) topicPartitions(ctx context.Context, adm *kadm.Client) (int32, error) {
	topics, err := adm.ListTopics(ctx, p.cfg.Topic)
	if err != nil {
		return 0, fmt.Errorf("failed to list the positions topic through -kafka.writer.address %s: %w", p.cfg.WriterConfig.Address, err)
	}
	t, ok := topics[p.cfg.Topic]
	if !ok || t.Err != nil {
		return -1, nil
	}
	return int32(len(t.Partitions)), nil
}

// create creates the topic compacted, with room for a record of the max size.
// A cluster may refuse compaction, or a max.message.bytes that large, as
// clusters whose policies cap it below the max record do, so create tries
// again without what it refused: with the cluster's max.message.bytes, to
// which a start caps records, and with the retention instead of compaction.
// A lost record costs duplicates, never data.
func (p *kafkaPositions) create(ctx context.Context, adm *kadm.Client, partitions int32) error {
	maxMessageBytes := kadm.StringPtr(strconv.Itoa(p.maxBytes + 1<<20))
	compacted := map[string]*string{
		"cleanup.policy": kadm.StringPtr("compact"),
		"segment.ms":     kadm.StringPtr(strconv.FormatInt(positionsTopicSegment.Milliseconds(), 10)),
	}
	retained := map[string]*string{
		"cleanup.policy": kadm.StringPtr("delete"),
		"retention.ms":   kadm.StringPtr(strconv.FormatInt(p.retention.Milliseconds(), 10)),
	}
	attempts := []struct {
		desc    string
		configs map[string]*string
	}{
		{"compacted, with room for the max record", withConfig(compacted, "max.message.bytes", maxMessageBytes)},
		{"compacted, with the cluster's max message size", compacted},
		{"with the retention, with room for the max record", withConfig(retained, "max.message.bytes", maxMessageBytes)},
		{"with the retention, with the cluster's max message size", retained},
	}
	var err error
	for i, a := range attempts {
		resp, cerr := adm.CreateTopic(ctx, partitions, -1, a.configs, p.cfg.Topic)
		if cerr == nil && resp.Err != nil {
			cerr = fmt.Errorf("%w: %s", resp.Err, resp.ErrMessage)
		}
		switch {
		case cerr == nil || errors.Is(cerr, kerr.TopicAlreadyExists):
			return nil
		case errors.Is(cerr, kerr.InvalidConfig) || errors.Is(cerr, kerr.PolicyViolation):
			err = cerr
			if i < len(attempts)-1 {
				level.Warn(p.logger).Log("msg", "the cluster refused the positions topic, so it tries another config", "topic", p.cfg.Topic, "refused", a.desc, "next", attempts[i+1].desc, "retention", p.retention, "err", cerr)
			}
		default:
			return fmt.Errorf("failed to create the positions topic: %w", cerr)
		}
	}
	return fmt.Errorf("failed to create the positions topic: %w", err)
}

// withConfig returns configs with key set to value.
func withConfig(configs map[string]*string, key string, value *string) map[string]*string {
	out := maps.Clone(configs)
	out[key] = value
	return out
}

// put implements positionsStore. A topic that was deleted, or deleted and
// created again, or that has fewer partitions than the chunk-builder's, fails
// the produce, and the client keeps what it knew of the topic, such as its ID
// or its partitions, so it would fail every later one: it fails a produce to
// a partition that it does not know without looking the topic up again. So
// after any failure, put forgets the topic, so the next attempt looks it up
// again, and ensures it: it creates or grows it with creation on, and
// otherwise reports a missing partition.
func (p *kafkaPositions) put(ctx context.Context, data []byte) error {
	rec := &kgo.Record{
		Topic:     p.cfg.Topic,
		Partition: p.partition,
		Key:       []byte(strconv.Itoa(int(p.partition))),
		Value:     data,
	}
	err := p.writer.ProduceSync(ctx, rec).FirstErr()
	if err == nil {
		return nil
	}
	p.writer.PurgeTopicsFromClient(p.cfg.Topic)
	if ensureErr := p.ensure(ctx, p.partitions); ensureErr != nil {
		err = errors.Join(err, ensureErr)
	}
	return err
}

// latest implements positionsStore. It reads the last record of the
// partition, if any is left, within latestTimeout. It lists the partition's
// offsets through the client that fetches the record, since a writer that
// serves another cluster may list offsets that the reader never serves, and a
// record without a value, a tombstone, is no record.
func (p *kafkaPositions) latest(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, p.latestTimeout)
	defer cancel()
	// A registry of its own, since a start may read again in the same process.
	reader, err := client.NewReaderClient("chunk-builder-positions-reader", p.cfg, p.logger, prometheus.NewRegistry())
	if err != nil {
		return nil, fmt.Errorf("failed to create the positions reader: %w", err)
	}
	defer reader.Close()
	adm := kadm.NewClient(reader)
	starts, err := adm.ListStartOffsets(ctx, p.cfg.Topic)
	if err != nil {
		return nil, fmt.Errorf("failed to list the start offsets of the positions topic: %w", err)
	}
	ends, err := adm.ListEndOffsets(ctx, p.cfg.Topic)
	if err != nil {
		return nil, fmt.Errorf("failed to list the end offsets of the positions topic: %w", err)
	}
	start, okStart := starts.Lookup(p.cfg.Topic, p.partition)
	end, okEnd := ends.Lookup(p.cfg.Topic, p.partition)
	if !okStart || !okEnd || errors.Is(start.Err, kerr.UnknownTopicOrPartition) || errors.Is(end.Err, kerr.UnknownTopicOrPartition) {
		return nil, nil
	}
	if start.Err != nil || end.Err != nil {
		return nil, fmt.Errorf("failed to list the offsets of the positions partition: %w", errors.Join(start.Err, end.Err))
	}
	if end.Offset <= start.Offset {
		return nil, nil
	}

	last := end.Offset - 1
	reader.AddConsumePartitions(map[string]map[int32]kgo.Offset{p.cfg.Topic: {p.partition: kgo.NewOffset().At(last)}})
	for {
		fetches := reader.PollFetches(ctx)
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("failed to read the newest positions record, at offset %d: %w", last, err)
		}
		var fetchErr error
		fetches.EachError(func(_ string, _ int32, err error) { fetchErr = errors.Join(fetchErr, err) })
		if fetchErr != nil {
			return nil, fmt.Errorf("failed to fetch the positions record: %w", fetchErr)
		}
		found := false
		var value []byte
		fetches.EachRecord(func(r *kgo.Record) {
			if r.Offset == last {
				found, value = true, r.Value
			}
		})
		if found {
			if len(value) == 0 {
				return nil, nil
			}
			return value, nil
		}
	}
}

// maxMessageBytes implements positionsStore, with the topic's
// max.message.bytes, which a topic that ensure did not create may hold at the
// cluster's default, about 1MB.
func (p *kafkaPositions) maxMessageBytes(ctx context.Context) (int, error) {
	configs, err := kadm.NewClient(p.writer).DescribeTopicConfigs(ctx, p.cfg.Topic)
	if err != nil {
		return 0, err
	}
	rc, err := configs.On(p.cfg.Topic, nil)
	if err != nil {
		return 0, err
	}
	if rc.Err != nil {
		return 0, rc.Err
	}
	for _, c := range rc.Configs {
		if c.Key == "max.message.bytes" && c.Value != nil {
			return strconv.Atoi(*c.Value)
		}
	}
	return 0, nil
}

// positionsRecordSlack is the room in a message for what Kafka adds to a
// positions record.
const positionsRecordSlack = 64 << 10

// recordBytesFor returns the largest positions record, before compression,
// that fits a message of limit bytes, or configured if it is smaller.
func recordBytesFor(limit, configured int) int {
	return min(configured, max(limit-positionsRecordSlack, minPositionsMaxBytes))
}

// close implements positionsStore.
func (p *kafkaPositions) close() {
	p.writer.Close()
}

// A committer makes the low watermark the commit point. Every positions
// interval, and at stop, it walks the streams, produces the positions record,
// and once every in-sync replica has it, commits W - 1. So a start at the
// committed offset plus one, or at the record's W, with its positions, builds
// again every entry that is not durable.
type committer struct {
	builder *builder
	indexer *indexer
	store   positionsStore
	offsets partitionOffsets
	// next is the next offset to consume, which the consumers advance.
	next *atomic.Int64
	// header names the partition and the run in every record.
	header   positionsRecord
	maxBytes int
	// committed is the last offset that the committer committed, or that the
	// start found committed, so a commit never moves back.
	committed int64
	// produced is set once a positions record of this run is acknowledged.
	produced atomic.Bool
	metrics  *metrics
	logger   log.Logger
}

// recorded reports whether a positions record of this run was acknowledged.
func (c *committer) recorded() bool {
	return c.produced.Load()
}

// commit walks the streams at now, produces the positions record and commits
// W - 1. Before the first record is consumed or restored, it does nothing.
func (c *committer) commit(ctx context.Context, now time.Time) error {
	next := c.next.Load()
	if next < 0 {
		return nil
	}
	wm := c.builder.watermark(next, c.indexer.shipped.Load())
	observeWatermark(c.metrics, wm, now)

	rec := c.header
	rec.low, rec.next, rec.lowTime, rec.created, rec.positions = wm.offset, wm.next, wm.recordTime, now, wm.positions
	data, dropped, err := rec.encode(c.maxBytes)
	if err != nil {
		c.metrics.positionsFailures.Inc()
		return err
	}
	if dropped > 0 {
		c.metrics.positionsDropped.Add(float64(dropped))
		level.Warn(c.logger).Log("msg", "the positions record is too large, so it drops the positions nearest the low watermark, whose streams a restart builds again from it", "dropped", dropped, "kept", len(wm.positions)-dropped)
	}
	putCtx, cancel := context.WithTimeout(ctx, positionsPutTimeout)
	err = c.store.put(putCtx, data)
	cancel()
	if err != nil {
		c.metrics.positionsFailures.Inc()
		if errors.Is(err, kerr.MessageTooLarge) && c.maxBytes > minPositionsMaxBytes {
			// The topic accepts smaller messages than the max, so the next
			// record drops more positions.
			c.maxBytes = max(c.maxBytes/2, minPositionsMaxBytes)
			level.Warn(c.logger).Log("msg", "the positions topic refused a record as too large, so the next records are smaller", "max_bytes", c.maxBytes)
		}
		return fmt.Errorf("failed to produce the positions record: %w", err)
	}
	c.produced.Store(true)
	c.metrics.positionsRecords.Inc()
	c.metrics.positionsBytes.Set(float64(len(data)))

	if offset := wm.offset - 1; offset > c.committed {
		if err := c.offsets.commit(ctx, offset); err != nil {
			c.metrics.offsetCommitFailures.Inc()
			return fmt.Errorf("failed to commit offset %d: %w", offset, err)
		}
		c.committed = offset
		c.metrics.committedOffset.Set(float64(offset))
	}
	return nil
}

// observeWatermark sets the metrics of the low watermark wm, found at now.
func observeWatermark(m *metrics, wm watermark, now time.Time) {
	m.lowWatermark.Set(float64(wm.offset))
	m.lowWatermarkLagOffsets.Set(float64(wm.next - wm.offset))
	lag := 0.0
	if wm.pin != "" {
		lag = max(now.Sub(wm.recordTime).Seconds(), 0)
	}
	m.lowWatermarkLagSeconds.Set(lag)
	for _, state := range pinStates {
		pinned := 0.0
		if state == wm.pin {
			pinned = 1
		}
		m.lowWatermarkPinnedBy.WithLabelValues(state).Set(pinned)
	}
	m.positionStreams.Set(float64(len(wm.positions)))
}

// resolveRestore finds where the partition resumes: after the committed
// offset, or at the low watermark of the newest positions record in store if
// it is higher, skipping each stream's entries before its position in the
// record. It commits the start, sets next and the builder's skips, and returns
// the committer of the run, whose records carry header. With fromEnd, the
// start resumes at the end of the partition, and restores no checkpoint.
//
// With checkpoints, it restores the newest checkpoint that the record agrees
// with into the builder, and indexes its pending refs in ix's head, which
// must be reset. It then resumes after the checkpoint, but still commits only
// what the record says, so a lost checkpoint never loses data. It returns the
// restored checkpoint, or nil. The reader must resume at next, not after the
// commit.
func resolveRestore(ctx context.Context, offsets partitionOffsets, store positionsStore, header positionsRecord, b *builder, ix *indexer, next *atomic.Int64, maxBytes int, fromEnd bool, checkpoints *checkpointLoader, logger log.Logger) (*committer, *restoredCheckpoint, error) {
	committed, err := offsets.committed(ctx)
	if err != nil {
		return nil, nil, err
	}
	// A commit names the topic ID it was made on, so a commit of the topic
	// before it was recreated is known. One of an older version, or without
	// topic IDs, names none, and the records tell instead.
	commitTopic, commitNamesTopic, err := offsets.committedTopic(ctx)
	if err != nil {
		return nil, nil, err
	}
	hasIDs := header.topicID != ([16]byte{})
	if committed >= 0 && commitNamesTopic && hasIDs && commitTopic != header.topicID {
		return nil, nil, fmt.Errorf("the committed offset %d of the consumer group was made on another incarnation of the topic, which was recreated: delete the consumer group's offset of the partition", committed)
	}
	commitOfThisTopic := commitNamesTopic && hasIDs
	partitionStart, partitionEnd, err := offsets.bounds(ctx)
	if err != nil {
		return nil, nil, err
	}
	data, err := store.latest(ctx)
	if err != nil {
		return nil, nil, err
	}

	m := b.metrics
	var rec *positionsRecord
	// foreign is a newest record of another incarnation of the topic, of any
	// consumer group, so a commit that names no topic may be the old
	// topic's.
	foreign := false
	if data != nil {
		rec, err = decodePositionsRecord(data)
		reason := ""
		switch {
		case errors.Is(err, errPositionsRecordVersion):
			reason = "version"
		case err != nil:
			reason = "corrupt"
		default:
			reason = usableRecord(rec, header, partitionEnd)
		}
		if err == nil && rec.topic == header.topic && rec.partition == header.partition {
			switch {
			case hasIDs && rec.topicID != ([16]byte{}) && rec.topicID != header.topicID:
				foreign = true
			case !hasIDs && (rec.low > partitionEnd || rec.next > partitionEnd):
				// Without topic IDs, a recreated topic and a truncated log
				// look the same: the partition lost the records after the
				// record.
				foreign = true
			}
		}
		if foreign && committed >= 0 && !commitOfThisTopic {
			// The commit may be the old topic's W - 1: resuming after it
			// would skip the new topic's records before it.
			return nil, nil, fmt.Errorf("the newest positions record is of another incarnation of the topic, which was recreated or lost records, while the consumer group has the committed offset %d, which names no topic: delete the consumer group's offset of the partition", committed)
		}
		if reason != "" {
			// Resuming without it costs duplicates, never data: the commit is
			// the low watermark minus one.
			m.positionsIgnored.WithLabelValues(reason).Inc()
			level.Warn(logger).Log("msg", "ignoring the newest positions record, so the start skips nothing", "reason", reason, "err", err)
			rec = nil
		}
	}
	plan, err := resolveStart(committed, rec, partitionStart, partitionEnd, fromEnd)
	if err != nil {
		return nil, nil, err
	}
	// The commit follows the record, never a checkpoint, which may be lost.
	commitStart := plan.start
	var restored *restoredCheckpoint
	if checkpoints != nil && !fromEnd {
		if restored = checkpoints.load(b, rec, committed, partitionEnd, logger); restored != nil {
			plan = checkpointStart(committed, rec, restored, partitionStart)
			// The restored chunks hold entries from the record's W, which
			// retention may have deleted from the partition since. A commit
			// after the start of the partition would mark them consumed, so
			// a later start without the checkpoint would skip them without
			// counting them as lost.
			commitStart = rec.low
		}
	}
	if plan.lost > 0 {
		m.lostOffsets.Add(float64(plan.lost))
		level.Error(logger).Log("msg", "retention deleted records before their entries were durable", "lost", plan.lost, "partition_start", partitionStart)
	}
	// While the newest record is of the old topic, a commit would look like
	// the old topic's to the next start, so the start commits nothing.
	if start := commitStart - 1; start > committed && !foreign {
		if err := offsets.commit(ctx, start); err != nil {
			if restored != nil {
				restored.release()
			}
			return nil, nil, fmt.Errorf("failed to commit the start: %w", err)
		}
		committed = start
	}
	if restored != nil {
		restored.install(b, ix.head)
	}
	next.Store(plan.start)
	b.skips.Store(plan.skips)
	m.restartStarts.WithLabelValues(plan.path).Inc()
	m.restartReplayedOffsets.Set(float64(plan.replayed))
	m.startOffset.Set(float64(plan.start))
	m.committedOffset.Set(float64(committed))
	skipped := 0
	if plan.skips != nil {
		skipped = len(plan.skips.positions)
	}
	level.Info(logger).Log("msg", "restored the positions of the partition", "path", plan.path, "start", plan.start, "committed", committed, "replayed", plan.replayed, "positions", skipped)
	if restored != nil {
		level.Info(logger).Log("msg", "restored a checkpoint", "seq", restored.seq, "next_offset", restored.header.next, "created", restored.header.created, "streams", len(restored.streams), "dropped_streams", restored.dropped, "chunks", restored.chunks, "pending", restored.pending)
	}

	return &committer{
		builder:   b,
		indexer:   ix,
		store:     store,
		offsets:   offsets,
		next:      next,
		header:    header,
		maxBytes:  maxBytes,
		committed: committed,
		metrics:   m,
		logger:    logger,
	}, restored, nil
}
