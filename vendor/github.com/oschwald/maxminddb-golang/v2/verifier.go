package maxminddb

import (
	"bytes"
	"errors"
	"runtime"
	"unicode/utf8"

	"github.com/oschwald/maxminddb-golang/v2/internal/decoder"
	"github.com/oschwald/maxminddb-golang/v2/internal/mmdberrors"
)

type verifier struct {
	reader *Reader
}

type searchTreeWalker struct {
	reader     *Reader
	offsets    map[uint]struct{}
	nodeStates []uint8
	// nodeVisits has the number of nodes that a walk of all paths below each
	// verified node visits, with the node itself. It counts a shared node once
	// for each path. float32 is exact up to 2^24 and cannot overflow to a small
	// number.
	nodeVisits []float32
	stateCount uint
}

const (
	searchTreeNodeUnvisited = 0
	searchTreeNodeVisiting  = 255
)

// verifyNode returns the height of the subtree at the node and the number of
// visits that a walk of all its paths needs.
func (w *searchTreeWalker) verifyNode(node, bitDepth uint) (uint8, float32, error) {
	if bitDepth >= 128 {
		return 0, 0, mmdberrors.NewInvalidDatabaseError(
			"invalid search tree: internal node at bit depth %d",
			bitDepth,
		)
	}
	switch w.nodeStates[node] {
	case searchTreeNodeVisiting:
		return 0, 0, mmdberrors.NewInvalidDatabaseError(
			"invalid search tree: cycle at node %d",
			node,
		)
	case searchTreeNodeUnvisited:
		// Visit the node below.
	default:
		return w.nodeStates[node], w.nodeVisits[node], nil
	}
	w.nodeStates[node] = searchTreeNodeVisiting
	w.stateCount++

	base := node * w.reader.nodeOffsetMult
	left, right, err := readNodePairBySize(
		w.reader.buffer,
		base,
		w.reader.Metadata.RecordSize,
	)
	if err != nil {
		return 0, 0, err
	}

	leftHeight, leftVisits, err := w.verifyPointer(left, bitDepth+1)
	if err != nil {
		return 0, 0, err
	}
	rightHeight, rightVisits, err := w.verifyPointer(right, bitDepth+1)
	if err != nil {
		return 0, 0, err
	}
	maximumChildHeight := max(leftHeight, rightHeight)
	if maximumChildHeight == 128 {
		return 0, 0, mmdberrors.NewInvalidDatabaseError(
			"invalid search tree: path exceeds 128 bits",
		)
	}
	height := maximumChildHeight + 1
	visits := 1 + leftVisits + rightVisits
	w.nodeStates[node] = height
	w.nodeVisits[node] = visits
	return height, visits, nil
}

func (w *searchTreeWalker) verifyPointer(pointer, bitDepth uint) (uint8, float32, error) {
	if pointer == w.reader.Metadata.NodeCount {
		return 0, 0, nil
	}
	if pointer < w.reader.Metadata.NodeCount {
		return w.verifyNode(pointer, bitDepth)
	}
	offset, err := w.reader.resolveDataPointer(pointer)
	if err != nil {
		return 0, 0, err
	}
	w.offsets[uint(offset)] = struct{}{}
	return 0, 0, nil
}

// Verify checks the metadata, the search tree, the data section separator
// and the data section of the database. Run it once on a database from a
// source that you do not trust, before the first lookup. It reads the whole
// database, so it can be slow on a large file.
//
// Verify is stricter than the MaxMind DB specification, so it rejects some
// databases that lookups can read:
//   - The metadata must have every key that the specification requires, with
//     the type that the specification requires. The format version must be
//     2.0 and the description must not be empty.
//   - Each pointer in the metadata and in the data section must point to the
//     start of a value. The rest of the metadata section after the metadata
//     map must be a sequence of valid values.
//   - The search tree must point to the start of every top-level value of
//     the data section. The specification allows a top-level value that only
//     a data pointer reaches.
//   - Paths in the search tree can share nodes, as the aliases of the IPv4
//     subtree do. A walk of all paths must not visit more than 128 nodes for
//     each node in the tree, or 1,048,576 nodes if that is more. Nodes that
//     no path reaches also raise this limit. The count is rounded, so a tree
//     with 131,072 nodes or more can also fail if it is less than 0.01% below
//     the limit. A valid database that shares nodes to an extreme degree can
//     exceed the limit.
//
// The limit on node visits also limits how many networks [Reader.Networks]
// and [Reader.NetworksWithin] yield. It does not limit the time to decode the
// records of these networks. If you decode the records of a database that you
// do not trust, also limit the number of results or the time.
//
// Each data record and the metadata section get their own set of the limits
// that [Result.Decode] describes. A successful result applies only while the
// file or byte slice of the Reader stays unchanged. Verify is safe to call
// concurrently with lookups.
func (r *Reader) Verify() error {
	if r.buffer == nil {
		return errors.New("cannot call Verify on a closed database")
	}
	v := verifier{r}
	if err := v.verifyMetadata(); err != nil {
		return err
	}

	err := v.verifyDatabase()
	runtime.KeepAlive(v.reader)
	return err
}

func (v *verifier) verifyMetadata() error {
	if len(v.reader.buffer) != 0 {
		markerOffset := bytes.LastIndex(v.reader.buffer, metadataStartMarker)
		if markerOffset < 0 {
			return mmdberrors.NewInvalidDatabaseError("metadata marker not found")
		}
		metadataOffset := markerOffset + len(metadataStartMarker)
		if err := decoder.VerifyMetadata(v.reader.buffer[metadataOffset:]); err != nil {
			return err
		}
		if err := decoder.VerifyMetadataKeys(v.reader.buffer[metadataOffset:]); err != nil {
			return err
		}
	}

	metadata := v.reader.Metadata

	if metadata.BinaryFormatMajorVersion != 2 {
		return testError(
			"binary_format_major_version",
			2,
			metadata.BinaryFormatMajorVersion,
		)
	}

	if metadata.BinaryFormatMinorVersion != 0 {
		return testError(
			"binary_format_minor_version",
			0,
			metadata.BinaryFormatMinorVersion,
		)
	}

	if metadata.DatabaseType == "" {
		return testError(
			"database_type",
			"non-empty string",
			metadata.DatabaseType,
		)
	}
	if !utf8.ValidString(metadata.DatabaseType) {
		return mmdberrors.NewInvalidDatabaseError("database_type contains invalid UTF-8")
	}
	for language, description := range metadata.Description {
		if !utf8.ValidString(language) || !utf8.ValidString(description) {
			return mmdberrors.NewInvalidDatabaseError("description contains invalid UTF-8")
		}
	}
	for _, language := range metadata.Languages {
		if !utf8.ValidString(language) {
			return mmdberrors.NewInvalidDatabaseError("languages contains invalid UTF-8")
		}
	}

	if len(metadata.Description) == 0 {
		return testError(
			"description",
			"non-empty map",
			metadata.Description,
		)
	}

	if metadata.IPVersion != 4 && metadata.IPVersion != 6 {
		return testError(
			"ip_version",
			"4 or 6",
			metadata.IPVersion,
		)
	}

	if metadata.RecordSize != 24 &&
		metadata.RecordSize != 28 &&
		metadata.RecordSize != 32 {
		return testError(
			"record_size",
			"24, 28, or 32",
			metadata.RecordSize,
		)
	}

	if metadata.NodeCount == 0 {
		return testError(
			"node_count",
			"positive integer",
			metadata.NodeCount,
		)
	}
	return nil
}

func (v *verifier) verifyDatabase() error {
	offsets, err := v.verifySearchTree()
	if err != nil {
		return err
	}

	if err := v.verifyDataSectionSeparator(); err != nil {
		return err
	}

	return v.reader.decoder.VerifyDataSection(offsets)
}

func (v *verifier) verifySearchTree() (map[uint]struct{}, error) {
	offsets, _, err := v.verifySearchTreeWithStateCount()
	return offsets, err
}

func (v *verifier) verifySearchTreeWithStateCount() (map[uint]struct{}, uint, error) {
	offsets := make(map[uint]struct{})
	reader := v.reader
	nodeCount := reader.Metadata.NodeCount
	if reader.Metadata.RecordSize != 24 &&
		reader.Metadata.RecordSize != 28 &&
		reader.Metadata.RecordSize != 32 {
		return nil, 0, mmdberrors.NewInvalidDatabaseError("unsupported record size")
	}
	if reader.nodeOffsetMult == 0 || nodeCount > uint(len(reader.buffer))/reader.nodeOffsetMult {
		return nil, 0, mmdberrors.NewInvalidDatabaseError(
			"bounds check failed during search tree verification",
		)
	}
	bitDepth := uint8(0)
	if reader.Metadata.IPVersion == 4 {
		bitDepth = 96
	}
	walker := searchTreeWalker{
		reader:     reader,
		offsets:    offsets,
		nodeStates: make([]uint8, int(nodeCount)),
		nodeVisits: make([]float32, int(nodeCount)),
	}
	height, visits, err := walker.verifyNode(0, uint(bitDepth))
	if err != nil {
		return nil, walker.stateCount, err
	}
	if uint(bitDepth)+uint(height) > 128 {
		return nil, walker.stateCount, mmdberrors.NewInvalidDatabaseError(
			"invalid search tree: path exceeds 128 bits",
		)
	}

	visitLimit := reader.searchTreeVisitLimit()
	maxVisits := float64(visitLimit)
	if visitLimit >= 1<<24 {
		// Each of the at most 256 additions on a path can round down by 2^-24 of
		// the sum. Without this margin, a tree could pass and still exceed the
		// limit of the iterator.
		maxVisits *= 1 - 1.0/(1<<16)
	}
	if float64(visits) > maxVisits {
		return nil, walker.stateCount, mmdberrors.NewInvalidDatabaseError(
			"invalid search tree: a full walk can need more than %d node visits",
			visitLimit,
		)
	}

	return offsets, walker.stateCount, nil
}

func (v *verifier) verifyDataSectionSeparator() error {
	separatorStart := searchTreeSizeBytes(
		v.reader.Metadata.NodeCount,
		v.reader.Metadata.RecordSize,
	)
	separatorEnd := separatorStart + dataSectionSeparatorSize
	if separatorEnd < separatorStart || separatorEnd > uint(len(v.reader.buffer)) {
		return mmdberrors.NewInvalidDatabaseError(
			"unexpected end of database while reading data section separator",
		)
	}

	separator := v.reader.buffer[separatorStart:separatorEnd]

	var zeroSeparator [16]byte
	if [16]byte(separator) != zeroSeparator {
		return mmdberrors.NewInvalidDatabaseError(
			"unexpected byte in data separator: %v",
			separator,
		)
	}
	return nil
}

func testError(
	field string,
	expected any,
	actual any,
) error {
	return mmdberrors.NewInvalidDatabaseError(
		"%v - Expected: %v Actual: %v",
		field,
		expected,
		actual,
	)
}
