package chunkbuilder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/storage/bucket"
)

// checkpointVersion is the version of the checkpoint format: the checkpoint
// object and its snapshot. Readers fail on a version they do not know. Fields
// can be added without a new version, since readers ignore unknown fields.
const checkpointVersion = 1

// snapshotCodec is the compression of snapshots.
const snapshotCodec = "snappy"

// snapshotPartSize is the size of the parts of a snapshot. Each part is
// uploaded with a known size, and a restore holds one part at a time. Tests
// lower it.
var snapshotPartSize = 64 << 20

var (
	// errCheckpointExists means a checkpoint with the same sequence number
	// already exists, so a conditional write wrote nothing.
	errCheckpointExists = errors.New("the checkpoint already exists")
	// errConditionIgnored means the object store wrote an object that a
	// conditional write should have found, so it cannot fence two
	// chunk-builders of one partition.
	errConditionIgnored = errors.New("the checkpoint store ignores conditional writes")
	// errCheckpointNotFound means no checkpoint has the sequence number.
	errCheckpointNotFound = errors.New("the checkpoint does not exist")
)

// A checkpoint is the commit point of a chunk-builder: every record before
// NextOffset is in the chunks that its snapshot holds, or in the chunks that
// the staged files of this and every earlier checkpoint index. Checkpoints are
// immutable. Each is created with a conditional write, so exactly one writer
// creates each sequence number, and the checkpoints of a partition form one
// lineage.
type checkpoint struct {
	Version   int    `json:"version"`
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
	// Seq is the sequence number. The first checkpoint of a partition is 1,
	// and each next one is one more.
	Seq uint64 `json:"seq"`
	// Run identifies the process that wrote the checkpoint, and Attempt the
	// attempt, so a writer can tell its own checkpoint from another's.
	Run     string `json:"run"`
	Attempt string `json:"attempt"`
	// NextOffset is the first offset that the checkpoint does not hold.
	NextOffset int64       `json:"next_offset"`
	Snapshot   snapshotRef `json:"snapshot"`
	// Staged lists the TSDB files staged since the previous checkpoint. Only
	// the files that a checkpoint lists may be published.
	Staged  []stagedFile `json:"staged"`
	Created time.Time    `json:"created"`
}

// A snapshotRef locates the snapshot of a checkpoint: the open and unflushed
// chunks, the streams and the labels by fingerprint, in parts.
type snapshotRef struct {
	Codec   string         `json:"codec"`
	Parts   []snapshotPart `json:"parts"`
	Series  int64          `json:"series"`
	Streams int64          `json:"streams"`
	Chunks  int64          `json:"chunks"`
}

// A snapshotPart is a part of a snapshot. A restore checks its size and
// checksum.
type snapshotPart struct {
	Key    string `json:"key"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// A stagedFile is a TSDB file in the staging prefix of the object store of
// its table's schema period.
type stagedFile struct {
	Key   string `json:"key"`
	Table string `json:"table"`
}

// A checkpointStore keeps the checkpoints and snapshots of one partition in an
// object store that supports conditional writes, under
// <prefix><topic>/<partition>/:
//
//	checkpoints/<seq>.json         the checkpoints, with 20-digit sequence numbers
//	snapshots/<seq>-<attempt>/<n>  the parts of each snapshot
//	probe                          checks that the store honors conditional writes
type checkpointStore struct {
	bucket objstore.Bucket
	dir    string
}

func newCheckpointStore(bkt objstore.Bucket, prefix, topic string, partition int32) *checkpointStore {
	return &checkpointStore{
		bucket: bkt,
		dir:    fmt.Sprintf("%s%s/%d/", prefix, topic, partition),
	}
}

// checkConditionalWrites returns an error unless the bucket supports writes that
// create an object only if it does not exist.
func checkConditionalWrites(bkt objstore.Bucket) error {
	for _, o := range bkt.SupportedObjectUploadOptions() {
		if o == objstore.IfNotExists {
			return nil
		}
	}
	return fmt.Errorf("the checkpoint store %s does not support conditional writes, which fence two chunk-builders of one partition; use GCS, S3, Azure or the filesystem", bkt.Name())
}

func (s *checkpointStore) checkpointsDir() string { return s.dir + "checkpoints/" }

func (s *checkpointStore) snapshotsDir() string { return s.dir + "snapshots/" }

func (s *checkpointStore) checkpointKey(seq uint64) string {
	return fmt.Sprintf("%s%020d.json", s.checkpointsDir(), seq)
}

// snapshotDir returns the directory of the parts of the snapshot of attempt
// at seq. Every attempt has its own, so no write overwrites a part.
func (s *checkpointStore) snapshotDir(seq uint64, attempt string) string {
	return fmt.Sprintf("%s%020d-%s/", s.snapshotsDir(), seq, attempt)
}

// isConflict reports whether err is a conditional write that found the
// object. Object stores report it in their own ways.
func (s *checkpointStore) isConflict(err error) bool {
	return s.bucket.IsConditionNotMetErr(err) || bucket.IsConditionalWriteConflict(err)
}

// createIfAbsent writes data at key unless an object exists there. It returns
// an error that wraps errCheckpointExists if one does. The body is a
// bytes.Reader of known size, since S3 sends the condition only with a
// single PUT.
func (s *checkpointStore) createIfAbsent(ctx context.Context, key string, data []byte) error {
	err := s.bucket.Upload(ctx, key, bytes.NewReader(data), objstore.WithIfNotExists())
	if err != nil && s.isConflict(err) {
		return fmt.Errorf("%w: %s: %w", errCheckpointExists, key, err)
	}
	return err
}

// probe checks that the store honors conditional writes, since some stores
// that support them in name silently overwrite. The probe object must exist
// after its first write, so a write that creates it must fail the second time.
func (s *checkpointStore) probe(ctx context.Context) error {
	key := s.dir + "probe"
	data := []byte("This object checks that the store honors conditional writes.\n")
	err := s.createIfAbsent(ctx, key, data)
	if err == nil {
		err = s.createIfAbsent(ctx, key, data)
		if err == nil {
			return fmt.Errorf("%w: a second conditional write of %s succeeded", errConditionIgnored, key)
		}
	}
	if errors.Is(err, errCheckpointExists) {
		return nil
	}
	return fmt.Errorf("failed to probe the checkpoint store: %w", err)
}

// create writes cp unless a checkpoint with its sequence number exists. It
// returns an error that wraps errCheckpointExists if one does.
func (s *checkpointStore) create(ctx context.Context, cp *checkpoint) error {
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode checkpoint %d: %w", cp.Seq, err)
	}
	return s.createIfAbsent(ctx, s.checkpointKey(cp.Seq), data)
}

// exists reports whether the checkpoint with seq exists.
func (s *checkpointStore) exists(ctx context.Context, seq uint64) (bool, error) {
	key := s.checkpointKey(seq)
	ok, err := s.bucket.Exists(ctx, key)
	if err != nil {
		return false, fmt.Errorf("failed to check whether checkpoint %s exists: %w", key, err)
	}
	return ok, nil
}

// read returns the checkpoint with seq. It returns an error that wraps
// errCheckpointNotFound if there is none.
func (s *checkpointStore) read(ctx context.Context, seq uint64) (*checkpoint, error) {
	key := s.checkpointKey(seq)
	r, err := s.bucket.Get(ctx, key)
	if err != nil {
		if s.bucket.IsObjNotFoundErr(err) {
			return nil, fmt.Errorf("%w: %s", errCheckpointNotFound, key)
		}
		return nil, fmt.Errorf("failed to read checkpoint %s: %w", key, err)
	}
	defer r.Close()
	var cp checkpoint
	if err := json.NewDecoder(r).Decode(&cp); err != nil {
		return nil, fmt.Errorf("failed to decode checkpoint %s: %w", key, err)
	}
	if cp.Version != checkpointVersion {
		return nil, fmt.Errorf("checkpoint %s has version %d, but this chunk-builder reads version %d", key, cp.Version, checkpointVersion)
	}
	if cp.Seq != seq {
		return nil, fmt.Errorf("checkpoint %s holds sequence number %d", key, cp.Seq)
	}
	return &cp, nil
}

// latest returns the checkpoint with the highest sequence number, or nil if
// there is none.
func (s *checkpointStore) latest(ctx context.Context) (*checkpoint, error) {
	var (
		highest uint64
		found   bool
	)
	err := s.bucket.Iter(ctx, s.checkpointsDir(), func(name string) error {
		seq, ok := parseCheckpointKey(path.Base(name))
		if ok && (!found || seq > highest) {
			highest, found = seq, true
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list the checkpoints: %w", err)
	}
	if !found {
		return nil, nil
	}
	return s.read(ctx, highest)
}

// parseCheckpointKey returns the sequence number of a checkpoint's file name.
func parseCheckpointKey(name string) (uint64, bool) {
	num, ok := strings.CutSuffix(name, ".json")
	if !ok || len(num) != 20 {
		return 0, false
	}
	seq, err := strconv.ParseUint(num, 10, 64)
	return seq, err == nil
}

// putPart uploads a part of a snapshot. Its key is new, so it needs no
// condition.
func (s *checkpointStore) putPart(ctx context.Context, key string, data []byte) (snapshotPart, error) {
	sum := sha256.Sum256(data)
	if err := s.bucket.Upload(ctx, key, bytes.NewReader(data)); err != nil {
		return snapshotPart{}, fmt.Errorf("failed to upload snapshot part %s: %w", key, err)
	}
	return snapshotPart{Key: key, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}, nil
}

// openSnapshot returns a reader of the parts of ref, in order. It checks the
// size and checksum of each part before it returns its bytes.
func (s *checkpointStore) openSnapshot(ctx context.Context, ref snapshotRef) io.Reader {
	return &partsReader{ctx: ctx, store: s, parts: ref.Parts}
}

type partsReader struct {
	ctx   context.Context
	store *checkpointStore
	parts []snapshotPart
	cur   *bytes.Reader
}

func (r *partsReader) Read(p []byte) (int, error) {
	for r.cur == nil || r.cur.Len() == 0 {
		if len(r.parts) == 0 {
			return 0, io.EOF
		}
		data, err := r.store.getPart(r.ctx, r.parts[0])
		if err != nil {
			return 0, err
		}
		r.parts, r.cur = r.parts[1:], bytes.NewReader(data)
	}
	return r.cur.Read(p)
}

func (s *checkpointStore) getPart(ctx context.Context, part snapshotPart) ([]byte, error) {
	rc, err := s.bucket.Get(ctx, part.Key)
	if err != nil {
		return nil, fmt.Errorf("failed to read snapshot part %s: %w", part.Key, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, part.Size+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read snapshot part %s: %w", part.Key, err)
	}
	if int64(len(data)) != part.Size {
		return nil, fmt.Errorf("snapshot part %s has %d bytes, but its checkpoint says %d", part.Key, len(data), part.Size)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != part.SHA256 {
		return nil, fmt.Errorf("snapshot part %s does not match the checksum of its checkpoint", part.Key)
	}
	return data, nil
}

// deleteSnapshots deletes the parts of every snapshot whose sequence number is
// at most seq, except those of keep. A writer calls it once its checkpoint at
// seq exists: no later checkpoint can then use an older snapshot, and the
// snapshots of a writer that took over have higher sequence numbers.
func (s *checkpointStore) deleteSnapshots(ctx context.Context, seq uint64, keep snapshotRef) (int, error) {
	kept := make(map[string]struct{}, len(keep.Parts))
	for _, p := range keep.Parts {
		kept[p.Key] = struct{}{}
	}
	var stale []string
	err := s.bucket.Iter(ctx, s.snapshotsDir(), func(name string) error {
		rel := strings.TrimPrefix(name, s.snapshotsDir())
		num, _, ok := strings.Cut(rel, "-")
		if !ok {
			return nil
		}
		n, err := strconv.ParseUint(num, 10, 64)
		if err != nil || n > seq {
			return nil
		}
		if _, ok := kept[name]; !ok {
			stale = append(stale, name)
		}
		return nil
	}, objstore.WithRecursiveIter())
	if err != nil {
		return 0, fmt.Errorf("failed to list the snapshots: %w", err)
	}
	for i, name := range stale {
		if err := s.bucket.Delete(ctx, name); err != nil && !s.bucket.IsObjNotFoundErr(err) {
			return i, fmt.Errorf("failed to delete snapshot part %s: %w", name, err)
		}
	}
	return len(stale), nil
}
