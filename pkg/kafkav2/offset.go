package kafkav2

import (
	"context"
	"errors"
	"fmt"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// Special offsets in Kafka that refer to the start or end offset for
// a partition.
const (
	OffsetStart = int64(-2)
	OffsetEnd   = int64(-1)
)

type Committer struct {
	client *kadm.Client
}

// NewCommitter returns a new Committer.
func NewCommitter(client *kadm.Client) *Committer {
	return &Committer{
		client: client,
	}
}

// Commit commits the offset. It returns an error if the offset could not
// be committed.
func (c *Committer) Commit(ctx context.Context, topic string, partition int32, consumerGroup string, offset int64) error {
	offsets := kadm.Offsets{}
	offsets.AddOffset(topic, partition, offset, -1)
	committed, err := c.client.CommitOffsets(ctx, consumerGroup, offsets)
	if err != nil {
		return err
	}
	if !committed.Ok() {
		return committed.Error()
	}
	return nil
}

type GroupCommitter struct {
	topic         string
	consumerGroup string
	*Committer
}

// NewGroupCommitter returns a new GroupCommitter.
func NewGroupCommitter(client *kadm.Client, topic string, consumerGroup string) *GroupCommitter {
	return &GroupCommitter{
		topic:         topic,
		consumerGroup: consumerGroup,
		Committer:     NewCommitter(client),
	}
}

// Commit commits the offset. It returns an error if the offset could not
// be committed.
func (c *GroupCommitter) Commit(ctx context.Context, partition int32, offset int64) error {
	return c.Committer.Commit(ctx, c.topic, partition, c.consumerGroup, offset)
}

type OffsetReader struct {
	adm    *kadm.Client
	client *kgo.Client
	topic  string
}

// NewOffsetReader returns a new OffsetReader.
func NewOffsetReader(client *kgo.Client, topic string) *OffsetReader {
	return &OffsetReader{
		adm:    kadm.NewClient(client),
		client: client,
		topic:  topic,
	}
}

// LastCommittedOffset returns the last committed offset of consumerGroup for
// the partition. The offset is -1 if the group has no committed offset for the
// partition.
func (r *OffsetReader) LastCommittedOffset(ctx context.Context, consumerGroup string, partition int32) (int64, error) {
	offsets, err := r.LastCommittedOffsets(ctx, consumerGroup, []int32{partition})
	if err != nil {
		return 0, err
	}
	return offsets[partition], nil
}

// ResumeOffset returns the next offset for consumerGroup to consume from the
// partition.
func (r *OffsetReader) ResumeOffset(ctx context.Context, consumerGroup string, partition int32) (int64, error) {
	lastCommittedOffset, err := r.LastCommittedOffset(ctx, consumerGroup, partition)
	if err != nil {
		return 0, fmt.Errorf("failed to fetch last committed offset: %w", err)
	}
	initialOffset := OffsetStart
	if lastCommittedOffset >= 0 {
		initialOffset = lastCommittedOffset + 1
	}
	return initialOffset, nil
}

// StartOffsets returns the start offset of each partition, keyed by
// partition. The start offset is the offset of the oldest record that
// retention has not deleted. It equals the end offset if the partition has no
// records left.
func (r *OffsetReader) StartOffsets(ctx context.Context) (map[int32]int64, error) {
	listed, err := r.adm.ListStartOffsets(ctx, r.topic)
	return r.listedOffsets(listed, err)
}

// EndOffsets returns the end offset of each partition, keyed by partition.
func (r *OffsetReader) EndOffsets(ctx context.Context) (map[int32]int64, error) {
	listed, err := r.adm.ListEndOffsets(ctx, r.topic)
	return r.listedOffsets(listed, err)
}

// listedOffsets returns an error if any partition failed. A partial result
// would make some partitions look empty.
func (r *OffsetReader) listedOffsets(listed kadm.ListedOffsets, err error) (map[int32]int64, error) {
	if err != nil {
		return nil, err
	}
	if err := listed.Error(); err != nil {
		return nil, err
	}
	offsets := make(map[int32]int64, len(listed[r.topic]))
	for partition, o := range listed[r.topic] {
		offsets[partition] = o.Offset
	}
	return offsets, nil
}

// noCommittedOffset is the offset that OffsetFetch returns for a partition
// with no committed offset.
const noCommittedOffset = int64(-1)

// CommittedOffset is one partition's committed offset and the metadata stored
// with it. Offset is -1 when the group has no commit. Metadata is empty when
// none was stored.
type CommittedOffset struct {
	Offset   int64
	Metadata string
}

// LastCommittedOffsets returns the last committed offset of consumerGroup for
// each of the partitions, keyed by partition.
//
// The offset is -1 if the group has no committed offset for the partition.
// Metadata stored with the commit is available from CommittedOffsets.
func (r *OffsetReader) LastCommittedOffsets(ctx context.Context, consumerGroup string, partitions []int32) (map[int32]int64, error) {
	commits, err := r.CommittedOffsets(ctx, consumerGroup, partitions)
	if err != nil {
		return nil, err
	}
	offsets := make(map[int32]int64, len(commits))
	for partition, commit := range commits {
		offsets[partition] = commit.Offset
	}
	return offsets, nil
}

// CommittedOffsets returns the last committed offset and metadata of
// consumerGroup for each of the partitions, keyed by partition.
//
// The offset is -1 if the group has no committed offset for the partition.
func (r *OffsetReader) CommittedOffsets(ctx context.Context, consumerGroup string, partitions []int32) (map[int32]CommittedOffset, error) {
	offsets := make(map[int32]CommittedOffset, len(partitions))
	if len(partitions) == 0 {
		return offsets, nil
	}
	// The broker omits the partitions of a group that does not exist.
	for _, partition := range partitions {
		offsets[partition] = CommittedOffset{Offset: noCommittedOffset}
	}
	// Name the partitions rather than ask for every committed offset of the
	// group. That keeps the load on the broker low.
	topic := kmsg.NewOffsetFetchRequestGroupTopic()
	topic.Topic = r.topic
	topic.Partitions = partitions
	reqGroup := kmsg.NewOffsetFetchRequestGroup()
	reqGroup.Group = consumerGroup
	reqGroup.Topics = []kmsg.OffsetFetchRequestGroupTopic{topic}
	req := kmsg.NewPtrOffsetFetchRequest()
	req.Groups = []kmsg.OffsetFetchRequestGroup{reqGroup}

	for _, shard := range r.client.RequestSharded(ctx, req) {
		if shard.Err != nil {
			return nil, shard.Err
		}
		fetchRes, ok := shard.Resp.(*kmsg.OffsetFetchResponse)
		if !ok {
			return nil, errors.New("unexpected response type")
		}
		for _, group := range fetchRes.Groups {
			if err := groupError(group.ErrorCode); err != nil {
				return nil, fmt.Errorf("failed to fetch offsets of group %s: %w", group.Group, err)
			}
			for _, topic := range group.Topics {
				for _, partitionRes := range topic.Partitions {
					if err := kerr.ErrorForCode(partitionRes.ErrorCode); err != nil {
						return nil, fmt.Errorf("failed to fetch offset of group %s: %w", group.Group, err)
					}
					commit := CommittedOffset{Offset: partitionRes.Offset}
					if partitionRes.Metadata != nil {
						commit.Metadata = *partitionRes.Metadata
					}
					offsets[partitionRes.Partition] = commit
				}
			}
		}
	}
	return offsets, nil
}

// groupError returns the error for the error code of a group in an
// OffsetFetch response. A group that does not exist has no committed offsets,
// so GROUP_ID_NOT_FOUND is not an error.
func groupError(code int16) error {
	err := kerr.ErrorForCode(code)
	if errors.Is(err, kerr.GroupIDNotFound) {
		return nil
	}
	return err
}
