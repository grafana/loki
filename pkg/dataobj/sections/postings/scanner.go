package postings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/memory"
)

// Each scanner Reader projects only the columns that its scan reads. The Reader
// then skips the pages of the columns that neither the scan nor the predicate
// needs.
//
// A field of a column that the Reader does not project stays at its zero value
// in the Row. The lists below must hold every column that a scan reads.
//
// The predicate of a Reader uses other columns, such as the kind. The Reader
// reads them without projecting them.
var (
	// streamScanProjectedColumns are the columns that [Scanner.ForEachMatchingLabelRow] and
	// [Scanner.ForEachLabelRow] read. They hold the logs section of the row and the
	// column name. They also hold the label value, the stream ID bitmap, and the
	// time range.
	streamScanProjectedColumns = []ColumnType{
		ColumnTypeObjectPath,
		ColumnTypeSectionIndex,
		ColumnTypeColumnName,
		ColumnTypeLabelValue,
		ColumnTypeStreamIDBitmap,
		ColumnTypeMinTimestamp,
		ColumnTypeMaxTimestamp,
	}

	// shardBucketSpanProjectedColumns are the columns of the shard bucket span of a label row. They
	// hold the first and the last shard bucket of its streams.
	shardBucketSpanProjectedColumns = []ColumnType{
		ColumnTypeMinShardBucket,
		ColumnTypeMaxShardBucket,
	}

	// nameScanProjectedColumns are the columns that hold the logs section of a
	// row and the column name.
	nameScanProjectedColumns = []ColumnType{
		ColumnTypeObjectPath,
		ColumnTypeSectionIndex,
		ColumnTypeColumnName,
	}
)

// LabelRow is a label row of a postings section.
type LabelRow struct {
	// Section is the logs section that the row describes.
	Section SectionRef

	// Name and Value are the label name and the label value of the row.
	Name, Value string

	// StreamIDBitmap has bit i set for stream i of the logs section. It is a view of the memory of the
	// row. The rows that one scan makes from the same postings row share that memory, so the caller
	// must not modify it.
	StreamIDBitmap memory.Bitmap

	// MinNS and MaxNS bound the timestamps of the records that the row indexes, in Unix
	// nanoseconds.
	MinNS, MaxNS int64

	// MinShardBucket and MaxShardBucket bound the shard buckets of the streams of the row. They are
	// zero when the readers do not project them (see [NewScannerReaders]).
	MinShardBucket, MaxShardBucket uint32
}

// ScannerReaders contains the readers used by a [Scanner]. Build it with [NewScannerReaders], which
// makes the bloom reader that fits the bloom read mode.
//
// Each reader projects only the columns that its [Scanner] method reads. A
// caller that reads a reader directly gets no data for the other columns.
type ScannerReaders struct {
	MatchLabels  *Reader
	LabelStreams *Reader
	BloomMatches *Reader
	LabelNames   *Reader

	// matchers holds the matchers that MatchLabels reads. The matcher index
	// that [Scanner.ForEachMatchingLabelRow] reports is a position in this list.
	matchers []CompiledMatcher

	// matcherIndexesByName holds, for each label name, the positions in matchers
	// of the matchers with that name.
	matcherIndexesByName map[string][]int

	// bloomPredicates holds the equality predicates that BloomMatches reads,
	// by name.
	bloomPredicates map[string]*labels.Matcher

	bloomMode         BloomReadMode
	bloomOpenDuration time.Duration
	labelNamesStats   RowReaderStatsTracker
}

// ShardBucketRange is an inclusive range of shard buckets. From must not
// exceed To.
type ShardBucketRange struct {
	From, To uint32
}

// NewScannerReaders creates the readers needed to scan sec. The returned
// readers must be opened before they are passed to [NewScanner].
//
// The position of a matcher in matchers is the matcher index that
// [Scanner.ForEachMatchingLabelRow] reports for it.
//
// filters are the selectors that also match the empty value. The scan of the filters reads the
// label rows with the label name of a filter, whatever their value.
//
// predicates may be of any matcher type. Bloom lookups use only the equality
// predicates with a non-empty value, and their names must be distinct. The
// stream label lookup uses every predicate name.
//
// A non-nil bucketRange limits the matcher and filter readers to the label
// rows whose bucket range overlaps it.
//
// The matcher and filter readers project the shard bucket span of the label
// rows only when projectShardBucketSpans is true. Otherwise [LabelRow] reports
// zero for the span. The projection reads two more columns of every label row.
//
// When projectShardBucketSpans is true, NewScannerReaders returns an error for a section that has
// label rows and an invalid span column. [ValidateShardBucketSpans] defines the rule. Without the
// check, a section without the span columns would report zero for every span.
//
// A scan with these readers keeps every matching stream inside the range. It
// can also return streams outside the range, for two reasons:
//
//  1. A row whose bucket range overlaps the range can hold streams outside it.
//  2. A filter such as env!="dev" also matches a stream that lacks the label.
//     If the range skips the row env="dev", the streams of that row look like
//     they lack env. They pass the filter, and they lie outside the range.
//
// NewScannerReaders returns an error when:
//   - From exceeds To;
//   - a label row of sec has no bucket range;
//   - two equality predicates share a name;
//   - the bloom read mode is unknown;
//   - a lazy bloom read needs a column that sec lacks.
//
// The bloom reader follows the [BloomReadMode] that [WithBloomReadMode] sets. The default is
// [BloomReadEager].
func NewScannerReaders(
	sec *Section,
	matchers []CompiledMatcher,
	filters []CompiledMatcher,
	predicates []*labels.Matcher,
	labelStats dataset.RowReaderStatsTracker,
	bloomStats dataset.RowReaderStatsTracker,
	bucketRange *ShardBucketRange,
	projectShardBucketSpans bool,
	opts ...ScannerReadersOption,
) (*ScannerReaders, error) {
	readers := &ScannerReaders{}
	for _, opt := range opts {
		opt(readers)
	}
	switch readers.bloomMode {
	case BloomReadEager, BloomReadLazy:
	default:
		return nil, fmt.Errorf("unknown bloom read mode %d", readers.bloomMode)
	}

	if projectShardBucketSpans {
		if err := ValidateShardBucketSpans(sec); err != nil {
			return nil, err
		}
	}

	kindCol := sectionColumn(sec, ColumnTypeKind)
	nameCol := sectionColumn(sec, ColumnTypeColumnName)
	valueCol := sectionColumn(sec, ColumnTypeLabelValue)
	bloomCol := sectionColumn(sec, ColumnTypeBloomFilter)

	bucketPredicate, err := shardBucketPredicate(sec, bucketRange)
	if err != nil {
		return nil, err
	}

	streamColumns := streamScanProjectedColumns
	if projectShardBucketSpans {
		streamColumns = slices.Concat(streamScanProjectedColumns, shardBucketSpanProjectedColumns)
	}

	// Only the MatchLabels and LabelStreams readers prune, because they select streams. Bloom
	// rows have no bucket range, and the label-name reader only feeds section admission.
	withBucketRange := func(p Predicate) Predicate {
		if bucketPredicate == nil {
			return p
		}
		return AndPredicate{Left: p, Right: bucketPredicate}
	}

	if len(matchers) > 0 && kindCol != nil && nameCol != nil && valueCol != nil {
		readers.MatchLabels = newScannerReader(sec, streamColumns, withBucketRange(matchLabelsPredicate(kindCol, nameCol, valueCol, matchers)), labelStats)
		readers.matchers = matchers
		readers.matcherIndexesByName = compiledMatchersByName(matchers)
	}
	if len(filters) > 0 && kindCol != nil && nameCol != nil {
		readers.LabelStreams = newScannerReader(sec, streamColumns, withBucketRange(labelNamesPredicate(kindCol, nameCol, compiledMatchersByName(filters))), labelStats)
	}

	equal := equalNonEmptyPredicates(predicates)
	if err := validateMatcherNames(equal); err != nil {
		return nil, err
	}
	if len(predicates) > 0 && kindCol != nil && nameCol != nil {
		readers.LabelNames = newScannerReader(sec, nameScanProjectedColumns, matcherLabelNamesPredicate(kindCol, nameCol, predicates), readers.labelNamesStats)
		if len(equal) > 0 && bloomCol != nil {
			switch readers.bloomMode {
			case BloomReadEager:
				readers.BloomMatches = newScannerReader(sec, nameScanProjectedColumns, bloomMatchPredicate(kindCol, nameCol, bloomCol, equal), bloomStats)
				readers.bloomPredicates = matchersByName(equal)
			case BloomReadLazy:
				columns, err := lazyBloomColumns(sec)
				if err != nil {
					return nil, err
				}
				readers.BloomMatches = NewReader(ReaderOptions{
					ProjectedColumns: columns,
					Predicates:       []Predicate{bloomNamePredicate(kindCol, nameCol, equal)},
					StatsTracker:     bloomStats,
					LazyPages:        true,
				})
				readers.bloomPredicates = matchersByName(equal)
			}
		}
	}

	return readers, nil
}

// newScannerReader returns a Reader of sec that projects the columns of the
// given types. It skips a type that sec lacks.
func newScannerReader(sec *Section, projected []ColumnType, pred Predicate, statsTracker dataset.RowReaderStatsTracker) *Reader {
	columns := make([]*Column, 0, len(projected))
	for _, columnType := range projected {
		if col := sectionColumn(sec, columnType); col != nil {
			columns = append(columns, col)
		}
	}
	return NewReader(ReaderOptions{
		ProjectedColumns: columns,
		Predicates:       []Predicate{pred},
		StatsTracker:     statsTracker,
	})
}

// shardBucketPredicate keeps the label rows whose [min, max] bucket range
// overlaps r. The package has only strict comparisons, and buckets are
// integers. So the predicate writes min <= r.To as min < r.To+1 and
// max >= r.From as max > r.From-1. The sums use int64, so r.To+1 cannot
// overflow and r.From-1 cannot wrap below zero.
//
// It returns a nil predicate when r is nil. It also returns one when sec holds
// no label row, because there is nothing to prune.
//
// It returns an error when From exceeds To, or when a label row has no
// bucket range.
func shardBucketPredicate(sec *Section, r *ShardBucketRange) (Predicate, error) {
	if r == nil {
		return nil, nil
	}
	if r.From > r.To {
		return nil, fmt.Errorf("invalid shard bucket range [%d, %d]", r.From, r.To)
	}

	// Only label rows have a label value, so the label value count is the label row count. A
	// section with only bloom rows has none, and nothing to prune.
	//
	// To guarantee consistency, we ensure that every postings row has both the min and max shard
	// bucket. If any of these values is null, then max would sort below every value, so the
	// predicate would silently drop that row.
	var labelRows uint64
	if col := sectionColumn(sec, ColumnTypeLabelValue); col != nil {
		labelRows = col.inner.Metadata().ValuesCount
	}
	if labelRows == 0 {
		return nil, nil
	}

	minCol, err := sectionColumnWithRowsCheck(sec, ColumnTypeMinShardBucket, labelRows)
	if err != nil {
		return nil, fmt.Errorf("prune by shard bucket range: %w", err)
	}
	maxCol, err := sectionColumnWithRowsCheck(sec, ColumnTypeMaxShardBucket, labelRows)
	if err != nil {
		return nil, fmt.Errorf("prune by shard bucket range: %w", err)
	}

	return AndPredicate{
		Left:  LessThanPredicate{Column: minCol, Value: dataset.Int64Value(int64(r.To) + 1)},
		Right: GreaterThanPredicate{Column: maxCol, Value: dataset.Int64Value(int64(r.From) - 1)},
	}, nil
}

func compiledMatchersByName(cms []CompiledMatcher) map[string][]int {
	byName := make(map[string][]int, len(cms))
	for i, cm := range cms {
		byName[cm.matcher.Name] = append(byName[cm.matcher.Name], i)
	}
	return byName
}

// equalNonEmptyPredicates returns the equality predicates that a bloom can test.
// It skips an equality with an empty value, because that predicate matches the
// lines that lack the label, and no bloom holds those lines.
func equalNonEmptyPredicates(predicates []*labels.Matcher) []*labels.Matcher {
	var out []*labels.Matcher
	for _, m := range predicates {
		if m.Type == labels.MatchEqual && m.Value != "" {
			out = append(out, m)
		}
	}
	return out
}

// matchersByName returns the matchers by name. A matcher replaces an earlier
// matcher with the same name.
func matchersByName(matchers []*labels.Matcher) map[string]*labels.Matcher {
	byName := make(map[string]*labels.Matcher, len(matchers))
	for _, m := range matchers {
		byName[m.Name] = m
	}
	return byName
}

func validateMatcherNames(matchers []*labels.Matcher) error {
	byName := make(map[string]*labels.Matcher, len(matchers))
	for _, matcher := range matchers {
		if existing, duplicate := byName[matcher.Name]; duplicate {
			return fmt.Errorf("duplicate equal-predicate name %q (%q, %q); PredicateBloomHits assumes distinct names",
				matcher.Name, existing.Value, matcher.Value)
		}
		byName[matcher.Name] = matcher
	}
	return nil
}

// Open opens all configured readers.
func (r *ScannerReaders) Open(ctx context.Context) error {
	for _, reader := range r.all() {
		if reader == nil {
			continue
		}

		start := time.Now()
		if err := reader.Open(ctx); err != nil {
			_ = r.Close()
			return err
		}
		if reader == r.BloomMatches {
			r.bloomOpenDuration = time.Since(start)
		}
	}
	return nil
}

// BloomOpenDuration returns how long [ScannerReaders.Open] took to open the bloom reader. It
// is zero when there is no bloom reader, or before Open.
//
// An eager bloom reader downloads its pages when it opens, so the duration includes the
// download.
func (r *ScannerReaders) BloomOpenDuration() time.Duration { return r.bloomOpenDuration }

// Close closes all configured readers.
func (r *ScannerReaders) Close() error {
	var errs []error
	for _, reader := range r.all() {
		if reader != nil {
			errs = append(errs, reader.Close())
		}
	}
	return errors.Join(errs...)
}

func (r *ScannerReaders) all() []*Reader {
	return []*Reader{r.MatchLabels, r.LabelStreams, r.BloomMatches, r.LabelNames}
}

// Scanner scans one postings Section using readers opened by its caller.
type Scanner struct {
	sec     *Section
	readers *ScannerReaders
}

// NewScanner returns a Scanner bound to sec and readers.
func NewScanner(sec *Section, readers *ScannerReaders) *Scanner {
	return &Scanner{sec: sec, readers: readers}
}

// SectionRef returns the reference of the postings section that the Scanner scans. See
// [Section.Ref].
func (s *Scanner) SectionRef() SectionRef { return s.sec.Ref() }

// Close closes the scanner's readers.
func (s *Scanner) Close() error {
	if s.readers == nil {
		return nil
	}
	return s.readers.Close()
}

// ForEachMatchingLabelRow calls fn for each label row of the section whose name
// and value satisfy a matcher that [NewScannerReaders] received. fn gets the
// position of that matcher in the matchers argument. A row that satisfies
// several matchers reaches fn once for each of them.
//
// If fn returns an error, the scan stops and the method returns that error.
//
// The memory of the scan does not depend on the number of rows.
//
// The method returns nil when the section lacks the columns of a label row. It
// returns an error when the readers have no matcher reader, which happens when
// [NewScannerReaders] received no matcher. It also returns an error when the
// readers hold a matcher reader but no matchers.
func (s *Scanner) ForEachMatchingLabelRow(ctx context.Context, fn func(row LabelRow, matcherIndex int) error) error {
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	valueCol := sectionColumn(s.sec, ColumnTypeLabelValue)
	if kindCol == nil || nameCol == nil || valueCol == nil {
		return nil
	}
	if s.readers == nil || s.readers.MatchLabels == nil {
		return errors.New("match labels reader not provided")
	}
	// NewScannerReaders never builds a matcher reader without matchers. This check catches a
	// ScannerReaders that was built by hand.
	if len(s.readers.matchers) == 0 {
		return errors.New("match labels reader has no matchers")
	}

	// The reader scans the OR of the matchers, so a row can satisfy the name of a matcher and fail
	// its value. Matches filters those rows out. The scan passes each row to fn and keeps none.
	return s.eachRow(ctx, s.readers.MatchLabels, func(row Row) error {
		for _, i := range s.readers.matcherIndexesByName[row.ColumnName] {
			if s.readers.matchers[i].matcher.Matches(row.LabelValue) {
				if err := fn(row.LabelRow(), i); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// matchLabelsPredicate folds cms into kind=Label AND OR-of per matcher
// (name=cm.Name AND cm.valuePredicate).
func matchLabelsPredicate(kindCol, nameCol, valueCol *Column, cms []CompiledMatcher) Predicate {
	var branches Predicate
	for _, cm := range cms {
		branch := AndPredicate{
			Left:  EqualPredicate{Column: nameCol, Value: dataset.BinaryValue([]byte(cm.matcher.Name))},
			Right: cm.valuePredicate(valueCol),
		}
		if branches == nil {
			branches = branch
			continue
		}
		branches = OrPredicate{Left: branches, Right: branch}
	}
	return AndPredicate{
		Left:  EqualPredicate{Column: kindCol, Value: dataset.Int64Value(int64(KindLabel))},
		Right: branches,
	}
}

// ForEachLabelRow calls fn for each label row of the section that has the label
// name of a filter that [NewScannerReaders] received, whatever the label value.
// A row reaches fn once, even when several filters have its name.
//
// If fn returns an error, the scan stops and the method returns that error.
//
// The memory of the scan does not depend on the number of rows.
//
// The method returns nil when the section lacks the columns of a label row. It
// returns an error when the readers have no filter reader, which happens when
// [NewScannerReaders] received no filter.
func (s *Scanner) ForEachLabelRow(ctx context.Context, fn func(LabelRow) error) error {
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	if kindCol == nil || nameCol == nil {
		return nil
	}
	if s.readers == nil || s.readers.LabelStreams == nil {
		return errors.New("label streams reader not provided")
	}

	// The reader reads only the rows with the name of a filter. The scan passes each row to fn and
	// keeps none.
	return s.eachRow(ctx, s.readers.LabelStreams, func(row Row) error {
		return fn(row.LabelRow())
	})
}

// labelNamesPredicate selects KindLabel rows whose name is any of the matcher
// names. names is the matcher-by-name index; its keys are the distinct names.
func labelNamesPredicate(kindCol, nameCol *Column, names map[string][]int) Predicate {
	values := make([]dataset.Value, 0, len(names))
	for name := range names {
		values = append(values, dataset.BinaryValue([]byte(name)))
	}
	return AndPredicate{
		Left:  EqualPredicate{Column: kindCol, Value: dataset.Int64Value(int64(KindLabel))},
		Right: InPredicate{Column: nameCol, Values: values},
	}
}

func (s *Scanner) eachRow(ctx context.Context, reader *Reader, fn func(Row) error) error {
	if reader == nil {
		return nil
	}
	rr := NewRowReader(ctx, reader)
	for rr.Next() {
		row := rr.At()
		if len(row.StreamIDBitmap) == 0 {
			continue
		}
		if err := fn(row); err != nil {
			return err
		}
	}
	return rr.Err()
}

func refOf(row Row) SectionRef {
	return SectionRef{ObjectPath: row.ObjectPath, SectionIndex: row.SectionIndex}
}

// PredicateBloomHits reads the postings section against the equality predicates
// that [NewScannerReaders] received. It returns, for each logs section, the
// (name,value) pairs that hit a bloom.
//
// The result is nil when the postings section has no bloom, kind or name
// column. PredicateBloomHits returns an error when the readers have no bloom
// reader, which happens when [NewScannerReaders] received no equality
// predicate with a non-empty value.
func (s *Scanner) PredicateBloomHits(ctx context.Context) (map[SectionRef]map[PredicateValue]struct{}, error) {
	result, err := s.ScanBloomHits(ctx)
	if err != nil {
		return nil, err
	}
	return result.Hits, nil
}

// BloomHitsResult is the result of [Scanner.ScanBloomHits].
type BloomHitsResult struct {
	// Hits maps each logs section to the (name, value) pairs whose bloom filter may hold the value.
	// It is nil when the postings section has no bloom, kind or name column.
	Hits map[SectionRef]map[PredicateValue]struct{}

	// RowNames maps each logs section to the predicate names that have a bloom row in it. A row
	// counts whatever the result of the test. Only a [BloomReadLazy] scan sets it. An eager scan
	// never sees the rows that the test rejects.
	RowNames map[SectionRef]map[string]struct{}

	// RowsRead is the number of bloom rows of the predicate names that the scan read. A logs
	// section can have several rows for one name, so it can exceed the count of RowNames. Only a
	// [BloomReadLazy] scan counts the rows. An eager scan counts none.
	RowsRead int64

	// FilterBytes is the total marshaled size of the filters of those rows. MaxFilterBytes is the
	// size of the largest one.
	FilterBytes, MaxFilterBytes int64
}

// ScanBloomHits does the scan of [Scanner.PredicateBloomHits] and also reports the bloom rows that
// a lazy scan read.
//
// In the lazy mode the reader returns every row of the predicate names, and this function tests the
// filters. In the eager mode the reader returns only the rows whose filter may hold the value.
func (s *Scanner) ScanBloomHits(ctx context.Context) (BloomHitsResult, error) {
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	bloomCol := sectionColumn(s.sec, ColumnTypeBloomFilter)
	if kindCol == nil || nameCol == nil || bloomCol == nil {
		return BloomHitsResult{}, nil
	}
	if s.readers == nil || s.readers.BloomMatches == nil {
		return BloomHitsResult{}, errors.New("predicate bloom hits reader not provided")
	}

	var (
		result = BloomHitsResult{Hits: make(map[SectionRef]map[PredicateValue]struct{})}
		lazy   = s.readers.bloomMode == BloomReadLazy
		values = make(map[string][]byte, len(s.readers.bloomPredicates))
	)
	if lazy {
		result.RowNames = make(map[SectionRef]map[string]struct{})
		for name, p := range s.readers.bloomPredicates {
			values[name] = []byte(p.Value)
		}
	}

	br := NewRowReader(ctx, s.readers.BloomMatches)
	for br.Next() {
		row := br.At()
		p, ok := s.readers.bloomPredicates[row.ColumnName]
		if !ok {
			return BloomHitsResult{}, fmt.Errorf("predicate bloom hits: no predicate for column %q", row.ColumnName)
		}
		ref := refOf(row)

		if lazy {
			names := result.RowNames[ref]
			if names == nil {
				names = make(map[string]struct{})
				result.RowNames[ref] = names
			}
			names[p.Name] = struct{}{}

			size := int64(len(row.BloomFilter))
			result.RowsRead++
			result.FilterBytes += size
			result.MaxFilterBytes = max(result.MaxFilterBytes, size)

			if !bloomFilterContains(row.BloomFilter, values[p.Name]) {
				continue
			}
		}

		vals := result.Hits[ref]
		if vals == nil {
			vals = make(map[PredicateValue]struct{})
			result.Hits[ref] = vals
		}
		vals[PredicateValue{Name: p.Name, Value: p.Value}] = struct{}{}
	}
	if err := br.Err(); err != nil {
		return BloomHitsResult{}, err
	}
	return result, nil
}

// bloomMatchPredicate folds matchers into a single OR of per-matcher
// (kind=Bloom AND name=p.Name AND bloom~p.Value) branches. Returns nil when
// there are no matchers.
func bloomMatchPredicate(kindCol, nameCol, bloomCol *Column, matchers []*labels.Matcher) Predicate {
	var pred Predicate
	for _, p := range matchers {
		branch := AndPredicate{
			Left: AndPredicate{
				Left:  EqualPredicate{Column: kindCol, Value: dataset.Int64Value(int64(KindBloom))},
				Right: EqualPredicate{Column: nameCol, Value: dataset.BinaryValue([]byte(p.Name))},
			},
			Right: BloomMatchPredicate{Column: bloomCol, Value: []byte(p.Value)},
		}
		if pred == nil {
			pred = branch
			continue
		}
		pred = OrPredicate{Left: pred, Right: branch}
	}
	return pred
}

// PredicateLabelNameHits reads the postings section once. It returns, for each
// logs section, the predicate names that have a label row there. A name in the
// result is a stream label of at least one stream of that logs section.
//
// The predicate names are the ones that [NewScannerReaders] received. They can
// be of any matcher type. The result is nil when the postings section has no
// kind or name column. PredicateLabelNameHits returns an error when the readers
// have no label name reader, which happens when [NewScannerReaders] received no
// predicate.
func (s *Scanner) PredicateLabelNameHits(ctx context.Context) (map[SectionRef]map[string]struct{}, error) {
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	if kindCol == nil || nameCol == nil {
		return nil, nil
	}
	if s.readers == nil || s.readers.LabelNames == nil {
		return nil, errors.New("predicate label name hits reader not provided")
	}

	lr := NewRowReader(ctx, s.readers.LabelNames)

	hits := make(map[SectionRef]map[string]struct{})
	for lr.Next() {
		row := lr.At()
		ref := refOf(row)
		set := hits[ref]
		if set == nil {
			set = make(map[string]struct{})
			hits[ref] = set
		}
		set[row.ColumnName] = struct{}{}
	}
	return hits, lr.Err()
}

func matcherLabelNamesPredicate(kindCol, nameCol *Column, matchers []*labels.Matcher) Predicate {
	names := make([]dataset.Value, 0, len(matchers))
	wanted := make(map[string]struct{}, len(matchers))
	for _, matcher := range matchers {
		if _, ok := wanted[matcher.Name]; ok {
			continue
		}
		wanted[matcher.Name] = struct{}{}
		names = append(names, dataset.BinaryValue([]byte(matcher.Name)))
	}
	return AndPredicate{
		Left:  EqualPredicate{Column: kindCol, Value: dataset.Int64Value(int64(KindLabel))},
		Right: InPredicate{Column: nameCol, Values: names},
	}
}

// ValidateShardBucketSpans returns an error when sec has label rows and a span column is invalid. A
// span column is invalid when it is missing. It is also invalid when it does not hold one value for
// each label row. The function does not check the span values. A section with no label row passes.
func ValidateShardBucketSpans(sec *Section) error {
	col := sectionColumn(sec, ColumnTypeLabelValue)
	if col == nil {
		return nil
	}
	labelRows := col.inner.Metadata().ValuesCount
	if labelRows == 0 {
		return nil
	}
	for _, ct := range []ColumnType{ColumnTypeMinShardBucket, ColumnTypeMaxShardBucket} {
		if _, err := sectionColumnWithRowsCheck(sec, ct, labelRows); err != nil {
			return fmt.Errorf("validate shard bucket spans: %w", err)
		}
	}
	return nil
}

// sectionColumn returns the section's column of the given type, or nil if absent.
func sectionColumn(sec *Section, ct ColumnType) *Column {
	for _, c := range sec.Columns() {
		if c.Type == ct {
			return c
		}
	}
	return nil
}

// sectionColumnWithRowsCheck returns the section's column of the given type. It
// returns an error when the section lacks the column. It also returns an error
// when the column does not hold a value for exactly the given number of rows. A
// NULL is not a value.
func sectionColumnWithRowsCheck(sec *Section, ct ColumnType, rows uint64) (*Column, error) {
	col := sectionColumn(sec, ct)
	if col == nil {
		return nil, fmt.Errorf("postings section has no %s column", ct)
	}
	if values := col.inner.Metadata().ValuesCount; values != rows {
		return nil, fmt.Errorf("postings section %s column holds %d values for %d rows", ct, values, rows)
	}
	return col, nil
}
