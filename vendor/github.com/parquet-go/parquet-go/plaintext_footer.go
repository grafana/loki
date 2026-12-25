package parquet

import (
	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

// The plaintext-footer view of FileMetaData matches format.FileMetaData except
// that ColumnMetaData.Statistics does not use the writezero tag. A zero
// Statistics value is then omitted, which is how Encryption.md section 5.5
// strips statistics. The writer keeps only the fields in
// plaintextFooterKeptFields. Statistics, EncodingStats, SizeStatistics, and
// GeospatialStatistics are left zero. Every other
// field keeps the format type's tag so a plaintext footer still carries
// offsets, sizes, and encodings.
//
// TestPlaintextFooterViewMatchesFileMetaData fails when a thrift field is
// added to the format types and not to this view.

type plaintextFooterFileMeta struct {
	Version                  int32                                 `thrift:"1,required"`
	Schema                   thrift.Slice[format.SchemaElement]    `thrift:"2,required"`
	NumRows                  int64                                 `thrift:"3,required"`
	RowGroups                thrift.Slice[plaintextFooterRowGroup] `thrift:"4,required"`
	KeyValueMetadata         thrift.Slice[format.KeyValue]         `thrift:"5,optional"`
	CreatedBy                string                                `thrift:"6,optional"`
	ColumnOrders             thrift.Slice[format.ColumnOrder]      `thrift:"7,optional"`
	EncryptionAlgorithm      format.EncryptionAlgorithm            `thrift:"8,optional"`
	FooterSigningKeyMetadata []byte                                `thrift:"9,optional"`
}

type plaintextFooterRowGroup struct {
	Columns             thrift.Slice[plaintextFooterColumnChunk] `thrift:"1,required"`
	TotalByteSize       int64                                    `thrift:"2,required"`
	NumRows             int64                                    `thrift:"3,required"`
	SortingColumns      thrift.Slice[format.SortingColumn]       `thrift:"4,optional"`
	FileOffset          int64                                    `thrift:"5,optional"`
	TotalCompressedSize int64                                    `thrift:"6,optional"`
	Ordinal             int16                                    `thrift:"7,optional,writezero"`
}

type plaintextFooterColumnChunk struct {
	FilePath                string                      `thrift:"1,optional"`
	FileOffset              int64                       `thrift:"2,required"`
	MetaData                plaintextFooterColumnMeta   `thrift:"3,optional"`
	OffsetIndexOffset       int64                       `thrift:"4,optional"`
	OffsetIndexLength       int32                       `thrift:"5,optional"`
	ColumnIndexOffset       int64                       `thrift:"6,optional"`
	ColumnIndexLength       int32                       `thrift:"7,optional"`
	CryptoMetadata          format.ColumnCryptoMetaData `thrift:"8,optional"`
	EncryptedColumnMetadata []byte                      `thrift:"9,optional"`
}

type plaintextFooterColumnMeta struct {
	Type                  format.Type                            `thrift:"1,required"`
	Encoding              thrift.Slice[format.Encoding]          `thrift:"2,required"`
	PathInSchema          thrift.Slice[string]                   `thrift:"3,required"`
	Codec                 format.CompressionCodec                `thrift:"4,required"`
	NumValues             int64                                  `thrift:"5,required"`
	TotalUncompressedSize int64                                  `thrift:"6,required"`
	TotalCompressedSize   int64                                  `thrift:"7,required"`
	KeyValueMetadata      thrift.Slice[format.KeyValue]          `thrift:"8,optional"`
	DataPageOffset        int64                                  `thrift:"9,required"`
	IndexPageOffset       int64                                  `thrift:"10,optional"`
	DictionaryPageOffset  int64                                  `thrift:"11,optional"`
	Statistics            format.Statistics                      `thrift:"12,optional"`
	EncodingStats         thrift.Slice[format.PageEncodingStats] `thrift:"13,optional"`
	BloomFilterOffset     int64                                  `thrift:"14,optional"`
	BloomFilterLength     int32                                  `thrift:"15,optional"`
	SizeStatistics        format.SizeStatistics                  `thrift:"16,optional"`
	GeospatialStatistics  format.GeospatialStatistics            `thrift:"17,optional"`
}

func encodePlaintextFooterMeta(meta *format.FileMetaData) ([]byte, error) {
	return thrift.Marshal(&thrift.CompactProtocol{}, plaintextFooterFileMetaFrom(meta))
}

func plaintextFooterFileMetaFrom(meta *format.FileMetaData) *plaintextFooterFileMeta {
	view := &plaintextFooterFileMeta{
		Version:                  meta.Version,
		Schema:                   meta.Schema,
		NumRows:                  meta.NumRows,
		KeyValueMetadata:         meta.KeyValueMetadata,
		CreatedBy:                meta.CreatedBy,
		ColumnOrders:             meta.ColumnOrders,
		EncryptionAlgorithm:      meta.EncryptionAlgorithm,
		FooterSigningKeyMetadata: meta.FooterSigningKeyMetadata,
	}
	if meta.RowGroups == nil {
		return view
	}
	view.RowGroups = make(thrift.Slice[plaintextFooterRowGroup], len(meta.RowGroups))
	for i := range meta.RowGroups {
		view.RowGroups[i] = plaintextFooterRowGroupFrom(&meta.RowGroups[i])
	}
	return view
}

func plaintextFooterRowGroupFrom(rg *format.RowGroup) plaintextFooterRowGroup {
	out := plaintextFooterRowGroup{
		TotalByteSize:       rg.TotalByteSize,
		NumRows:             rg.NumRows,
		SortingColumns:      rg.SortingColumns,
		FileOffset:          rg.FileOffset,
		TotalCompressedSize: rg.TotalCompressedSize,
		Ordinal:             rg.Ordinal,
	}
	if rg.Columns == nil {
		return out
	}
	out.Columns = make(thrift.Slice[plaintextFooterColumnChunk], len(rg.Columns))
	for i := range rg.Columns {
		out.Columns[i] = plaintextFooterColumnChunkFrom(&rg.Columns[i])
	}
	return out
}

func plaintextFooterColumnChunkFrom(c *format.ColumnChunk) plaintextFooterColumnChunk {
	return plaintextFooterColumnChunk{
		FilePath:                c.FilePath,
		FileOffset:              c.FileOffset,
		MetaData:                plaintextFooterColumnMetaFrom(c.MetaData),
		OffsetIndexOffset:       c.OffsetIndexOffset,
		OffsetIndexLength:       c.OffsetIndexLength,
		ColumnIndexOffset:       c.ColumnIndexOffset,
		ColumnIndexLength:       c.ColumnIndexLength,
		CryptoMetadata:          c.CryptoMetadata,
		EncryptedColumnMetadata: c.EncryptedColumnMetadata,
	}
}

func plaintextFooterColumnMetaFrom(m format.ColumnMetaData) plaintextFooterColumnMeta {
	return plaintextFooterColumnMeta{
		Type:                  m.Type,
		Encoding:              m.Encoding,
		PathInSchema:          m.PathInSchema,
		Codec:                 m.Codec,
		NumValues:             m.NumValues,
		TotalUncompressedSize: m.TotalUncompressedSize,
		TotalCompressedSize:   m.TotalCompressedSize,
		KeyValueMetadata:      m.KeyValueMetadata,
		DataPageOffset:        m.DataPageOffset,
		IndexPageOffset:       m.IndexPageOffset,
		DictionaryPageOffset:  m.DictionaryPageOffset,
		Statistics:            m.Statistics,
		EncodingStats:         m.EncodingStats,
		BloomFilterOffset:     m.BloomFilterOffset,
		BloomFilterLength:     m.BloomFilterLength,
		SizeStatistics:        m.SizeStatistics,
		GeospatialStatistics:  m.GeospatialStatistics,
	}
}
