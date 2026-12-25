package parquet

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/encoding"
)

// ReadMode is an enum that is used to configure the way that a File reads pages.
type ReadMode int

const (
	ReadModeSync  ReadMode = iota // ReadModeSync reads pages synchronously on demand (Default).
	ReadModeAsync                 // ReadModeAsync reads pages asynchronously in the background.
)

const (
	DefaultColumnIndexSizeLimit = 16
	DefaultColumnBufferCapacity = 16 * 1024
	DefaultPageBufferSize       = 256 * 1024
	DefaultWriteBufferSize      = 32 * 1024
	DefaultDataPageVersion      = 2
	DefaultDataPageStatistics   = true
	DefaultSkipMagicBytes       = false
	DefaultSkipPageIndex        = false
	DefaultSkipBloomFilters     = false
	DefaultPrefetchBloomFilters = false
	DefaultMaxRowsPerRowGroup   = math.MaxInt64
	DefaultReadMode             = ReadModeSync
)

const (
	parquetGoModulePath = "github.com/parquet-go/parquet-go"
)

var (
	defaultCreatedByInfo string
	defaultCreatedByOnce sync.Once
)

func defaultCreatedBy() string {
	defaultCreatedByOnce.Do(func() {
		createdBy := parquetGoModulePath
		build, ok := debug.ReadBuildInfo()
		if ok {
			for _, mod := range build.Deps {
				if mod.Replace == nil && mod.Path == parquetGoModulePath {
					semver, _, buildsha := parseModuleVersion(mod.Version)
					createdBy = formatCreatedBy(createdBy, semver, buildsha)
					break
				}
			}
		}
		defaultCreatedByInfo = createdBy
	})
	return defaultCreatedByInfo
}

func parseModuleVersion(version string) (semver, datetime, buildsha string) {
	semver, version = splitModuleVersion(version)
	datetime, version = splitModuleVersion(version)
	buildsha, _ = splitModuleVersion(version)
	semver = strings.TrimPrefix(semver, "v")
	return
}

func splitModuleVersion(s string) (head, tail string) {
	if before, after, ok := strings.Cut(s, "-"); !ok {
		head = s
	} else {
		head, tail = before, after
	}
	return
}

func formatCreatedBy(application, version, build string) string {
	return application + " version " + version + "(build " + build + ")"
}

// The FileConfig type carries configuration options for parquet files.
//
// FileConfig implements the FileOption interface so it can be used directly
// as argument to the OpenFile function when needed, for example:
//
//	f, err := parquet.OpenFile(reader, size, &parquet.FileConfig{
//		SkipPageIndex:    true,
//		SkipBloomFilters: true,
//		ReadMode:         ReadModeAsync,
//	})
type FileConfig struct {
	SkipMagicBytes       bool
	SkipPageIndex        bool
	SkipBloomFilters     bool
	PrefetchBloomFilters bool
	OptimisticRead       bool
	ReadBufferSize       int
	ReadMode             ReadMode
	Schema               *Schema
	Decryption           *DecryptionConfig
	CompressionCodecs    []compress.Codec
}

// DefaultFileConfig returns a new FileConfig value initialized with the
// default file configuration.
func DefaultFileConfig() *FileConfig {
	return &FileConfig{
		SkipMagicBytes:       DefaultSkipMagicBytes,
		SkipPageIndex:        DefaultSkipPageIndex,
		SkipBloomFilters:     DefaultSkipBloomFilters,
		PrefetchBloomFilters: DefaultPrefetchBloomFilters,
		ReadBufferSize:       defaultReadBufferSize,
		ReadMode:             DefaultReadMode,
		Schema:               nil,
	}
}

// NewFileConfig constructs a new file configuration applying the options passed
// as arguments.
//
// The function returns an non-nil error if some of the options carried invalid
// configuration values.
func NewFileConfig(options ...FileOption) (*FileConfig, error) {
	config := DefaultFileConfig()
	config.Apply(options...)
	return config, config.Validate()
}

// Apply applies the given list of options to c.
func (c *FileConfig) Apply(options ...FileOption) {
	for _, opt := range options {
		opt.ConfigureFile(c)
	}
}

// ConfigureFile applies configuration options from c to config.
func (c *FileConfig) ConfigureFile(config *FileConfig) {
	codecs := c.CompressionCodecs
	if len(codecs) == 0 {
		codecs = config.CompressionCodecs
	}
	*config = FileConfig{
		SkipMagicBytes:       c.SkipMagicBytes,
		SkipPageIndex:        c.SkipPageIndex,
		SkipBloomFilters:     c.SkipBloomFilters,
		PrefetchBloomFilters: c.PrefetchBloomFilters,
		ReadBufferSize:       cmp.Or(c.ReadBufferSize, config.ReadBufferSize),
		ReadMode:             ReadMode(cmp.Or(int(c.ReadMode), int(config.ReadMode))),
		Schema:               cmp.Or(c.Schema, config.Schema),
		Decryption:           cmp.Or(c.Decryption, config.Decryption),
		CompressionCodecs:    codecs,
	}
}

// Validate returns a non-nil error if the configuration of c is invalid.
func (c *FileConfig) Validate() error {
	return nil
}

// The ReaderConfig type carries configuration options for parquet readers.
//
// ReaderConfig implements the ReaderOption interface so it can be used directly
// as argument to the NewReader function when needed, for example:
//
//	reader := parquet.NewReader(output, schema, &parquet.ReaderConfig{
//		// ...
//	})
type ReaderConfig struct {
	Schema       *Schema
	SchemaConfig *SchemaConfig
}

// DefaultReaderConfig returns a new ReaderConfig value initialized with the
// default reader configuration.
func DefaultReaderConfig() *ReaderConfig {
	return &ReaderConfig{
		SchemaConfig: DefaultSchemaConfig(),
	}
}

// NewReaderConfig constructs a new reader configuration applying the options
// passed as arguments.
//
// The function returns an non-nil error if some of the options carried invalid
// configuration values.
func NewReaderConfig(options ...ReaderOption) (*ReaderConfig, error) {
	config := DefaultReaderConfig()
	config.Apply(options...)
	return config, config.Validate()
}

// Apply applies the given list of options to c.
func (c *ReaderConfig) Apply(options ...ReaderOption) {
	for _, opt := range options {
		opt.ConfigureReader(c)
	}
}

// ConfigureReader applies configuration options from c to config.
func (c *ReaderConfig) ConfigureReader(config *ReaderConfig) {
	*config = ReaderConfig{
		Schema:       cmp.Or(c.Schema, config.Schema),
		SchemaConfig: cmp.Or(c.SchemaConfig, config.SchemaConfig),
	}
}

// Validate returns a non-nil error if the configuration of c is invalid.
func (c *ReaderConfig) Validate() error {
	return nil
}

// The WriterConfig type carries configuration options for parquet writers.
//
// WriterConfig implements the WriterOption interface so it can be used directly
// as argument to the NewWriter function when needed, for example:
//
//	writer := parquet.NewWriter(output, schema, &parquet.WriterConfig{
//		CreatedBy: "my test program",
//	})
type WriterConfig struct {
	CreatedBy                    string
	ColumnPageBuffers            BufferPool
	ColumnIndexSizeLimit         func(path []string) int
	PageBufferSize               int
	WriteBufferSize              int
	DataPageVersion              int
	DataPageStatistics           bool
	DeprecatedDataPageStatistics bool
	MaxRowsPerRowGroup           int64
	KeyValueMetadata             map[string]string
	Schema                       *Schema
	BloomFilters                 []BloomFilterColumn
	DeferredBloomFiltersBuffers  BufferPool
	BloomFilterCompression       compress.Codec
	Compression                  compress.Codec
	Sorting                      SortingConfig
	SkipPageBounds               [][]string
	SkipPageStatistics           [][]string
	Encodings                    map[Kind]encoding.Encoding
	DictionaryMaxBytes           int64
	SchemaConfig                 *SchemaConfig
	Encryption                   *EncryptionConfig
}

// DefaultWriterConfig returns a new WriterConfig value initialized with the
// default writer configuration.
func DefaultWriterConfig() *WriterConfig {
	return &WriterConfig{
		CreatedBy:            defaultCreatedBy(),
		ColumnPageBuffers:    &defaultColumnBufferPool,
		ColumnIndexSizeLimit: func(path []string) int { return DefaultColumnIndexSizeLimit },
		PageBufferSize:       DefaultPageBufferSize,
		WriteBufferSize:      DefaultWriteBufferSize,
		DataPageVersion:      DefaultDataPageVersion,
		DataPageStatistics:   DefaultDataPageStatistics,
		MaxRowsPerRowGroup:   DefaultMaxRowsPerRowGroup,
		SchemaConfig:         DefaultSchemaConfig(),
		Sorting: SortingConfig{
			SortingBuffers: &defaultSortingBufferPool,
		},
	}
}

// NewWriterConfig constructs a new writer configuration applying the options
// passed as arguments.
//
// The function returns an non-nil error if some of the options carried invalid
// configuration values.
func NewWriterConfig(options ...WriterOption) (*WriterConfig, error) {
	config := DefaultWriterConfig()
	config.Apply(options...)
	return config, config.Validate()
}

// Apply applies the given list of options to c.
func (c *WriterConfig) Apply(options ...WriterOption) {
	for _, opt := range options {
		opt.ConfigureWriter(c)
	}
}

// ConfigureWriter applies configuration options from c to config.
func (c *WriterConfig) ConfigureWriter(config *WriterConfig) {
	keyValueMetadata := config.KeyValueMetadata
	if len(c.KeyValueMetadata) > 0 {
		if keyValueMetadata == nil {
			keyValueMetadata = make(map[string]string, len(c.KeyValueMetadata))
		}
		maps.Copy(keyValueMetadata, c.KeyValueMetadata)
	}

	encodings := config.Encodings
	if len(c.Encodings) > 0 {
		if encodings == nil {
			encodings = make(map[Kind]encoding.Encoding, len(c.Encodings))
		}
		maps.Copy(encodings, c.Encodings)
	}

	*config = WriterConfig{
		CreatedBy:                    cmp.Or(c.CreatedBy, config.CreatedBy),
		ColumnPageBuffers:            cmp.Or(c.ColumnPageBuffers, config.ColumnPageBuffers),
		ColumnIndexSizeLimit:         coalesceFunc(c.ColumnIndexSizeLimit, config.ColumnIndexSizeLimit),
		PageBufferSize:               cmp.Or(c.PageBufferSize, config.PageBufferSize),
		WriteBufferSize:              cmp.Or(c.WriteBufferSize, config.WriteBufferSize),
		DataPageVersion:              cmp.Or(c.DataPageVersion, config.DataPageVersion),
		DataPageStatistics:           c.DataPageStatistics || config.DataPageStatistics,
		DeprecatedDataPageStatistics: c.DeprecatedDataPageStatistics || config.DeprecatedDataPageStatistics,
		MaxRowsPerRowGroup:           cmp.Or(c.MaxRowsPerRowGroup, config.MaxRowsPerRowGroup),
		KeyValueMetadata:             keyValueMetadata,
		Schema:                       cmp.Or(c.Schema, config.Schema),
		BloomFilters:                 coalesceSlices(c.BloomFilters, config.BloomFilters),
		DeferredBloomFiltersBuffers:  cmp.Or(c.DeferredBloomFiltersBuffers, config.DeferredBloomFiltersBuffers),
		BloomFilterCompression:       cmp.Or(c.BloomFilterCompression, config.BloomFilterCompression),
		Compression:                  cmp.Or(c.Compression, config.Compression),
		Sorting:                      coalesceSortingConfig(c.Sorting, config.Sorting),
		SkipPageBounds:               coalesceSlices(c.SkipPageBounds, config.SkipPageBounds),
		SkipPageStatistics:           coalesceSlices(c.SkipPageStatistics, config.SkipPageStatistics),
		Encodings:                    encodings,
		DictionaryMaxBytes:           cmp.Or(c.DictionaryMaxBytes, config.DictionaryMaxBytes),
		SchemaConfig:                 cmp.Or(c.SchemaConfig, config.SchemaConfig),
		Encryption:                   cmp.Or(c.Encryption, config.Encryption),
	}
}

// Validate returns a non-nil error if the configuration of c is invalid.
func (c *WriterConfig) Validate() error {
	const baseName = "parquet.(*WriterConfig)."
	return errorInvalidConfiguration(
		validateNotNil(baseName+"ColumnPageBuffers", c.ColumnPageBuffers),
		validatePositiveInt(baseName+"PageBufferSize", c.PageBufferSize),
		validateOneOfInt(baseName+"DataPageVersion", c.DataPageVersion, 1, 2),
		c.Sorting.Validate(),
	)
}

// The RowGroupConfig type carries configuration options for parquet row groups.
//
// RowGroupConfig implements the RowGroupOption interface so it can be used
// directly as argument to the NewBuffer function when needed, for example:
//
//	buffer := parquet.NewBuffer(&parquet.RowGroupConfig{
//		ColumnBufferCapacity: 10_000,
//	})
type RowGroupConfig struct {
	ColumnBufferCapacity int
	Schema               *Schema
	Sorting              SortingConfig
}

// DefaultRowGroupConfig returns a new RowGroupConfig value initialized with the
// default row group configuration.
func DefaultRowGroupConfig() *RowGroupConfig {
	return &RowGroupConfig{
		ColumnBufferCapacity: DefaultColumnBufferCapacity,
		Sorting: SortingConfig{
			SortingBuffers: &defaultSortingBufferPool,
		},
	}
}

// NewRowGroupConfig constructs a new row group configuration applying the
// options passed as arguments.
//
// The function returns an non-nil error if some of the options carried invalid
// configuration values.
func NewRowGroupConfig(options ...RowGroupOption) (*RowGroupConfig, error) {
	config := DefaultRowGroupConfig()
	config.Apply(options...)
	return config, config.Validate()
}

// Validate returns a non-nil error if the configuration of c is invalid.
func (c *RowGroupConfig) Validate() error {
	const baseName = "parquet.(*RowGroupConfig)."
	return errorInvalidConfiguration(
		validatePositiveInt(baseName+"ColumnBufferCapacity", c.ColumnBufferCapacity),
		c.Sorting.Validate(),
	)
}

func (c *RowGroupConfig) Apply(options ...RowGroupOption) {
	for _, opt := range options {
		opt.ConfigureRowGroup(c)
	}
}

func (c *RowGroupConfig) ConfigureRowGroup(config *RowGroupConfig) {
	*config = RowGroupConfig{
		ColumnBufferCapacity: cmp.Or(c.ColumnBufferCapacity, config.ColumnBufferCapacity),
		Schema:               cmp.Or(c.Schema, config.Schema),
		Sorting:              coalesceSortingConfig(c.Sorting, config.Sorting),
	}
}

// The SortingConfig type carries configuration options for parquet row groups.
//
// SortingConfig implements the SortingOption interface so it can be used
// directly as argument to the NewSortingWriter function when needed,
// for example:
//
//	buffer := parquet.NewSortingWriter[Row](
//		parquet.SortingWriterConfig(
//			parquet.DropDuplicatedRows(true),
//		),
//	})
type SortingConfig struct {
	SortingBuffers     BufferPool
	SortingColumns     []SortingColumn
	DropDuplicatedRows bool
}

// DefaultSortingConfig returns a new SortingConfig value initialized with the
// default row group configuration.
func DefaultSortingConfig() *SortingConfig {
	return &SortingConfig{
		SortingBuffers: &defaultSortingBufferPool,
	}
}

// NewSortingConfig constructs a new sorting configuration applying the
// options passed as arguments.
//
// The function returns an non-nil error if some of the options carried invalid
// configuration values.
func NewSortingConfig(options ...SortingOption) (*SortingConfig, error) {
	config := DefaultSortingConfig()
	config.Apply(options...)
	return config, config.Validate()
}

func (c *SortingConfig) Validate() error {
	const baseName = "parquet.(*SortingConfig)."
	return errorInvalidConfiguration(
		validateNotNil(baseName+"SortingBuffers", c.SortingBuffers),
	)
}

func (c *SortingConfig) Apply(options ...SortingOption) {
	for _, opt := range options {
		opt.ConfigureSorting(c)
	}
}

func (c *SortingConfig) ConfigureSorting(config *SortingConfig) {
	*config = coalesceSortingConfig(*c, *config)
}

// SchemaOption is an interface implemented by types that carry configuration
// options for parquet schemas.  SchemaOption also implements ReaderOption and WriterOption
// and may be used to configure the way NewGenericReader and NewGenericWriter derive schemas from the arguments.
type SchemaOption interface {
	ReaderOption
	WriterOption

	ConfigureSchema(*SchemaConfig)
}

// FileOption is an interface implemented by types that carry configuration
// options for parquet files.
type FileOption interface {
	ConfigureFile(*FileConfig)
}

// ReaderOption is an interface implemented by types that carry configuration
// options for parquet readers.
type ReaderOption interface {
	ConfigureReader(*ReaderConfig)
}

// WriterOption is an interface implemented by types that carry configuration
// options for parquet writers.
type WriterOption interface {
	ConfigureWriter(*WriterConfig)
}

// RowGroupOption is an interface implemented by types that carry configuration
// options for parquet row groups.
type RowGroupOption interface {
	ConfigureRowGroup(*RowGroupConfig)
}

// SortingOption is an interface implemented by types that carry configuration
// options for parquet sorting writers.
type SortingOption interface {
	ConfigureSorting(*SortingConfig)
}

// SkipMagicBytes is a file configuration option which prevents automatically
// reading the magic bytes when opening a parquet file, when set to true. This
// is useful as an optimization when programs can trust that they are dealing
// with parquet files and do not need to verify the first 4 bytes.
func SkipMagicBytes(skip bool) FileOption {
	return fileOption(func(config *FileConfig) { config.SkipMagicBytes = skip })
}

// SkipPageIndex is a file configuration option which prevents automatically
// reading the page index when opening a parquet file, when set to true. This is
// useful as an optimization when programs know that they will not need to
// consume the page index.
//
// Defaults to false.
func SkipPageIndex(skip bool) FileOption {
	return fileOption(func(config *FileConfig) { config.SkipPageIndex = skip })
}

// SkipBloomFilters is a file configuration option which prevents automatically
// reading the bloom filter headers when opening a parquet file, when set to
// true. This is useful as an optimization when programs know that they will not
// need to consume the bloom filters.
//
// Defaults to false.
func SkipBloomFilters(skip bool) FileOption {
	return fileOption(func(config *FileConfig) { config.SkipBloomFilters = skip })
}

// PrefetchBloomFilters is a file configuration option that controls whether the
// bloom filter contents are loaded into memory when a file is opened. By
// default, only the headers are parsed, requiring further reads to the file to
// probe the filter. Using this option with OptimisticRead can be useful when
// reading from remote storage, reducing network round trips.
//
// Defaults to false.
func PrefetchBloomFilters(prefetch bool) FileOption {
	return fileOption(func(config *FileConfig) { config.PrefetchBloomFilters = prefetch })
}

// OptimisticRead configures a file to optimistically perform larger buffered
// reads to improve performance. This is useful when reading from remote storage
// and amortize the cost of network round trips.
//
// This is an option instead of enabled by default because dependents of this
// package have historically relied on the read patterns to provide external
// caches and achieve similar results (e.g., Tempo).
//
// When enabled, optional section hooks on the underlying io.ReaderAt
// (SetMagicFooterSection, SetFooterSection, SetColumnIndexSection,
// SetOffsetIndexSection, SetBloomFilterSection) still report each section's
// full logical (offset, length) in the file, even though a section may be
// served entirely from the optimistic buffer (no underlying ReadAt) or by
// reading only the unbuffered prefix before the buffer starts.
func OptimisticRead(enabled bool) FileOption {
	return fileOption(func(config *FileConfig) { config.OptimisticRead = enabled })
}

// FileReadMode is a file configuration option which controls the way pages
// are read. Currently the only two options are ReadModeAsync and ReadModeSync
// which control whether or not pages are loaded asynchronously. It can be
// advantageous to use ReadModeAsync if your reader is backed by network
// storage.
//
// Defaults to ReadModeSync.
func FileReadMode(mode ReadMode) FileOption {
	return fileOption(func(config *FileConfig) { config.ReadMode = mode })
}

// ReadBufferSize is a file configuration option which controls the default
// buffer sizes for reads made to the provided io.Reader. The default of 4096
// is appropriate for disk based access but if your reader is backed by network
// storage it can be advantageous to increase this value to something more like
// 4 MiB.
//
// Defaults to 4096.
func ReadBufferSize(size int) FileOption {
	return fileOption(func(config *FileConfig) { config.ReadBufferSize = size })
}

// FileSchema is used to pass a known schema in while opening a Parquet file.
// This optimization is only useful if your application is currently opening
// an extremely large number of parquet files with the same, known schema.
//
// Defaults to nil.
func FileSchema(schema *Schema) FileOption {
	return fileOption(func(config *FileConfig) { config.Schema = schema })
}

// FileCompressionCodecs sets the codecs that the pages of a file are
// decompressed with. Gzip-compressed bloom filters use the gzip codec
// from this list. Each codec replaces, for this file only, the
// default codec of the same kind (the one its CompressionCodec method
// returns). Kinds that are not given use the codecs that
// LookupCompressionCodec returns. When two codecs are of the same
// kind, the last one is used.
//
// With no codecs, the file uses the default codecs, as when the option
// is not given: FileCompressionCodecs() after another
// FileCompressionCodecs undoes it. The option keeps a copy of codecs,
// so changing the slice later does not change the file's codecs.
//
// This lets a program read files with codecs it configures itself,
// as the Compression option does for a writer, without changing the
// codecs that every other file of the process shares.
//
// Defaults to none.
func FileCompressionCodecs(codecs ...compress.Codec) FileOption {
	if len(codecs) == 0 {
		codecs = nil
	} else {
		codecs = slices.Clone(codecs)
	}
	return fileOption(func(config *FileConfig) { config.CompressionCodecs = codecs })
}

// PageBufferSize configures the size of column page buffers on parquet writers.
//
// Note that the page buffer size refers to the in-memory buffers where pages
// are generated, not the size of pages after encoding and compression.
// This design choice was made to help control the amount of memory needed to
// read and write pages rather than controlling the space used by the encoded
// representation on disk.
//
// Defaults to 256KiB.
func PageBufferSize(size int) WriterOption {
	return writerOption(func(config *WriterConfig) { config.PageBufferSize = size })
}

// WriteBufferSize configures the size of the write buffer.
//
// Setting the writer buffer size to zero deactivates buffering, all writes are
// immediately sent to the output io.Writer.
//
// Defaults to 32KiB.
func WriteBufferSize(size int) WriterOption {
	return writerOption(func(config *WriterConfig) { config.WriteBufferSize = size })
}

// MaxRowsPerRowGroup configures the maximum number of rows that a writer will
// produce in each row group.
//
// This limit is useful to control size of row groups in both number of rows and
// byte size. While controlling the byte size of a row group is difficult to
// achieve with parquet due to column encoding and compression, the number of
// rows remains a useful proxy.
//
// Defaults to unlimited.
func MaxRowsPerRowGroup(numRows int64) WriterOption {
	if numRows <= 0 {
		numRows = DefaultMaxRowsPerRowGroup
	}
	return writerOption(func(config *WriterConfig) { config.MaxRowsPerRowGroup = numRows })
}

// CreatedBy creates a configuration option which sets the name of the
// application that created a parquet file.
//
// The option formats the "CreatedBy" file metadata according to the convention
// described by the parquet spec:
//
//	"<application> version <version> (build <build>)"
//
// By default, the option is set to the parquet-go module name, version, and
// build hash.
func CreatedBy(application, version, build string) WriterOption {
	createdBy := formatCreatedBy(application, version, build)
	return writerOption(func(config *WriterConfig) { config.CreatedBy = createdBy })
}

// ColumnPageBuffers creates a configuration option to customize the buffer pool
// used when constructing row groups. This can be used to provide on-disk buffers
// as swap space to ensure that the parquet file creation will no be bottlenecked
// on the amount of memory available.
//
// Defaults to using in-memory buffers.
func ColumnPageBuffers(buffers BufferPool) WriterOption {
	return writerOption(func(config *WriterConfig) { config.ColumnPageBuffers = buffers })
}

// ColumnIndexSizeLimit creates a configuration option to customize the size
// limit of BYTE_ARRAY page boundaries recorded in column indexes. The result
// of the provided function must be larger than 0.
//
// Defaults to the function that returns 16 for all paths.
func ColumnIndexSizeLimit(f func(path []string) int) WriterOption {
	return writerOption(func(config *WriterConfig) { config.ColumnIndexSizeLimit = f })
}

// DataPageVersion creates a configuration option which configures the version of
// data pages used when creating a parquet file.
//
// Defaults to version 2.
func DataPageVersion(version int) WriterOption {
	return writerOption(func(config *WriterConfig) { config.DataPageVersion = version })
}

// DataPageStatistics creates a configuration option which defines whether data
// page statistics are emitted. This option is useful when generating parquet
// files that intend to be backward compatible with older readers which may not
// have the ability to load page statistics from the column index.
//
// This used to be disabled by default, but it was switched from false to true
// after v0.26.0, because the computation of page statistics is cheap and query
// engines do better the more statistics they have available, enabling is a more
// sensible default.
//
// Defaults to true.
func DataPageStatistics(enabled bool) WriterOption {
	return writerOption(func(config *WriterConfig) { config.DataPageStatistics = enabled })
}

// DeprecatedDataPageStatistics creates a configuration option which defines
// whether to also write the deprecated Min/Max fields in column chunk
// statistics, in addition to the standard MinValue/MaxValue fields. This option
// is useful for backward compatibility with older readers that only understand
// the deprecated fields.
//
// The deprecated Min/Max fields use signed comparison, while MinValue/MaxValue
// respect the column's logical type ordering. For columns where these orderings
// differ (e.g., unsigned integers), enabling this option may produce incorrect
// statistics for older readers.
//
// Defaults to false.
func DeprecatedDataPageStatistics(enabled bool) WriterOption {
	return writerOption(func(config *WriterConfig) { config.DeprecatedDataPageStatistics = enabled })
}

// KeyValueMetadata creates a configuration option which adds key/value metadata
// to add to the metadata of parquet files.
//
// This option is additive, it may be used multiple times to add more than one
// key/value pair.
//
// Keys are assumed to be unique, if the same key is repeated multiple times the
// last value is retained. While the parquet format does not require unique keys,
// this design decision was made to optimize for the most common use case where
// applications leverage this extension mechanism to associate single values to
// keys. This may create incompatibilities with other parquet libraries, or may
// cause some key/value pairs to be lost when open parquet files written with
// repeated keys. We can revisit this decision if it ever becomes a blocker.
func KeyValueMetadata(key, value string) WriterOption {
	return writerOption(func(config *WriterConfig) {
		if config.KeyValueMetadata == nil {
			config.KeyValueMetadata = map[string]string{key: value}
		} else {
			config.KeyValueMetadata[key] = value
		}
	})
}

// BloomFilters creates a configuration option which defines the bloom filters
// that parquet writers should generate.
//
// The compute and memory footprint of generating bloom filters for all columns
// of a parquet schema can be significant, so by default no filters are created
// and applications need to explicitly declare the columns that they want to
// create filters for.
func BloomFilters(filters ...BloomFilterColumn) WriterOption {
	filters = slices.Clone(filters)
	return writerOption(func(config *WriterConfig) { config.BloomFilters = filters })
}

// DeferBloomFiltersWithBuffers creates a configuration option which delays the
// writing of bloom filters until the end of the file. This can be beneficial for
// files read from remote storage with a custom reader, as an optimistic read can
// capture the file footer along with the bloom filters in a single request.
//
// When this option is enabled, the accumulated bloom filters need to be retained
// until the file is closed; it is therefore required to provide a buffer when
// using this option.
//
// Defaults to nil; bloom filters are written immediately after each row group.
func DeferBloomFiltersWithBuffers(buffer BufferPool) WriterOption {
	return writerOption(func(config *WriterConfig) { config.DeferredBloomFiltersBuffers = buffer })
}

// BloomFilterCompression creates a configuration option which sets the
// compression codec used when writing bloom filters. The default is
// uncompressed for backward compatibility.
func BloomFilterCompression(codec compress.Codec) WriterOption {
	return writerOption(func(config *WriterConfig) { config.BloomFilterCompression = codec })
}

// Compression creates a configuration option which sets the default compression
// codec used by a writer for columns where none were defined.
func Compression(codec compress.Codec) WriterOption {
	return writerOption(func(config *WriterConfig) { config.Compression = codec })
}

// SortingWriterConfig is a writer option which applies configuration specific
// to sorting writers.
func SortingWriterConfig(options ...SortingOption) WriterOption {
	options = slices.Clone(options)
	return writerOption(func(config *WriterConfig) { config.Sorting.Apply(options...) })
}

// SkipPageBounds lists the path to a column that shouldn't have bounds written to the
// footer of the parquet file. This is useful for data blobs, like a raw html file,
// where the bounds are not meaningful.
//
// When this option is set, a column that contains a page with values has its
// column index omitted. A zero min and max on that page would claim every value
// is the zero value. A column whose pages are all null still gets a column index.
//
// This option is additive, it may be used multiple times to skip multiple columns.
func SkipPageBounds(path ...string) WriterOption {
	return writerOption(func(config *WriterConfig) { config.SkipPageBounds = append(config.SkipPageBounds, path) })
}

// SkipPageStatistics lists the path to a column that shouldn't have statistics
// written for pages. This is useful for data blobs, like a raw html file,
// where the bounds are not meaningful.
//
// This option has no effect if DataPageStatistics(false) is used.
//
// This option is additive, it may be used multiple times to skip multiple columns.
func SkipPageStatistics(path ...string) WriterOption {
	return writerOption(func(config *WriterConfig) { config.SkipPageStatistics = append(config.SkipPageStatistics, path) })
}

// DefaultEncodingFor creates a configuration option which sets the default encoding
// used by a writer for columns with the specified primitive type where none were defined.
//
// It will fail if the specified enconding isn't compatible with the specified primitive type.
func DefaultEncodingFor(kind Kind, enc encoding.Encoding) WriterOption {
	return writerOption(func(config *WriterConfig) { defaultEncodingFor(config, kind, enc) })
}

func defaultEncodingFor(config *WriterConfig, kind Kind, enc encoding.Encoding) {
	if !canEncode(enc, kind) {
		panic("cannot use encoding " + enc.Encoding().String() + " for kind " + kind.String())
	}
	if config.Encodings == nil {
		config.Encodings = map[Kind]encoding.Encoding{kind: enc}
	} else {
		config.Encodings[kind] = enc
	}
}

// DefaultEncoding creates a configuration option which sets the default encoding
// used by a writer for columns where none were defined.
//
// It will fail if the specified enconding isn't compatible with any of the primitive types.
func DefaultEncoding(enc encoding.Encoding) WriterOption {
	return writerOption(func(config *WriterConfig) {
		defaultEncodingFor(config, Boolean, enc)
		defaultEncodingFor(config, Int32, enc)
		defaultEncodingFor(config, Int64, enc)
		defaultEncodingFor(config, Int96, enc)
		defaultEncodingFor(config, Float, enc)
		defaultEncodingFor(config, Double, enc)
		defaultEncodingFor(config, ByteArray, enc)
		defaultEncodingFor(config, FixedLenByteArray, enc)
	})
}

// DictionaryMaxBytes creates a configuration option which sets the maximum
// size in bytes for each column's dictionary.
//
// When a column's dictionary exceeds this limit, that column will switch from
// dictionary encoding to PLAIN encoding for the remainder of the row group.
// Pages written before the limit was reached remain dictionary-encoded, while
// subsequent pages use PLAIN encoding.
//
// A value of 0 (the default) means unlimited dictionary size.
func DictionaryMaxBytes(size int64) WriterOption {
	return writerOption(func(config *WriterConfig) { config.DictionaryMaxBytes = size })
}

// ColumnBufferCapacity creates a configuration option which defines the size of
// row group column buffers.
//
// Defaults to 16384.
func ColumnBufferCapacity(size int) RowGroupOption {
	return rowGroupOption(func(config *RowGroupConfig) { config.ColumnBufferCapacity = size })
}

// SortingRowGroupConfig is a row group option which applies configuration
// specific sorting row groups.
func SortingRowGroupConfig(options ...SortingOption) RowGroupOption {
	options = slices.Clone(options)
	return rowGroupOption(func(config *RowGroupConfig) { config.Sorting.Apply(options...) })
}

// SortingColumns creates a configuration option which defines the sorting order
// of columns in a row group.
//
// The order of sorting columns passed as argument defines the ordering
// hierarchy; when elements are equal in the first column, the second column is
// used to order rows, etc...
func SortingColumns(columns ...SortingColumn) SortingOption {
	// Make a copy so that we do not retain the input slice generated implicitly
	// for the variable argument list, and also avoid having a nil slice when
	// the option is passed with no sorting columns, so we can differentiate it
	// from it not being passed.
	columns = slices.Clone(columns)
	return sortingOption(func(config *SortingConfig) { config.SortingColumns = columns })
}

// SortingBuffers creates a configuration option which sets the pool of buffers
// used to hold intermediary state when sorting parquet rows.
//
// Defaults to using in-memory buffers.
func SortingBuffers(buffers BufferPool) SortingOption {
	return sortingOption(func(config *SortingConfig) { config.SortingBuffers = buffers })
}

// DropDuplicatedRows configures whether a sorting writer will keep or remove
// duplicated rows.
//
// Two rows are considered duplicates if the values of their all their sorting
// columns are equal.
//
// Defaults to false
func DropDuplicatedRows(drop bool) SortingOption {
	return sortingOption(func(config *SortingConfig) { config.DropDuplicatedRows = drop })
}

// The SchemaConfig type carries configuration options for parquet schemas.
//
// SchemaConfig implements the SchemaOption interface so it can be used directly
// as argument to the SchemaOf function when needed, for example:
//
//	schema := parquet.SchemaOf(obj, &parquet.SchemaConfig{
//		...
//	})
type SchemaConfig struct {
	StructTags []StructTagOption
}

func (c *SchemaConfig) ConfigureSchema(config *SchemaConfig) {
	config.StructTags = coalesceSlices(c.StructTags, config.StructTags)
}

func (c *SchemaConfig) ConfigureReader(config *ReaderConfig) {
	c.ConfigureSchema(config.SchemaConfig)
}

func (c *SchemaConfig) ConfigureWriter(config *WriterConfig) {
	c.ConfigureSchema(config.SchemaConfig)
}

func DefaultSchemaConfig() *SchemaConfig {
	return &SchemaConfig{}
}

// StructTagOption performs runtime replacement of "parquet..." struct tags.  This
// option can be used anywhere a schema is derived from a Go struct including
// SchemaOf, NewGenericReader, and NewGenericWriter.
type StructTagOption struct {
	ColumnPath []string
	StructTag  reflect.StructTag
}

var (
	_ SchemaOption = (*StructTagOption)(nil)
	_ ReaderOption = (*StructTagOption)(nil)
	_ WriterOption = (*StructTagOption)(nil)
)

// StructTag performs runtime replacement of struct tags when deriving a schema from
// a Go struct for the column at the given path.  This option can be used anywhere a schema is
// derived from a Go struct including SchemaOf, NewGenericReader, and NewGenericWriter.
//
// This option is additive, it may be used multiple times to affect multiple columns.
//
// When renaming a column, configure the option by its original name.
func StructTag(tag reflect.StructTag, path ...string) SchemaOption {
	return &StructTagOption{StructTag: tag, ColumnPath: path}
}

func (f *StructTagOption) ConfigureSchema(config *SchemaConfig) {
	config.StructTags = append(config.StructTags, *f)
}

func (f *StructTagOption) ConfigureWriter(config *WriterConfig) {
	f.ConfigureSchema(config.SchemaConfig)
}

func (f *StructTagOption) ConfigureReader(config *ReaderConfig) {
	f.ConfigureSchema(config.SchemaConfig)
}

type fileOption func(*FileConfig)

func (opt fileOption) ConfigureFile(config *FileConfig) { opt(config) }

type readerOption func(*ReaderConfig)

func (opt readerOption) ConfigureReader(config *ReaderConfig) { opt(config) }

type writerOption func(*WriterConfig)

func (opt writerOption) ConfigureWriter(config *WriterConfig) { opt(config) }

type rowGroupOption func(*RowGroupConfig)

func (opt rowGroupOption) ConfigureRowGroup(config *RowGroupConfig) { opt(config) }

type sortingOption func(*SortingConfig)

func (opt sortingOption) ConfigureSorting(config *SortingConfig) { opt(config) }

func coalesceSlices[T any](s1, s2 []T) []T {
	if s1 != nil {
		return s1
	}
	return s2
}

func coalesceFunc[F ~func(I) O, I, O any](f1, f2 F) F {
	if f1 != nil {
		return f1
	}
	return f2
}

func coalesceSortingConfig(c1, c2 SortingConfig) SortingConfig {
	return SortingConfig{
		SortingBuffers:     cmp.Or(c1.SortingBuffers, c2.SortingBuffers),
		SortingColumns:     coalesceSlices(c1.SortingColumns, c2.SortingColumns),
		DropDuplicatedRows: c1.DropDuplicatedRows,
	}
}

func validatePositiveInt(optionName string, optionValue int) error {
	if optionValue > 0 {
		return nil
	}
	return errorInvalidOptionValue(optionName, optionValue)
}

func validatePositiveInt64(optionName string, optionValue int64) error {
	if optionValue > 0 {
		return nil
	}
	return errorInvalidOptionValue(optionName, optionValue)
}

func validateOneOfInt(optionName string, optionValue int, supportedValues ...int) error {
	if slices.Contains(supportedValues, optionValue) {
		return nil
	}
	return errorInvalidOptionValue(optionName, optionValue)
}

func validateNotNil(optionName string, optionValue any) error {
	if optionValue != nil {
		return nil
	}
	return errorInvalidOptionValue(optionName, optionValue)
}

func errorInvalidOptionValue(optionName string, optionValue any) error {
	return fmt.Errorf("invalid option value: %s: %v", optionName, optionValue)
}

func errorInvalidConfiguration(reasons ...error) error {
	var err *invalidConfiguration

	for _, reason := range reasons {
		if reason != nil {
			if err == nil {
				err = new(invalidConfiguration)
			}
			err.reasons = append(err.reasons, reason)
		}
	}

	if err != nil {
		return err
	}

	return nil
}

type invalidConfiguration struct {
	reasons []error
}

func (err *invalidConfiguration) Error() string {
	errorMessage := new(strings.Builder)
	for _, reason := range err.reasons {
		errorMessage.WriteString(reason.Error())
		errorMessage.WriteString("\n")
	}
	errorString := errorMessage.String()
	if errorString != "" {
		errorString = errorString[:len(errorString)-1]
	}
	return errorString
}

var (
	_ FileOption     = (*FileConfig)(nil)
	_ ReaderOption   = (*ReaderConfig)(nil)
	_ WriterOption   = (*WriterConfig)(nil)
	_ RowGroupOption = (*RowGroupConfig)(nil)
	_ SortingOption  = (*SortingConfig)(nil)
	_ SchemaOption   = (*SchemaConfig)(nil)
)
