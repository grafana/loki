package index

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"sort"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"

	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index/streamenc"
)

// seriesOffset returns the absolute file offset of the series record for the
// given series ref.
// Series records are padded to a 16-byte alignment and a ref is the record's
// file offset divided by 16, which is what lets a 4-byte ref address a much
// larger file.
// See Creator.AddSeries.
func seriesOffset(id storage.SeriesRef) int {
	return int(id) * 16
}

// seriesScan reads series records for a single pass over a postings list.
// It is how StreamReader reads the postings list.
// A seriesScan is not safe for concurrent use.
type seriesScan struct {
	reader       *StreamReader
	factory      streamenc.DecbufFactory
	decbuf       streamenc.Decbuf
	lookupSymbol func(uint32) (string, error)
	pinned       bool
	// scratch backs the content slice handed to the decoder.
	// The decoder never retains it, so it is reused across records rather
	// than allocated per readSeriesRecord.
	// It grows to the largest record the scan has seen.
	scratch []byte
	// reopen records that decbuf hit an error.
	// A Decbuf's error is sticky and would silently no-op every later read,
	// so the scan replaces it before the next readSeriesRecord rather than
	// failing the rest of the iteration.
	reopen bool
}

// NewSeriesScan implements Reader.
func (s *StreamReader) NewSeriesScan() SeriesScan {
	return &seriesScan{
		reader:       s,
		factory:      s.factory,
		decbuf:       s.factory.NewRawDecbuf(context.Background()),
		lookupSymbol: s.decoder.LookupSymbol,
	}
}

// NewOrderedChunkScan opens a chunk scan that keeps the underlying file open
// through cache eviction. A resync after compaction can remove the cached file
// while a cursor is still reading it. Series data and label symbol reads share
// the scan's file handle.
// The caller must open the scan while the reader's file is still present and
// close the scan when it is done.
func (s *StreamReader) NewOrderedChunkScan() (*OrderedChunkScan, error) {
	factory, err := s.factory.Pin()
	if err != nil {
		return nil, err
	}
	scan := &seriesScan{
		reader:  s,
		factory: factory,
		decbuf:  factory.NewRawDecbuf(context.Background()),
		lookupSymbol: func(n uint32) (string, error) {
			return s.symbols.lookupWithFactory(n, factory)
		},
		pinned: true,
	}
	if err := scan.decbuf.Err(); err != nil {
		return nil, errors.Join(err, scan.Close())
	}
	return &OrderedChunkScan{
		readRecord: func(id storage.SeriesRef) ([]byte, error) {
			return scan.readSeriesRecord(seriesOffset(id))
		},
		close: scan.Close, version: s.version, decoder: s.decoder, lookupSymbol: scan.lookupSymbol,
	}, nil
}

func (sc *seriesScan) Close() error {
	err := sc.decbuf.Close()
	if sc.pinned {
		return errors.Join(err, sc.factory.Close())
	}
	return err
}

// seek positions the scan's reader at the given absolute file offset.
func (sc *seriesScan) seek(offset int) {
	sc.decbuf.ResetAt(offset)
}

// readSeriesRecord reads the series record at the given absolute file offset
// and returns its content bytes, having validated the record's CRC32.
//
// On disk a series record is a uvarint content length, the content, then
// a CRC32 over the content alone.
// The uvarint length prefix is why this can't go through the streamenc
// factory: NewDecbufAtChecked assumes a 4-byte big-endian length, so we open
// a raw Decbuf over the whole file and decode the record ourselves.
// The returned bytes are only valid until the next call on this scan.
func (sc *seriesScan) readSeriesRecord(offset int) ([]byte, error) {
	if sc.reopen {
		_ = sc.decbuf.Close()
		sc.decbuf = sc.factory.NewRawDecbuf(context.Background())
		sc.reopen = false
	}
	if err := sc.decbuf.Err(); err != nil {
		sc.reopen = true
		return nil, fmt.Errorf("open series decbuf: %w", err)
	}

	if sc.seek(offset); sc.decbuf.Err() != nil {
		sc.reopen = true
		return nil, fmt.Errorf("go to start of series record: %w", sc.decbuf.Err())
	}

	contentLen := sc.decbuf.Uvarint64()
	if err := sc.decbuf.Err(); err != nil {
		sc.reopen = true
		return nil, fmt.Errorf("read series record length: %w", err)
	}
	// Bound the claimed length against what is left in the file before
	// allocating, so a corrupt length prefix can't ask for an arbitrarily
	// large buffer.
	remaining := sc.decbuf.Len()
	if remaining < crc32.Size || contentLen > uint64(remaining-crc32.Size) {
		return nil, fmt.Errorf(
			"series record at %d claims %d content bytes but only %d remain: %w",
			offset, contentLen, remaining, streamenc.ErrInvalidSize,
		)
	}

	if uint64(cap(sc.scratch)) < contentLen {
		sc.scratch = make([]byte, contentLen)
	}
	content := sc.scratch[:contentLen]

	sc.decbuf.ReadInto(content)
	expectedCRC := sc.decbuf.Be32()
	if err := sc.decbuf.Err(); err != nil {
		sc.reopen = true
		return nil, fmt.Errorf("read series record: %w", err)
	}
	if crc32.Checksum(content, castagnoliTable) != expectedCRC {
		return nil, fmt.Errorf("series record at %d: %w", offset, streamenc.ErrInvalidChecksum)
	}
	return content, nil
}

func (sc *seriesScan) LabelValueFor(id storage.SeriesRef, label string) (string, error) {
	content, err := sc.readSeriesRecord(seriesOffset(id))
	if err != nil {
		return "", fmt.Errorf("label values for: %w", err)
	}

	value, err := sc.reader.decoder.LabelValueFor(content, label)
	if err != nil {
		return "", storage.ErrNotFound
	}
	if value == "" {
		return "", storage.ErrNotFound
	}
	return value, nil
}

func (sc *seriesScan) LabelNamesFor(ids ...storage.SeriesRef) ([]string, error) {
	// Gather the name offsets in the symbol table first, so each distinct name
	// is only resolved once no matter how many series carry it.
	offsetsMap := make(map[uint32]struct{})
	for _, id := range ids {
		content, err := sc.readSeriesRecord(seriesOffset(id))
		if err != nil {
			return nil, fmt.Errorf("get buffer for series: %w", err)
		}

		offsets, err := sc.reader.decoder.LabelNamesOffsetsFor(content)
		if err != nil {
			return nil, fmt.Errorf("get label name offsets: %w", err)
		}
		for _, offset := range offsets {
			offsetsMap[offset] = struct{}{}
		}
	}

	names := make([]string, 0, len(offsetsMap))
	for offset := range offsetsMap {
		name, err := sc.reader.symbols.Lookup(offset)
		if err != nil {
			return nil, fmt.Errorf("lookup symbol in LabelNamesFor: %w", err)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func (sc *seriesScan) Series(id storage.SeriesRef, from int64, through int64, lbls *labels.Labels, chks *[]ChunkMeta) (uint64, error) {
	content, err := sc.readSeriesRecord(seriesOffset(id))
	if err != nil {
		return 0, err
	}

	fingerprint, err := sc.reader.decoder.seriesWithSymbolLookup(sc.reader.version, content, id, from, through, lbls, chks, sc.lookupSymbol)
	if err != nil {
		return 0, fmt.Errorf("decode series: %w", err)
	}
	return fingerprint, nil
}

func (sc *seriesScan) ChunkStats(id storage.SeriesRef, from, through int64, lbls *labels.Labels, by map[string]struct{}) (uint64, ChunkStats, error) {
	content, err := sc.readSeriesRecord(seriesOffset(id))
	if err != nil {
		return 0, ChunkStats{}, err
	}

	return sc.reader.decoder.ChunkStats(sc.reader.version, content, id, from, through, lbls, by)
}
