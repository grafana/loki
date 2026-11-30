package chunkbuilder

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
)

func TestCheckpointStore_CreatesReadsAndFindsTheLatest(t *testing.T) {
	ctx := context.Background()
	store := newCheckpointStore(objstore.NewInMemBucket(), DefaultCheckpointPathPrefix, testTopic, 3)

	latest, err := store.latest(ctx)
	require.NoError(t, err)
	require.Nil(t, latest, "no checkpoint yet")

	for seq := uint64(1); seq <= 11; seq++ {
		require.NoError(t, store.create(ctx, &checkpoint{Version: checkpointVersion, Topic: testTopic, Partition: 3, Seq: seq, Attempt: "a", NextOffset: int64(seq * 10)}))
	}
	err = store.create(ctx, &checkpoint{Version: checkpointVersion, Seq: 4, Attempt: "b"})
	require.ErrorIs(t, err, errCheckpointExists, "a second writer of a sequence number loses")

	latest, err = store.latest(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(11), latest.Seq, "the highest sequence number, not the last name in another order")
	require.Equal(t, int64(110), latest.NextOffset)

	got, err := store.read(ctx, 4)
	require.NoError(t, err)
	require.Equal(t, "a", got.Attempt)
	_, err = store.read(ctx, 12)
	require.ErrorIs(t, err, errCheckpointNotFound)

	require.Equal(t, "chunk-builder-checkpoints/replay/3/checkpoints/00000000000000000004.json", store.checkpointKey(4))
}

func TestCheckpointStore_RejectsAnotherVersion(t *testing.T) {
	ctx := context.Background()
	bkt := objstore.NewInMemBucket()
	store := newCheckpointStore(bkt, DefaultCheckpointPathPrefix, testTopic, 0)
	require.NoError(t, bkt.Upload(ctx, store.checkpointKey(1), strings.NewReader(`{"version": 2, "seq": 1}`)))

	_, err := store.latest(ctx)
	require.ErrorContains(t, err, "has version 2, but this chunk-builder reads version 1")
}

func TestCheckpointStore_ProbesConditionalWrites(t *testing.T) {
	ctx := context.Background()
	store := newCheckpointStore(objstore.NewInMemBucket(), DefaultCheckpointPathPrefix, testTopic, 0)
	require.NoError(t, store.probe(ctx), "the first start creates the probe")
	require.NoError(t, store.probe(ctx), "later starts find it")

	ignoring := newCheckpointStore(ignoringBucket{objstore.NewInMemBucket()}, DefaultCheckpointPathPrefix, testTopic, 0)
	require.ErrorIs(t, ignoring.probe(ctx), errConditionIgnored)
}

// ignoringBucket claims to support conditional writes, but ignores them, as
// some S3-compatible stores do.
type ignoringBucket struct {
	*objstore.InMemBucket
}

func (b ignoringBucket) Upload(ctx context.Context, name string, r io.Reader, _ ...objstore.ObjectUploadOption) error {
	return b.InMemBucket.Upload(ctx, name, r)
}

func TestCheckpointStore_ChecksTheSnapshotParts(t *testing.T) {
	ctx := context.Background()
	bkt := objstore.NewInMemBucket()
	store := newCheckpointStore(bkt, DefaultCheckpointPathPrefix, testTopic, 0)
	dir := store.snapshotDir(1, "attempt")
	first, err := store.putPart(ctx, dir+"000000", []byte("first part "))
	require.NoError(t, err)
	second, err := store.putPart(ctx, dir+"000001", []byte("second part"))
	require.NoError(t, err)
	ref := snapshotRef{Parts: []snapshotPart{first, second}}

	got, err := io.ReadAll(store.openSnapshot(ctx, ref))
	require.NoError(t, err)
	require.Equal(t, "first part second part", string(got))

	for _, tc := range []struct {
		name  string
		parts []snapshotPart
		err   string
	}{
		{name: "a missing part", parts: []snapshotPart{first, {Key: dir + "000002", Size: 1}}, err: "failed to read snapshot part"},
		{name: "a part of another size", parts: []snapshotPart{{Key: first.Key, Size: first.Size + 1, SHA256: first.SHA256}}, err: "has 11 bytes, but its checkpoint says 12"},
		{name: "a part of another checksum", parts: []snapshotPart{{Key: first.Key, Size: first.Size, SHA256: second.SHA256}}, err: "does not match the checksum of its checkpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := io.ReadAll(store.openSnapshot(ctx, snapshotRef{Parts: tc.parts}))
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestCheckpointStore_DeletesOnlyTheSnapshotsThatNoLaterCheckpointUses(t *testing.T) {
	ctx := context.Background()
	bkt := objstore.NewInMemBucket()
	store := newCheckpointStore(bkt, DefaultCheckpointPathPrefix, testTopic, 0)
	put := func(seq uint64, attempt string) snapshotRef {
		t.Helper()
		p, err := store.putPart(ctx, store.snapshotDir(seq, attempt)+"000000", []byte(attempt))
		require.NoError(t, err)
		return snapshotRef{Parts: []snapshotPart{p}}
	}
	put(1, "old")
	put(2, "failed-attempt")
	keep := put(2, "committed")
	put(3, "next-owner")

	deleted, err := store.deleteSnapshots(ctx, 2, keep)
	require.NoError(t, err)
	require.Equal(t, 2, deleted)

	var left []string
	require.NoError(t, bkt.Iter(ctx, store.snapshotsDir(), func(name string) error {
		left = append(left, strings.TrimPrefix(name, store.snapshotsDir()))
		return nil
	}, objstore.WithRecursiveIter()))
	require.ElementsMatch(t, []string{
		"00000000000000000002-committed/000000",
		// A writer that took over writes higher sequence numbers, so its
		// snapshots in progress stay.
		"00000000000000000003-next-owner/000000",
	}, left)
}

func TestCheckpointStore_CreateSendsABodyOfKnownSize(t *testing.T) {
	ctx := context.Background()
	bkt := &sizeRecordingBucket{InMemBucket: objstore.NewInMemBucket()}
	store := newCheckpointStore(bkt, DefaultCheckpointPathPrefix, testTopic, 0)
	require.NoError(t, store.create(ctx, &checkpoint{Version: checkpointVersion, Seq: 1}))
	// S3 sends the condition only with a single PUT, which needs the size.
	require.True(t, bkt.sized)
}

type sizeRecordingBucket struct {
	*objstore.InMemBucket
	sized bool
}

func (b *sizeRecordingBucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	_, b.sized = r.(*bytes.Reader)
	return b.InMemBucket.Upload(ctx, name, r, opts...)
}
