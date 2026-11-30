package postings

import (
	"context"
	"errors"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow/scalar"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
)

// LabelRow is a label posting row that a scan attributed to one matcher.
type LabelRow struct {
	// Section is the logs section that the row describes.
	Section SectionRef

	// MatcherIndex is the position, in the compiled matchers that the caller passed to the scan,
	// of the matcher that the row was attributed to.
	MatcherIndex int

	// Matches reports whether the label value of the row satisfies the matcher.
	// [Scanner.MatchLabelRows] only passes rows that match. [Scanner.LabelNameRows] also passes
	// the rows of the other values of the name.
	Matches bool

	// StreamIDBitmap has bit i set for stream i of the logs section. The rows that one scan makes
	// from the same postings row share the slice, so the caller must not modify it.
	StreamIDBitmap []byte

	// MinNS and MaxNS bound the timestamps of the records that the row indexes, in Unix
	// nanoseconds.
	MinNS, MaxNS int64

	// MinShardBucket and MaxShardBucket bound the shard buckets of the streams of the row. A section
	// without the shard bucket columns reports zero for both. Call [CheckShardBucketSpans] on the
	// section before relying on them.
	MinShardBucket, MaxShardBucket uint32
}

// ScannerReaders contains the readers used by a [Scanner].
type ScannerReaders struct {
	MatchLabels  *Reader
	LabelStreams *Reader
	BloomMatches *Reader
	LabelNames   *Reader
}

// ShardBucketRange is an inclusive range of shard buckets. From must not
// exceed To.
type ShardBucketRange struct {
	From, To uint32
}

// NewScannerReaders creates the readers needed to scan sec. The returned
// readers must be opened before they are passed to [NewScanner].
//
// predicates may be of any matcher type. Bloom lookups use only the equality
// predicates, and their names must be distinct. The stream label lookup uses
// every predicate name.
//
// A non-nil bucketRange limits the matcher and filter readers to the label
// rows whose bucket range overlaps it.
//
// A scan with these readers keeps every matching stream inside the range. It
// can also return streams outside the range, for two reasons:
//
//  1. A row whose bucket range overlaps the range can hold streams outside it.
//  2. A filter such as env!="dev" also matches a stream that lacks the label.
//     If the range skips the row env="dev", the streams of that row look like
//     they lack env. They pass the filter, and they lie outside the range.
//
// NewScannerReaders returns an error when From exceeds To, or when a label row
// of sec has no bucket range.
func NewScannerReaders(
	sec *Section,
	matchers []CompiledMatcher,
	filters []CompiledMatcher,
	predicates []*labels.Matcher,
	labelStats dataset.RowReaderStatsTracker,
	bloomStats dataset.RowReaderStatsTracker,
	bucketRange *ShardBucketRange,
) (*ScannerReaders, error) {
	readers := &ScannerReaders{}

	kindCol := sectionColumn(sec, ColumnTypeKind)
	nameCol := sectionColumn(sec, ColumnTypeColumnName)
	valueCol := sectionColumn(sec, ColumnTypeLabelValue)
	bloomCol := sectionColumn(sec, ColumnTypeBloomFilter)

	bucketPredicate, err := shardBucketPredicate(sec, bucketRange)
	if err != nil {
		return nil, err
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
		readers.MatchLabels = newScannerReader(sec, withBucketRange(matchLabelsPredicate(kindCol, nameCol, valueCol, matchers)), labelStats)
	}
	if len(filters) > 0 && kindCol != nil && nameCol != nil {
		readers.LabelStreams = newScannerReader(sec, withBucketRange(labelNamesPredicate(kindCol, nameCol, compiledMatchersByName(filters))), labelStats)
	}

	equal := equalPredicates(predicates)
	if err := validateMatcherNames(equal); err != nil {
		return nil, err
	}
	if len(predicates) > 0 && kindCol != nil && nameCol != nil {
		readers.LabelNames = newScannerReader(sec, matcherLabelNamesPredicate(kindCol, nameCol, predicates), nil)
		if len(equal) > 0 && bloomCol != nil {
			readers.BloomMatches = newScannerReader(sec, bloomMatchPredicate(kindCol, nameCol, bloomCol, equal), bloomStats)
		}
	}

	return readers, nil
}

func newScannerReader(sec *Section, pred Predicate, statsTracker dataset.RowReaderStatsTracker) *Reader {
	return NewReader(ReaderOptions{
		Columns:      sec.Columns(),
		Predicates:   []Predicate{pred},
		StatsTracker: statsTracker,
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
		Left:  LessThanPredicate{Column: minCol, Value: scalar.NewInt64Scalar(int64(r.To) + 1)},
		Right: GreaterThanPredicate{Column: maxCol, Value: scalar.NewInt64Scalar(int64(r.From) - 1)},
	}, nil
}

// CheckShardBucketSpans returns an error when a label row of sec has no shard bucket span. The
// rows of such a section report no usable [LabelRow.MinShardBucket] and [LabelRow.MaxShardBucket].
// A section with no label row passes.
func CheckShardBucketSpans(sec *Section) error {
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
			return fmt.Errorf("check shard bucket spans: %w", err)
		}
	}
	return nil
}

func compiledMatchersByName(cms []CompiledMatcher) map[string][]int {
	byName := make(map[string][]int, len(cms))
	for i, cm := range cms {
		byName[cm.matcher.Name] = append(byName[cm.matcher.Name], i)
	}
	return byName
}

func equalPredicates(predicates []*labels.Matcher) []*labels.Matcher {
	var out []*labels.Matcher
	for _, m := range predicates {
		if m.Type == labels.MatchEqual {
			out = append(out, m)
		}
	}
	return out
}

func validateMatcherNames(matchers []*labels.Matcher) error {
	byName := make(map[string]*labels.Matcher, len(matchers))
	for _, matcher := range matchers {
		if existing, duplicate := byName[matcher.Name]; duplicate {
			return fmt.Errorf("duplicate equal-predicate name %q (%q, %q); MatcherHits assumes distinct names",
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
		if err := reader.Open(ctx); err != nil {
			_ = r.Close()
			return err
		}
	}
	return nil
}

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

// Close closes the scanner's readers.
func (s *Scanner) Close() error {
	if s.readers == nil {
		return nil
	}
	return s.readers.Close()
}

// MatchLabelRows calls fn for each label row of the section whose name and
// value satisfy a matcher of cms. A row that satisfies several matchers reaches
// fn once for each of them.
//
// The memory of the scan does not depend on the number of rows. It does not
// call fn when cms is empty or when the section lacks the columns of a label
// row.
func (s *Scanner) MatchLabelRows(ctx context.Context, cms []CompiledMatcher, fn func(LabelRow)) error {
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	valueCol := sectionColumn(s.sec, ColumnTypeLabelValue)
	if kindCol == nil || nameCol == nil || valueCol == nil {
		return nil
	}
	if len(cms) == 0 {
		return nil
	}
	if s.readers == nil || s.readers.MatchLabels == nil {
		return errors.New("match labels reader not provided")
	}

	// The reader scans the OR of the matchers, so a row can satisfy the name of a matcher and fail
	// its value. Matches filters those rows out. The scan passes each row to fn and keeps none.
	byName := compiledMatchersByName(cms)
	return s.eachRow(ctx, s.readers.MatchLabels, func(row Row) {
		for _, i := range byName[row.ColumnName] {
			if cms[i].matcher.Matches(row.LabelValue) {
				fn(labelRowOf(row, i, true))
			}
		}
	})
}

// matchLabelsPredicate folds cms into kind=Label AND OR-of per matcher
// (name=cm.Name AND cm.valuePredicate).
func matchLabelsPredicate(kindCol, nameCol, valueCol *Column, cms []CompiledMatcher) Predicate {
	var branches Predicate
	for _, cm := range cms {
		branch := AndPredicate{
			Left:  EqualPredicate{Column: nameCol, Value: scalar.NewStringScalar(cm.matcher.Name)},
			Right: cm.valuePredicate(valueCol),
		}
		if branches == nil {
			branches = branch
			continue
		}
		branches = OrPredicate{Left: branches, Right: branch}
	}
	return AndPredicate{
		Left:  EqualPredicate{Column: kindCol, Value: scalar.NewInt64Scalar(int64(KindLabel))},
		Right: branches,
	}
}

// LabelNameRows calls fn for each label row of the section whose name is the
// name of a matcher of cms, whatever their value. A row reaches fn once for each
// matcher with its name. Matches tells whether the value satisfies that matcher.
//
// The memory of the scan does not depend on the number of rows. It does not
// call fn when cms is empty or when the section lacks the columns of a label
// row.
func (s *Scanner) LabelNameRows(ctx context.Context, cms []CompiledMatcher, fn func(LabelRow)) error {
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	if kindCol == nil || nameCol == nil {
		return nil
	}
	if len(cms) == 0 {
		return nil
	}
	if s.readers == nil || s.readers.LabelStreams == nil {
		return errors.New("label streams reader not provided")
	}

	// The reader selects the rows by name only, so every value of the name reaches fn. The scan
	// passes each row to fn and keeps none.
	byName := compiledMatchersByName(cms)
	return s.eachRow(ctx, s.readers.LabelStreams, func(row Row) {
		for _, i := range byName[row.ColumnName] {
			fn(labelRowOf(row, i, cms[i].matcher.Matches(row.LabelValue)))
		}
	})
}

func labelRowOf(row Row, matcher int, matches bool) LabelRow {
	return LabelRow{
		Section:        refOf(row),
		MatcherIndex:   matcher,
		Matches:        matches,
		StreamIDBitmap: row.StreamIDBitmap,
		MinNS:          row.MinTimestamp,
		MaxNS:          row.MaxTimestamp,

		MinShardBucket: row.MinShardBucket,
		MaxShardBucket: row.MaxShardBucket,
	}
}

// labelNamesPredicate selects KindLabel rows whose name is any of the matcher
// names. names is the matcher-by-name index; its keys are the distinct names.
func labelNamesPredicate(kindCol, nameCol *Column, names map[string][]int) Predicate {
	values := make([]scalar.Scalar, 0, len(names))
	for name := range names {
		values = append(values, scalar.NewStringScalar(name))
	}
	return AndPredicate{
		Left:  EqualPredicate{Column: kindCol, Value: scalar.NewInt64Scalar(int64(KindLabel))},
		Right: InPredicate{Column: nameCol, Values: values},
	}
}

func (s *Scanner) eachRow(ctx context.Context, reader *Reader, fn func(Row)) error {
	if reader == nil {
		return nil
	}
	rr := NewRowReader(ctx, reader)
	for rr.Next() {
		row := rr.At()
		if len(row.StreamIDBitmap) == 0 {
			continue
		}
		fn(row)
	}
	return rr.Err()
}

func refOf(row Row) SectionRef {
	return SectionRef{ObjectPath: row.ObjectPath, SectionIndex: row.SectionIndex}
}

// MatcherHits scans the section against [predicates]. The first return is the
// per-section (name,value) bloom hits of the equality predicates. The second is
// the per-section set of predicate names, of any matcher type, that occur as a
// stream label. Returns nil maps when the section lacks the kind or name column.
// A section without a bloom column has no bloom hits but still reports stream
// label names.
func (s *Scanner) MatcherHits(ctx context.Context, predicates []*labels.Matcher) (map[SectionRef]map[PredicateValue]struct{}, map[SectionRef]map[string]struct{}, error) {
	if len(predicates) == 0 {
		return nil, nil, nil
	}

	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	bloomCol := sectionColumn(s.sec, ColumnTypeBloomFilter)
	if kindCol == nil || nameCol == nil {
		return nil, nil, nil
	}
	if s.readers == nil || s.readers.LabelNames == nil {
		return nil, nil, errors.New("matcher hits readers not provided")
	}

	// Bloom lookups use only equality predicates, and their names are distinct.
	// The scanner readers check this when they are created. Other predicate types
	// are skipped here.
	byName := make(map[string]*labels.Matcher, len(predicates))
	for _, p := range predicates {
		if p.Type == labels.MatchEqual {
			byName[p.Name] = p
		}
	}
	if len(byName) > 0 && bloomCol != nil && s.readers.BloomMatches == nil {
		return nil, nil, errors.New("matcher hits bloom reader not provided")
	}

	matched := make(map[SectionRef]map[PredicateValue]struct{})
	if s.readers.BloomMatches != nil {
		br := NewRowReader(ctx, s.readers.BloomMatches)
		for br.Next() {
			row := br.At()
			p := byName[row.ColumnName]
			if p == nil {
				continue
			}
			ref := refOf(row)
			pv := PredicateValue{Name: p.Name, Value: p.Value}
			vals := matched[ref]
			if vals == nil {
				vals = make(map[PredicateValue]struct{})
				matched[ref] = vals
			}
			vals[pv] = struct{}{}
		}
		if err := br.Err(); err != nil {
			return nil, nil, err
		}
	}

	// matchers are predicates from outside the stream selector, so a name may
	// resolve to either a stream label or a parsed/metadata label. Report which
	// ones occur as stream labels here so the caller can resolve the collision.
	matchersInLabelNames, err := s.labelNameHits(ctx)
	if err != nil {
		return nil, nil, err
	}
	return matched, matchersInLabelNames, nil
}

// bloomMatchPredicate folds matchers into a single OR of per-matcher
// (kind=Bloom AND name=p.Name AND bloom~p.Value) branches. Returns nil when
// there are no matchers.
func bloomMatchPredicate(kindCol, nameCol, bloomCol *Column, matchers []*labels.Matcher) Predicate {
	var pred Predicate
	for _, p := range matchers {
		branch := AndPredicate{
			Left: AndPredicate{
				Left:  EqualPredicate{Column: kindCol, Value: scalar.NewInt64Scalar(int64(KindBloom))},
				Right: EqualPredicate{Column: nameCol, Value: scalar.NewStringScalar(p.Name)},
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

// labelNameHits scans the section once for all matcher names (kind=Label AND
// name IN names), returning per section the matcher names that appear as a
// stream label there.
func (s *Scanner) labelNameHits(ctx context.Context) (map[SectionRef]map[string]struct{}, error) {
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
	names := make([]scalar.Scalar, 0, len(matchers))
	wanted := make(map[string]struct{}, len(matchers))
	for _, matcher := range matchers {
		if _, ok := wanted[matcher.Name]; ok {
			continue
		}
		wanted[matcher.Name] = struct{}{}
		names = append(names, scalar.NewStringScalar(matcher.Name))
	}
	return AndPredicate{
		Left:  EqualPredicate{Column: kindCol, Value: scalar.NewInt64Scalar(int64(KindLabel))},
		Right: InPredicate{Column: nameCol, Values: names},
	}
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
