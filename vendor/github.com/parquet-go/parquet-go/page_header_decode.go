package parquet

import (
	"bufio"
	"bytes"

	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/thriftcompact"
)

// decodePageHeader decodes a Thrift Compact Protocol PageHeader directly into h
// without reflection or heap allocations. Page-level Statistics are skipped
// without allocating because FilePages never reads them.
func decodePageHeader(r *bufio.Reader, h *format.PageHeader) error {
	return decodePageHeaderFrom(thriftcompact.StreamReader{R: r}, h)
}

// encryptedPageHeaderBuffer is large enough for a typical decrypted page
// header. A longer header is refilled from the bytes.Reader.
const encryptedPageHeaderBuffer = 256

// decodeEncryptedPageHeader decodes a page header that has already been
// decrypted. Plaintext pages already sit on a bufio.Reader, so this wraps the
// plaintext bytes in one and calls decodePageHeader. The stream decoder is
// shared; there is no second copy for []byte.
func decodeEncryptedPageHeader(hdrPlain []byte, header *format.PageHeader) error {
	return decodePageHeader(bufio.NewReaderSize(bytes.NewReader(hdrPlain), encryptedPageHeaderBuffer), header)
}

func decodePageHeaderFrom(c thriftcompact.StreamReader, h *format.PageHeader) error {
	*h = format.PageHeader{}
	var (
		lastFieldID int16
		seen        uint8
		numFields   int
	)
	for {
		id, typ, err := c.ReadField(lastFieldID, numFields == 0)
		if err != nil {
			return err
		}
		if typ == thrift.STOP {
			break
		}
		lastFieldID = id
		numFields++

		if typ == thrift.I32 {
			v, err := c.ReadInt32()
			if err != nil {
				return err
			}
			switch id {
			case 1:
				h.Type = format.PageType(v)
				seen |= 1 << 1
			case 2:
				h.UncompressedPageSize = v
				seen |= 1 << 2
			case 3:
				h.CompressedPageSize = v
				seen |= 1 << 3
			case 4:
				h.CRC = v
			}
			continue
		}

		if typ == thrift.STRUCT {
			switch id {
			case 5:
				if err := decodeDataPageHeader(c, &h.DataPageHeader.V); err != nil {
					return err
				}
				h.DataPageHeader.Valid = true
				continue
			case 6:
				if err := c.SkipStruct(1); err != nil {
					return err
				}
				h.IndexPageHeader.Valid = true
				continue
			case 7:
				if err := decodeDictionaryPageHeader(c, &h.DictionaryPageHeader.V); err != nil {
					return err
				}
				h.DictionaryPageHeader.Valid = true
				continue
			case 8:
				if err := decodeDataPageHeaderV2(c, &h.DataPageHeaderV2.V); err != nil {
					return err
				}
				h.DataPageHeaderV2.Valid = true
				continue
			}
		}

		if err := c.Skip(typ, 1); err != nil {
			return err
		}
	}

	const requiredMask = (1 << 1) | (1 << 2) | (1 << 3)
	if seen&requiredMask != requiredMask {
		return missingRequiredI32Field(seen, requiredMask)
	}
	return nil
}

func decodeDataPageHeader(c thriftcompact.StreamReader, h *format.DataPageHeader) error {
	var (
		lastFieldID int16
		seen        uint8
	)
	for {
		id, typ, err := c.ReadField(lastFieldID, false)
		if err != nil {
			return err
		}
		if typ == thrift.STOP {
			break
		}
		lastFieldID = id

		if typ == thrift.I32 {
			v, err := c.ReadInt32()
			if err != nil {
				return err
			}
			switch id {
			case 1:
				h.NumValues = v
				seen |= 1 << 1
			case 2:
				h.Encoding = format.Encoding(v)
				seen |= 1 << 2
			case 3:
				h.DefinitionLevelEncoding = format.Encoding(v)
				seen |= 1 << 3
			case 4:
				h.RepetitionLevelEncoding = format.Encoding(v)
				seen |= 1 << 4
			}
			continue
		}

		// Field 5 (Statistics) and any unknown or type-mismatched fields are skipped.
		if err := c.Skip(typ, 2); err != nil {
			return err
		}
	}

	const requiredMask = (1 << 1) | (1 << 2) | (1 << 3) | (1 << 4)
	if seen&requiredMask != requiredMask {
		return missingRequiredI32Field(seen, requiredMask)
	}
	return nil
}

func decodeDictionaryPageHeader(c thriftcompact.StreamReader, h *format.DictionaryPageHeader) error {
	var (
		lastFieldID int16
		seen        uint8
	)
	for {
		id, typ, err := c.ReadField(lastFieldID, false)
		if err != nil {
			return err
		}
		if typ == thrift.STOP {
			break
		}
		lastFieldID = id

		if typ == thrift.I32 {
			v, err := c.ReadInt32()
			if err != nil {
				return err
			}
			switch id {
			case 1:
				h.NumValues = v
				seen |= 1 << 1
			case 2:
				h.Encoding = format.Encoding(v)
				seen |= 1 << 2
			}
			continue
		}

		if id == 3 && thriftcompact.IsBool(typ) {
			h.IsSorted = typ == thrift.TRUE
			continue
		}

		if err := c.Skip(typ, 2); err != nil {
			return err
		}
	}

	const requiredMask = (1 << 1) | (1 << 2)
	if seen&requiredMask != requiredMask {
		return missingRequiredI32Field(seen, requiredMask)
	}
	return nil
}

func decodeDataPageHeaderV2(c thriftcompact.StreamReader, h *format.DataPageHeaderV2) error {
	var (
		lastFieldID int16
		seen        uint8
	)
	for {
		id, typ, err := c.ReadField(lastFieldID, false)
		if err != nil {
			return err
		}
		if typ == thrift.STOP {
			break
		}
		lastFieldID = id

		if typ == thrift.I32 {
			v, err := c.ReadInt32()
			if err != nil {
				return err
			}
			switch id {
			case 1:
				h.NumValues = v
				seen |= 1 << 1
			case 2:
				h.NumNulls = v
				seen |= 1 << 2
			case 3:
				h.NumRows = v
				seen |= 1 << 3
			case 4:
				h.Encoding = format.Encoding(v)
				seen |= 1 << 4
			case 5:
				h.DefinitionLevelsByteLength = v
				seen |= 1 << 5
			case 6:
				h.RepetitionLevelsByteLength = v
				seen |= 1 << 6
			}
			continue
		}

		if id == 7 && thriftcompact.IsBool(typ) {
			h.IsCompressed = thrift.Null[bool]{V: typ == thrift.TRUE, Valid: true}
			continue
		}

		// Field 8 (Statistics) and any unknown or type-mismatched fields are skipped.
		if err := c.Skip(typ, 2); err != nil {
			return err
		}
	}

	const requiredMask = (1 << 1) | (1 << 2) | (1 << 3) | (1 << 4) | (1 << 5) | (1 << 6)
	if seen&requiredMask != requiredMask {
		return missingRequiredI32Field(seen, requiredMask)
	}
	return nil
}

func missingRequiredI32Field(seen, requiredMask uint8) error {
	missing := requiredMask &^ seen
	for id := int16(1); id <= 7; id++ {
		if missing&(1<<uint(id)) != 0 {
			return &thrift.MissingField{Field: thrift.Field{ID: id, Type: thrift.I32}}
		}
	}
	return nil
}
