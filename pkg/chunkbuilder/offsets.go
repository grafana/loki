package chunkbuilder

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	dslog "github.com/grafana/dskit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka/partition"
)

// partitionCheckBackoff retries the partition check for about a minute, while
// a topic that is auto-created gets its partitions.
var partitionCheckBackoff = backoff.Config{
	MinBackoff: 100 * time.Millisecond,
	MaxBackoff: 5 * time.Second,
	MaxRetries: 15,
}

// offsetLagPollInterval is how often the chunk-builder fetches the end offset
// of its partition for the offset lag.
const offsetLagPollInterval = 10 * time.Second

// partitionOffsets reads the offsets of the chunk-builder's partition.
type partitionOffsets interface {
	// check returns nil once the topic has the partition.
	check(ctx context.Context) error
	// lag returns the number of records of the partition from next, the next
	// offset to consume, to the end of the partition. A negative next means
	// nothing was consumed yet, so it starts where the reader resumes.
	lag(ctx context.Context, next int64) (int64, error)
	// committed returns the consumer group's committed offset of the
	// partition, or a negative offset if there is none.
	committed(ctx context.Context) (int64, error)
	// committedTopic returns the ID of the topic that the committed offset
	// was made on, which commit puts in its metadata, or false if it names
	// none, as a commit of an older version or without topic IDs.
	committedTopic(ctx context.Context) ([16]byte, bool, error)
	// bounds returns the start offset of the partition, which retention
	// moves, and its end offset, the offset of the next record produced.
	bounds(ctx context.Context) (start, end int64, err error)
	// commit commits offset to the consumer group, as the partition reader's
	// committer does, with the ID of the topic that describe found in its
	// metadata.
	commit(ctx context.Context, offset int64) error
	// describe returns the ID of the topic, all zeros if the brokers have no
	// topic IDs, and its number of partitions.
	describe(ctx context.Context) (id [16]byte, partitions int32, err error)
	// close releases the Kafka client.
	close()
}

// kafkaOffsets implements partitionOffsets with one Kafka client, which the
// partition check and every offset lag poll share.
type kafkaOffsets struct {
	client     *kgo.Client
	manager    *partition.KafkaOffsetManager
	topic      string
	partition  int32
	autoCreate bool
	// topicID is the ID of the topic, once describe found it, which commits
	// carry.
	topicID [16]byte
}

// commitTopicPrefix starts the metadata of a commit that names its topic ID.
const commitTopicPrefix = "topic-id="

// check implements partitionOffsets.
func (o *kafkaOffsets) check(ctx context.Context) error {
	return checkPartition(ctx, o.client, o.topic, o.partition, o.autoCreate)
}

// lag implements partitionOffsets. It fetches the offsets the way the
// partition reader does when it catches up at startup.
func (o *kafkaOffsets) lag(ctx context.Context, next int64) (int64, error) {
	end, err := o.manager.PartitionOffset(ctx, o.partition, partition.KafkaEndOffset)
	if err != nil {
		return 0, fmt.Errorf("failed to fetch the end offset: %w", err)
	}
	if next < 0 {
		// The reader resumes after the committed offset, or from the start of
		// the partition.
		committed, err := o.manager.LastCommittedOffset(ctx, o.partition)
		if err != nil {
			return 0, fmt.Errorf("failed to fetch the committed offset: %w", err)
		}
		if committed >= 0 {
			next = committed + 1
		} else if next, err = o.manager.PartitionOffset(ctx, o.partition, partition.KafkaStartOffset); err != nil {
			return 0, fmt.Errorf("failed to fetch the start offset: %w", err)
		}
	}
	return max(end-next, 0), nil
}

// committed implements partitionOffsets.
func (o *kafkaOffsets) committed(ctx context.Context) (int64, error) {
	offset, err := o.manager.LastCommittedOffset(ctx, o.partition)
	if err != nil {
		return 0, fmt.Errorf("failed to fetch the committed offset: %w", err)
	}
	return offset, nil
}

// bounds implements partitionOffsets.
func (o *kafkaOffsets) bounds(ctx context.Context) (int64, int64, error) {
	start, err := o.manager.PartitionOffset(ctx, o.partition, partition.KafkaStartOffset)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to fetch the start offset: %w", err)
	}
	end, err := o.manager.PartitionOffset(ctx, o.partition, partition.KafkaEndOffset)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to fetch the end offset: %w", err)
	}
	return start, end, nil
}

// commit implements partitionOffsets.
func (o *kafkaOffsets) commit(ctx context.Context, offset int64) error {
	metadata := ""
	if o.topicID != ([16]byte{}) {
		metadata = commitTopicPrefix + hex.EncodeToString(o.topicID[:])
	}
	toCommit := kadm.Offsets{}
	toCommit.Add(kadm.Offset{Topic: o.topic, Partition: o.partition, At: offset, LeaderEpoch: -1, Metadata: metadata})
	committed, err := kadm.NewClient(o.client).CommitOffsets(ctx, o.manager.ConsumerGroup(), toCommit)
	if err != nil {
		return err
	}
	return committed.Error()
}

// committedTopic implements partitionOffsets.
func (o *kafkaOffsets) committedTopic(ctx context.Context) ([16]byte, bool, error) {
	resp, err := kadm.NewClient(o.client).FetchOffsets(ctx, o.manager.ConsumerGroup())
	if errors.Is(err, kerr.GroupIDNotFound) {
		// A group that never committed.
		return [16]byte{}, false, nil
	}
	if err != nil {
		return [16]byte{}, false, fmt.Errorf("failed to fetch the committed offset: %w", err)
	}
	r, ok := resp.Lookup(o.topic, o.partition)
	if !ok || r.Err != nil || !strings.HasPrefix(r.Metadata, commitTopicPrefix) {
		return [16]byte{}, false, nil
	}
	b, err := hex.DecodeString(strings.TrimPrefix(r.Metadata, commitTopicPrefix))
	if err != nil || len(b) != 16 {
		return [16]byte{}, false, nil
	}
	return [16]byte(b), true, nil
}

// describe implements partitionOffsets.
func (o *kafkaOffsets) describe(ctx context.Context) ([16]byte, int32, error) {
	topics, err := kadm.NewClient(o.client).ListTopics(ctx, o.topic)
	if err != nil {
		return [16]byte{}, 0, fmt.Errorf("failed to describe the topic: %w", err)
	}
	t, ok := topics[o.topic]
	if !ok {
		return [16]byte{}, 0, fmt.Errorf("the topic %s is missing", o.topic)
	}
	if t.Err != nil {
		return [16]byte{}, 0, fmt.Errorf("failed to describe the topic: %w", t.Err)
	}
	o.topicID = t.ID
	return t.ID, int32(len(t.Partitions)), nil
}

// close implements partitionOffsets.
func (o *kafkaOffsets) close() {
	o.client.Close()
}

// checkPartition returns nil once the topic has the partition. With
// autoCreate, it asks the brokers to create a missing topic, as consumers and
// producers do, and retries while the topic gets its partitions. Without the
// check, the reader of a missing topic or partition would wait for it forever.
func checkPartition(ctx context.Context, c *kgo.Client, topic string, partition int32, autoCreate bool) error {
	b := backoff.New(ctx, partitionCheckBackoff)
	var lastErr error
	for b.Ongoing() {
		n, err := topicPartitions(ctx, c, topic, autoCreate)
		switch {
		case err == nil && partition < n:
			return nil
		case err == nil:
			return fmt.Errorf("the topic %s has no partition %d, only %d partitions", topic, partition, n)
		case errors.Is(err, kerr.UnknownTopicOrPartition) && !autoCreate:
			return fmt.Errorf("the topic %s does not exist, and topic auto-creation is disabled", topic)
		}
		lastErr = err
		b.Wait()
	}
	if lastErr == nil {
		// The backoff stops without an attempt when ctx is already canceled.
		lastErr = b.Err()
	}
	return fmt.Errorf("failed to check that the topic %s has partition %d: %w", topic, partition, lastErr)
}

// topicPartitions returns the number of partitions of topic.
func topicPartitions(ctx context.Context, c *kgo.Client, topic string, autoCreate bool) (int32, error) {
	req := kmsg.NewPtrMetadataRequest()
	t := kmsg.NewMetadataRequestTopic()
	t.Topic = kmsg.StringPtr(topic)
	req.Topics = append(req.Topics, t)
	req.AllowAutoTopicCreation = autoCreate
	resp, err := req.RequestWith(ctx, c)
	if err != nil {
		return 0, err
	}
	if len(resp.Topics) != 1 {
		return 0, fmt.Errorf("the metadata response has %d topics", len(resp.Topics))
	}
	if err := kerr.ErrorForCode(resp.Topics[0].ErrorCode); err != nil {
		return 0, err
	}
	return int32(len(resp.Topics[0].Partitions)), nil
}

// lagLoop sets lag to the offset lag of the partition right away, then every
// interval until ctx ends. next is the next offset to consume, or -1 before
// the first record. A failed poll leaves lag as it was and increments
// failures, so a stale lag can be told from a lag of 0.
func lagLoop(ctx context.Context, offsets partitionOffsets, next *atomic.Int64, lag prometheus.Gauge, failures prometheus.Counter, interval time.Duration, logger log.Logger) {
	failureLogger := dslog.NewRateLimitedLogger(logger, failureLogsPerSecond, failureLogsBurst, nil)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		l, err := offsets.lag(ctx, next.Load())
		switch {
		case err == nil:
			lag.Set(float64(l))
		case ctx.Err() == nil:
			failures.Inc()
			level.Warn(failureLogger).Log("msg", "failed to fetch the offset lag", "err", err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}
