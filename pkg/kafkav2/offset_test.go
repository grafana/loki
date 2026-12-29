package kafkav2

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// This test asserts that the correct offset is committed for the intended
// topic, partition and consumer group, and that no offsets are incorrectly
// committed for any other topics, partitions or consumer groups.
func TestCommitter_Commit(t *testing.T) {
	const (
		testTopic         = "test-topic"
		testConsumerGroup = "test-consumer-group"
	)
	ctx := t.Context()
	// Create a fake cluster for the test.
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, testTopic))
	require.NoError(t, err)
	t.Cleanup(cluster.Close)
	client := mustKafkaClient(t, cluster.ListenAddrs()[0])
	adm := kadm.NewClient(client)

	// There should be no committed offsets.
	offsets, err := adm.FetchOffsets(ctx, testConsumerGroup)
	require.Equal(t, kerr.GroupIDNotFound, err)
	require.Nil(t, offsets)

	// Commit an offset, it should succeed.
	m := NewCommitter(adm)
	require.NoError(t, m.Commit(ctx, testTopic, 0, testConsumerGroup, 100))

	// Check that the offset was committed.
	offsets, err = adm.FetchOffsets(ctx, testConsumerGroup)
	require.NoError(t, err)
	topicOffsets, ok := offsets[testTopic]
	require.True(t, ok)
	require.Len(t, topicOffsets, 1)
	offset := topicOffsets[0]
	require.Equal(t, testTopic, offset.Topic)
	require.Equal(t, int32(0), offset.Partition)
	require.Equal(t, int64(100), offset.At)

	// No other consumer groups should exist. If they do, we have somehow
	// committed offsets for the wrong consumer group.
	groups, err := adm.ListGroups(ctx)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Contains(t, groups, testConsumerGroup)
}

func TestGroupCommitter_Commit(t *testing.T) {
	const (
		testTopic         = "test-topic"
		testConsumerGroup = "test-consumer-group"
	)
	ctx := t.Context()
	// Create a fake cluster for the test.
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, testTopic))
	require.NoError(t, err)
	t.Cleanup(cluster.Close)
	client := mustKafkaClient(t, cluster.ListenAddrs()[0])
	adm := kadm.NewClient(client)
	m := NewGroupCommitter(adm, testTopic, testConsumerGroup)

	// Commit an offset, it should succeed.
	require.NoError(t, m.Commit(ctx, 0, 100))

	// Check that the offset was committed.
	offsets, err := adm.FetchOffsets(ctx, testConsumerGroup)
	require.NoError(t, err)
	topicOffsets, ok := offsets[testTopic]
	require.True(t, ok)
	require.Len(t, topicOffsets, 1)
	offset := topicOffsets[0]
	require.Equal(t, testTopic, offset.Topic)
	require.Equal(t, int32(0), offset.Partition)
	require.Equal(t, int64(100), offset.At)

	// No other consumer groups should exist. If they do, we have somehow
	// committed offsets for the wrong consumer group.
	groups, err := adm.ListGroups(ctx)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Contains(t, groups, testConsumerGroup)
}

func TestOffsetReader_LastCommittedOffset(t *testing.T) {
	const (
		testTopic         = "test-topic"
		testConsumerGroup = "test-consumer-group"
	)

	t.Run("returns -1 when the group does not exist", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 1)
		offset, err := NewOffsetReader(client, testTopic).LastCommittedOffset(t.Context(), testConsumerGroup, 0)
		require.NoError(t, err)
		require.Equal(t, noCommittedOffset, offset)
	})

	t.Run("returns -1 when the group committed only another partition", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 2)
		require.NoError(t, NewCommitter(kadm.NewClient(client)).Commit(t.Context(), testTopic, 0, testConsumerGroup, 100))
		offset, err := NewOffsetReader(client, testTopic).LastCommittedOffset(t.Context(), testConsumerGroup, 1)
		require.NoError(t, err)
		require.Equal(t, noCommittedOffset, offset)
	})

	t.Run("returns the committed offset", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 1)
		require.NoError(t, NewCommitter(kadm.NewClient(client)).Commit(t.Context(), testTopic, 0, testConsumerGroup, 100))
		offset, err := NewOffsetReader(client, testTopic).LastCommittedOffset(t.Context(), testConsumerGroup, 0)
		require.NoError(t, err)
		require.Equal(t, int64(100), offset)
	})

	t.Run("requests only the given partition of the group", func(t *testing.T) {
		cluster, client := newTestCluster(t, testTopic, 2)
		requested := recordOffsetFetches(cluster)
		_, err := NewOffsetReader(client, testTopic).LastCommittedOffset(t.Context(), testConsumerGroup, 1)
		require.NoError(t, err)
		require.Equal(t, map[string][]int32{testConsumerGroup: {1}}, requested())
	})

	t.Run("returns an error when the broker denies access to the group", func(t *testing.T) {
		cluster, client := newTestCluster(t, testTopic, 1)
		denyNextOffsetFetch(cluster)
		_, err := NewOffsetReader(client, testTopic).LastCommittedOffset(t.Context(), testConsumerGroup, 0)
		require.ErrorIs(t, err, kerr.GroupAuthorizationFailed)
	})
}

func TestOffsetReader_ResumeOffset(t *testing.T) {
	const (
		testTopic         = "test-topic"
		testConsumerGroup = "test-consumer-group"
	)

	t.Run("returns the start offset when the group does not exist", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 1)
		offset, err := NewOffsetReader(client, testTopic).ResumeOffset(t.Context(), testConsumerGroup, 0)
		require.NoError(t, err)
		require.Equal(t, OffsetStart, offset)
	})

	t.Run("returns the start offset when the group committed only another partition", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 2)
		require.NoError(t, NewCommitter(kadm.NewClient(client)).Commit(t.Context(), testTopic, 0, testConsumerGroup, 100))
		offset, err := NewOffsetReader(client, testTopic).ResumeOffset(t.Context(), testConsumerGroup, 1)
		require.NoError(t, err)
		require.Equal(t, OffsetStart, offset)
	})

	t.Run("returns the offset after the committed offset", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 1)
		require.NoError(t, NewCommitter(kadm.NewClient(client)).Commit(t.Context(), testTopic, 0, testConsumerGroup, 100))
		offset, err := NewOffsetReader(client, testTopic).ResumeOffset(t.Context(), testConsumerGroup, 0)
		require.NoError(t, err)
		require.Equal(t, int64(101), offset)
	})

	t.Run("returns an error when the broker denies access to the group", func(t *testing.T) {
		cluster, client := newTestCluster(t, testTopic, 1)
		denyNextOffsetFetch(cluster)
		_, err := NewOffsetReader(client, testTopic).ResumeOffset(t.Context(), testConsumerGroup, 0)
		require.ErrorIs(t, err, kerr.GroupAuthorizationFailed)
	})
}

func TestOffsetReader_StartOffsets(t *testing.T) {
	const testTopic = "test-topic"

	t.Run("returns zero for each partition when no records were deleted", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 3)
		produceTo(t, client, testTopic, 1, 3)
		offsets, err := NewOffsetReader(client, testTopic).StartOffsets(t.Context())
		require.NoError(t, err)
		require.Equal(t, map[int32]int64{0: 0, 1: 0, 2: 0}, offsets)
	})

	t.Run("returns the offset after the deleted records of each partition", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 3)
		produceTo(t, client, testTopic, 1, 3)
		produceTo(t, client, testTopic, 2, 5)
		deleteRecords(t, client, testTopic, 1, 2)
		deleteRecords(t, client, testTopic, 2, 5)
		offsets, err := NewOffsetReader(client, testTopic).StartOffsets(t.Context())
		require.NoError(t, err)
		require.Equal(t, map[int32]int64{0: 0, 1: 2, 2: 5}, offsets)
	})

	t.Run("returns an error when the topic does not exist", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 1)
		_, err := NewOffsetReader(client, "other-topic").StartOffsets(t.Context())
		require.ErrorIs(t, err, kerr.UnknownTopicOrPartition)
	})
}

func TestOffsetReader_EndOffsets(t *testing.T) {
	const testTopic = "test-topic"

	t.Run("returns zero for each partition when no records were produced", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 3)
		offsets, err := NewOffsetReader(client, testTopic).EndOffsets(t.Context())
		require.NoError(t, err)
		require.Equal(t, map[int32]int64{0: 0, 1: 0, 2: 0}, offsets)
	})

	t.Run("returns the offset after the last record of each partition", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 3)
		produceTo(t, client, testTopic, 0, 1)
		produceTo(t, client, testTopic, 2, 4)
		offsets, err := NewOffsetReader(client, testTopic).EndOffsets(t.Context())
		require.NoError(t, err)
		require.Equal(t, map[int32]int64{0: 1, 1: 0, 2: 4}, offsets)
	})

	t.Run("returns an error when the topic does not exist", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 1)
		_, err := NewOffsetReader(client, "other-topic").EndOffsets(t.Context())
		require.ErrorIs(t, err, kerr.UnknownTopicOrPartition)
	})
}

func TestOffsetReader_LastCommittedOffsets(t *testing.T) {
	const testTopic = "test-topic"

	commit := func(t *testing.T, client *kgo.Client, group string, partition int32, offset int64) {
		t.Helper()
		require.NoError(t, NewCommitter(kadm.NewClient(client)).Commit(t.Context(), testTopic, partition, group, offset))
	}

	t.Run("returns an empty result when no partitions are given", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 1)
		offsets, err := NewOffsetReader(client, testTopic).LastCommittedOffsets(t.Context(), "group-0", nil)
		require.NoError(t, err)
		require.Empty(t, offsets)
	})

	t.Run("returns the committed offset of each partition", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 3)
		commit(t, client, "group-0", 0, 4)
		commit(t, client, "group-0", 2, 0)
		offsets, err := NewOffsetReader(client, testTopic).LastCommittedOffsets(t.Context(), "group-0", []int32{0, 2})
		require.NoError(t, err)
		require.Equal(t, map[int32]int64{0: 4, 2: 0}, offsets)
	})

	t.Run("returns -1 when the group does not exist", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 1)
		offsets, err := NewOffsetReader(client, testTopic).LastCommittedOffsets(t.Context(), "group-0", []int32{0})
		require.NoError(t, err)
		require.Equal(t, map[int32]int64{0: noCommittedOffset}, offsets)
	})

	t.Run("returns -1 when the group committed only another partition", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 2)
		commit(t, client, "group-0", 1, 4)
		offsets, err := NewOffsetReader(client, testTopic).LastCommittedOffsets(t.Context(), "group-0", []int32{0})
		require.NoError(t, err)
		require.Equal(t, map[int32]int64{0: noCommittedOffset}, offsets)
	})

	t.Run("requests only the given partitions of the group", func(t *testing.T) {
		cluster, client := newTestCluster(t, testTopic, 3)
		requested := recordOffsetFetches(cluster)
		_, err := NewOffsetReader(client, testTopic).LastCommittedOffsets(t.Context(), "group-0", []int32{0, 2})
		require.NoError(t, err)
		require.Equal(t, map[string][]int32{"group-0": {0, 2}}, requested())
	})

	t.Run("returns -1 for a partition the group did not commit when it committed another", func(t *testing.T) {
		_, client := newTestCluster(t, testTopic, 3)
		commit(t, client, "group-0", 0, 4)
		offsets, err := NewOffsetReader(client, testTopic).LastCommittedOffsets(t.Context(), "group-0", []int32{0, 1})
		require.NoError(t, err)
		require.Equal(t, map[int32]int64{0: 4, 1: noCommittedOffset}, offsets)
	})

	t.Run("returns an error when the broker denies access to a group", func(t *testing.T) {
		cluster, client := newTestCluster(t, testTopic, 1)
		denyNextOffsetFetch(cluster)
		_, err := NewOffsetReader(client, testTopic).LastCommittedOffsets(t.Context(), "group-0", []int32{0})
		require.ErrorIs(t, err, kerr.GroupAuthorizationFailed)
	})
}

func TestOffsetReader_CommittedOffsets(t *testing.T) {
	const testTopic = "test-topic"
	_, client := newTestCluster(t, testTopic, 2)

	offsets := kadm.Offsets{}
	offsets.Add(kadm.Offset{
		Topic: testTopic, Partition: 0, At: 4, LeaderEpoch: -1,
		Metadata: "1795982400000000000",
	})
	require.NoError(t, kadm.NewClient(client).CommitAllOffsets(t.Context(), "group-0", offsets))

	got, err := NewOffsetReader(client, testTopic).CommittedOffsets(t.Context(), "group-0", []int32{0, 1})
	require.NoError(t, err)
	require.Equal(t, CommittedOffset{Offset: 4, Metadata: "1795982400000000000"}, got[0])
	require.Equal(t, CommittedOffset{Offset: noCommittedOffset}, got[1])
}

// newTestCluster returns a fake cluster with one topic of the given number of
// partitions, and a client for it.
func newTestCluster(t *testing.T, topic string, partitions int32) (*kfake.Cluster, *kgo.Client) {
	t.Helper()
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(partitions, topic))
	require.NoError(t, err)
	t.Cleanup(cluster.Close)
	return cluster, mustKafkaClient(t, cluster.ListenAddrs()[0])
}

func produceTo(t *testing.T, client *kgo.Client, topic string, partition int32, n int) {
	t.Helper()
	for range n {
		res := client.ProduceSync(t.Context(), &kgo.Record{
			Topic:     topic,
			Partition: partition,
			Value:     []byte("foo"),
			Timestamp: time.Now(),
		})
		require.NoError(t, res.FirstErr())
	}
}

// deleteRecords moves the start offset of the partition to offset, as
// retention does.
func deleteRecords(t *testing.T, client *kgo.Client, topic string, partition int32, offset int64) {
	t.Helper()
	offsets := kadm.Offsets{}
	offsets.AddOffset(topic, partition, offset, -1)
	res, err := kadm.NewClient(client).DeleteRecords(t.Context(), offsets)
	require.NoError(t, err)
	require.NoError(t, res.Error())
}

// denyNextOffsetFetch makes the cluster answer the next OffsetFetch request
// with GROUP_AUTHORIZATION_FAILED for every group in it.
func denyNextOffsetFetch(cluster *kfake.Cluster) {
	cluster.ControlKey(kmsg.OffsetFetch.Int16(), func(kreq kmsg.Request) (kmsg.Response, error, bool) {
		req := kreq.(*kmsg.OffsetFetchRequest)
		resp := req.ResponseKind().(*kmsg.OffsetFetchResponse)
		for _, g := range req.Groups {
			rg := kmsg.NewOffsetFetchResponseGroup()
			rg.Group = g.Group
			rg.ErrorCode = kerr.GroupAuthorizationFailed.Code
			resp.Groups = append(resp.Groups, rg)
		}
		return resp, nil, true
	})
}

// recordOffsetFetches records the partitions that OffsetFetch requests name,
// keyed by group. A group that asks for all of its committed offsets, with
// null topics, maps to nil. The cluster still handles every request.
func recordOffsetFetches(cluster *kfake.Cluster) func() map[string][]int32 {
	var (
		mu        sync.Mutex
		requested = map[string][]int32{}
	)
	cluster.ControlKey(kmsg.OffsetFetch.Int16(), func(kreq kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		mu.Lock()
		defer mu.Unlock()
		for _, g := range kreq.(*kmsg.OffsetFetchRequest).Groups {
			if g.Topics == nil {
				requested[g.Group] = nil
			}
			for _, topic := range g.Topics {
				requested[g.Group] = append(requested[g.Group], topic.Partitions...)
			}
		}
		return nil, nil, false
	})
	return func() map[string][]int32 {
		mu.Lock()
		defer mu.Unlock()
		return requested
	}
}
