package postings

import (
	"context"
	"errors"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow/scalar"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/compute"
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
	// streamScanProjectedColumns are the columns that [Scanner.MatchLabels] and
	// [Scanner.LabelStreams] read. They hold the logs section of the row and the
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

	// nameScanProjectedColumns are the columns that [Scanner.PredicateBloomHits]
	// and [Scanner.PredicateLabelNameHits] read. They hold the logs section of
	// the row and the column name.
	nameScanProjectedColumns = []ColumnType{
		ColumnTypeObjectPath,
		ColumnTypeSectionIndex,
		ColumnTypeColumnName,
	}
)

// MatchedStreams is one logs section's result from a name and value scan.
type MatchedStreams struct {
	Matched      *memory.Bitmap
	MinNS, MaxNS int64
	Has          bool
}

// LabelStreams is one logs section's result from the name-only scan.
type LabelStreams struct {
	Present      *memory.Bitmap
	Matched      *memory.Bitmap
	MinNS, MaxNS int64
	Has          bool
}

// ScannerReaders contains the readers used by a [Scanner].
//
// Each reader projects only the columns that its [Scanner] method reads. A
// caller that reads a reader directly gets no data for the other columns.
type ScannerReaders struct {
	MatchLabels  *Reader
	LabelStreams *Reader
	BloomMatches *Reader
	LabelNames   *Reader

	// bloomPredicates holds the equality predicates that BloomMatches reads,
	// by name. [Scanner.PredicateBloomHits] needs them to tell which predicate
	// a bloom row matched.
	bloomPredicates map[string]*labels.Matcher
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
// predicates with a non-empty value, and their names must be distinct. The
// stream label lookup uses every predicate name.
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
		readers.MatchLabels = newScannerReader(sec, streamScanProjectedColumns, withBucketRange(matchLabelsPredicate(kindCol, nameCol, valueCol, matchers)), labelStats)
	}
	if len(filters) > 0 && kindCol != nil && nameCol != nil {
		readers.LabelStreams = newScannerReader(sec, streamScanProjectedColumns, withBucketRange(labelNamesPredicate(kindCol, nameCol, compiledMatchersByName(filters))), labelStats)
	}

	equal := equalNonEmptyPredicates(predicates)
	if err := validateMatcherNames(equal); err != nil {
		return nil, err
	}
	if len(predicates) > 0 && kindCol != nil && nameCol != nil {
		readers.LabelNames = newScannerReader(sec, nameScanProjectedColumns, matcherLabelNamesPredicate(kindCol, nameCol, predicates), nil)
		if len(equal) > 0 && bloomCol != nil {
			readers.BloomMatches = newScannerReader(sec, nameScanProjectedColumns, bloomMatchPredicate(kindCol, nameCol, bloomCol, equal), bloomStats)
			readers.bloomPredicates = matchersByName(equal)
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
		Left:  LessThanPredicate{Column: minCol, Value: scalar.NewInt64Scalar(int64(r.To) + 1)},
		Right: GreaterThanPredicate{Column: maxCol, Value: scalar.NewInt64Scalar(int64(r.From) - 1)},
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

// MatchLabels scans the section once for all cms (kind=Label AND OR-of per
// matcher (name=cm.Name AND cm.valuePredicate)), attributing each row back to
// every matcher it satisfies. Returns, per logs section, one MatchedStreams per
// input matcher (indexed positionally), so the caller can intersect across
// matchers. Returns nil when the section lacks the required columns or cms is
// empty.
//
// The Matched bitmaps in the result are allocated from alloc (a nil alloc uses
// Go's built-in allocation). They outlive the scan, so the caller must not
// reclaim alloc while the returned map is in use.
func (s *Scanner) MatchLabels(ctx context.Context, alloc *memory.Allocator, cms []CompiledMatcher) (map[SectionRef][]MatchedStreams, error) {
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	valueCol := sectionColumn(s.sec, ColumnTypeLabelValue)
	if kindCol == nil || nameCol == nil || valueCol == nil {
		return nil, nil
	}
	if len(cms) == 0 {
		return nil, nil
	}
	if s.readers == nil || s.readers.MatchLabels == nil {
		return nil, errors.New("match labels reader not provided")
	}

	byName := make(map[string][]int, len(cms))
	for i, cm := range cms {
		n := cm.matcher.Name
		byName[n] = append(byName[n], i)
	}

	out := make(map[SectionRef][]MatchedStreams)
	err := s.eachRow(ctx, s.readers.MatchLabels, func(row Row) {
		cands := byName[row.ColumnName]
		if len(cands) == 0 {
			return
		}
		ref := refOf(row)
		perMatcher := out[ref]
		if perMatcher == nil {
			perMatcher = make([]MatchedStreams, len(cms))
			out[ref] = perMatcher
		}
		bits := memory.BitmapFrom(row.StreamIDBitmap, len(row.StreamIDBitmap)*8, 0)
		for _, i := range cands {
			if !cms[i].matcher.Matches(row.LabelValue) {
				continue
			}
			perMatcher[i].Matched = unionStreams(alloc, perMatcher[i].Matched, bits)
			widen(&perMatcher[i].MinNS, &perMatcher[i].MaxNS, &perMatcher[i].Has, row)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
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

// LabelStreams scans the section once for all cms' label names only (no value
// pushdown), attributing each row to every matcher sharing its column name.
// Returns, per logs section, one LabelStreams per input matcher (indexed
// positionally).
//
// The Present and Matched bitmaps in the result are allocated from alloc (a nil
// alloc uses Go's built-in allocation). They outlive the scan, so the caller
// must not reclaim alloc while the returned map is in use.
func (s *Scanner) LabelStreams(ctx context.Context, alloc *memory.Allocator, cms []CompiledMatcher) (map[SectionRef][]LabelStreams, error) {
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	if kindCol == nil || nameCol == nil {
		return nil, nil
	}
	if len(cms) == 0 {
		return nil, nil
	}
	if s.readers == nil || s.readers.LabelStreams == nil {
		return nil, errors.New("label streams reader not provided")
	}

	byName := make(map[string][]int, len(cms))
	for i, cm := range cms {
		byName[cm.matcher.Name] = append(byName[cm.matcher.Name], i)
	}

	out := make(map[SectionRef][]LabelStreams)
	err := s.eachRow(ctx, s.readers.LabelStreams, func(row Row) {
		cands := byName[row.ColumnName]
		if len(cands) == 0 {
			return
		}
		ref := refOf(row)
		perMatcher := out[ref]
		if perMatcher == nil {
			perMatcher = make([]LabelStreams, len(cms))
			out[ref] = perMatcher
		}
		bits := memory.BitmapFrom(row.StreamIDBitmap, len(row.StreamIDBitmap)*8, 0)
		for _, i := range cands {
			perMatcher[i].Present = unionStreams(alloc, perMatcher[i].Present, bits)
			if cms[i].matcher.Matches(row.LabelValue) {
				perMatcher[i].Matched = unionStreams(alloc, perMatcher[i].Matched, bits)
			}
			widen(&perMatcher[i].MinNS, &perMatcher[i].MaxNS, &perMatcher[i].Has, row)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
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

// widen extends [min,max] to include row's [MinTimestamp,MaxTimestamp],
// setting has on first inclusion. MatchedStreams and LabelStreams share the
// same bounds fields, so both call this with pointers to their own.
func widen(minNS, maxNS *int64, has *bool, row Row) {
	if !*has {
		*minNS, *maxNS, *has = row.MinTimestamp, row.MaxTimestamp, true
		return
	}
	if row.MinTimestamp < *minNS {
		*minNS = row.MinTimestamp
	}
	if row.MaxTimestamp > *maxNS {
		*maxNS = row.MaxTimestamp
	}
}

func refOf(row Row) SectionRef {
	return SectionRef{ObjectPath: row.ObjectPath, SectionIndex: row.SectionIndex}
}

// unionStreams returns the bitwise OR of acc and bits, treating a nil acc as
// empty. Per-row stream bitmaps vary in length, so the shorter operand is
// zero-extended to the longer before delegating to compute.Or, which requires
// equal-length operands.
//
// The result is allocated from alloc and escapes the scan in the returned
// per-section map, so alloc must outlive that map.
func unionStreams(alloc *memory.Allocator, acc *memory.Bitmap, bits memory.Bitmap) *memory.Bitmap {
	if acc == nil {
		empty := memory.NewBitmap(alloc, 0)
		acc = &empty
	}

	left, right := *acc, bits
	if n := max(left.Len(), right.Len()); left.Len() != right.Len() {
		left = extendBitmap(alloc, left, n)
		right = extendBitmap(alloc, right, n)
	}

	result, err := compute.Or(
		alloc,
		columnar.NewBool(left, memory.Bitmap{}),
		columnar.NewBool(right, memory.Bitmap{}),
		memory.Bitmap{},
	)
	if err != nil {
		panic("unionStreams: " + err.Error())
	}
	out := result.(*columnar.Bool).Values()
	return &out
}

// extendBitmap returns a length-n copy of b with the trailing bits cleared,
// leaving b unmodified. The copy is allocated from alloc. If b already has at
// least n bits, b is returned as-is without copying.
func extendBitmap(alloc *memory.Allocator, b memory.Bitmap, n int) memory.Bitmap {
	if b.Len() >= n {
		return b
	}
	out := memory.NewBitmap(alloc, n)
	out.AppendBitmap(b)
	out.AppendCount(false, n-b.Len())
	return out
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
	kindCol := sectionColumn(s.sec, ColumnTypeKind)
	nameCol := sectionColumn(s.sec, ColumnTypeColumnName)
	bloomCol := sectionColumn(s.sec, ColumnTypeBloomFilter)
	if kindCol == nil || nameCol == nil || bloomCol == nil {
		return nil, nil
	}
	if s.readers == nil || s.readers.BloomMatches == nil {
		return nil, errors.New("predicate bloom hits reader not provided")
	}

	matched := make(map[SectionRef]map[PredicateValue]struct{})
	br := NewRowReader(ctx, s.readers.BloomMatches)
	for br.Next() {
		row := br.At()
		p, ok := s.readers.bloomPredicates[row.ColumnName]
		if !ok {
			return nil, fmt.Errorf("predicate bloom hits: no predicate for column %q", row.ColumnName)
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
		return nil, err
	}
	return matched, nil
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

	// The predicates come from outside the stream selector, so a name may
	// resolve to either a stream label or a parsed or metadata label. Report the
	// names that occur as stream labels, so the caller can skip the bloom check
	// for them. Blooms index only structured metadata.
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
