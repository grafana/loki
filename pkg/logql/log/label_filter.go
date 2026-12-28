package log

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/prometheus/prometheus/model/labels"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
)

var (
	_ LabelFilterer = &BinaryLabelFilter{}
	_ LabelFilterer = &BytesLabelFilter{}
	_ LabelFilterer = &DurationLabelFilter{}
	_ LabelFilterer = &NumericLabelFilter{}
	_ LabelFilterer = &StringLabelFilter{}
)

// LabelFilterType is an enum for label filtering types.
type LabelFilterType int

// Possible LabelFilterType.
const (
	LabelFilterEqual LabelFilterType = iota
	LabelFilterNotEqual
	LabelFilterGreaterThan
	LabelFilterGreaterThanOrEqual
	LabelFilterLesserThan
	LabelFilterLesserThanOrEqual
)

func (f LabelFilterType) String() string {
	switch f {
	case LabelFilterEqual:
		return "=="
	case LabelFilterNotEqual:
		return "!="
	case LabelFilterGreaterThan:
		return ">"
	case LabelFilterGreaterThanOrEqual:
		return ">="
	case LabelFilterLesserThan:
		return "<"
	case LabelFilterLesserThanOrEqual:
		return "<="
	default:
		return ""
	}
}

// LabelFilterer can filter extracted labels.
//
//sumtype:decl
type LabelFilterer interface {
	Stage
	fmt.Stringer

	// Seal trait
	isLabelFilterer()
}

type BinaryLabelFilter struct {
	Left  LabelFilterer
	Right LabelFilterer
	And   bool
}

// NewAndLabelFilter creates a new LabelFilterer from a and binary operation of two LabelFilterer.
func NewAndLabelFilter(left LabelFilterer, right LabelFilterer) *BinaryLabelFilter {
	return &BinaryLabelFilter{
		Left:  left,
		Right: right,
		And:   true,
	}
}

// NewOrLabelFilter creates a new LabelFilterer from a or binary operation of two LabelFilterer.
func NewOrLabelFilter(left LabelFilterer, right LabelFilterer) *BinaryLabelFilter {
	return &BinaryLabelFilter{
		Left:  left,
		Right: right,
	}
}

func (b *BinaryLabelFilter) Process(ts int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	line, lok := b.Left.Process(ts, line, lbs)
	if !b.And && lok {
		return line, true
	}
	line, rok := b.Right.Process(ts, line, lbs)
	if !b.And {
		return line, lok || rok
	}
	return line, lok && rok
}

// Hints implements Stage.
func (b *BinaryLabelFilter) Hints() StageHints {
	// It runs both child filters, so it can change the output labels when either child can.
	return b.Left.Hints().Merge(b.Right.Hints())
}

func (b *BinaryLabelFilter) isLabelFilterer() {}

func (b *BinaryLabelFilter) RequiredLabelNames() []string {
	var names []string
	names = append(names, b.Left.RequiredLabelNames()...)
	names = append(names, b.Right.RequiredLabelNames()...)
	return uniqueString(names)
}

func (b *BinaryLabelFilter) String() string {
	var sb strings.Builder
	sb.WriteString("( ")
	sb.WriteString(b.Left.String())
	if b.And {
		sb.WriteString(" , ")
	} else {
		sb.WriteString(" or ")
	}
	sb.WriteString(b.Right.String())
	sb.WriteString(" )")
	return sb.String()
}

type NoopLabelFilter struct {
	*labels.Matcher
}

func (NoopLabelFilter) Process(_ int64, line UnsafeBytes, _ *LabelsBuilder) (UnsafeBytes, bool) {
	return line, true
}

// Hints implements Stage.
func (NoopLabelFilter) Hints() StageHints {
	// It does nothing, so it changes no labels and no line.
	return StageHints{
		CanModifyLabels:      false,
		CanModifyLine:        false,
		ReadsLine:            false,
		ReadsArbitraryLabels: false,
	}
}

func (NoopLabelFilter) isLabelFilterer() {}

func (NoopLabelFilter) RequiredLabelNames() []string { return []string{} }

func (f NoopLabelFilter) String() string {
	if f.Matcher != nil {
		return f.Matcher.String()
	}
	return ""
}

// ReduceAndLabelFilter Reduces multiple label filterer into one using binary and operation.
func ReduceAndLabelFilter(filters []LabelFilterer) LabelFilterer {
	if len(filters) == 0 {
		return &NoopLabelFilter{}
	}
	if len(filters) == 1 {
		return filters[0]
	}
	result := filters[0]
	for _, f := range filters[1:] {
		result = NewAndLabelFilter(result, f)
	}
	return result
}

type BytesLabelFilter struct {
	Name  string
	Value uint64
	Type  LabelFilterType
}

// NewBytesLabelFilter creates a new label filterer which parses bytes string representation (1KB) from the value of the named label
// and compares it with the given b value.
func NewBytesLabelFilter(t LabelFilterType, name string, b uint64) *BytesLabelFilter {
	return &BytesLabelFilter{
		Name:  name,
		Type:  t,
		Value: b,
	}
}

func (d *BytesLabelFilter) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	v, ok := lbs.Get(d.Name)
	if !ok {
		// we have not found this label.
		return line, false
	}
	value, err := humanize.ParseBytes(v)
	if err != nil {
		// Don't overwrite what might be a more useful error
		if !lbs.HasErr() {
			lbs.SetErr(errLabelFilter, err)
		}
		return line, true
	}
	switch d.Type {
	case LabelFilterEqual:
		return line, value == d.Value
	case LabelFilterNotEqual:
		return line, value != d.Value
	case LabelFilterGreaterThan:
		return line, value > d.Value
	case LabelFilterGreaterThanOrEqual:
		return line, value >= d.Value
	case LabelFilterLesserThan:
		return line, value < d.Value
	case LabelFilterLesserThanOrEqual:
		return line, value <= d.Value
	default:
		if !lbs.HasErr() {
			lbs.SetErr(errLabelFilter, nil)
		}
		return line, true
	}
}

// Hints implements Stage.
func (d *BytesLabelFilter) Hints() StageHints {
	return StageHints{
		// It sets __error__ when the label value does not parse as bytes, which changes the output labels.
		CanModifyLabels:      true,
		CanModifyLine:        false,
		ReadsLine:            false,
		ReadsArbitraryLabels: false,
	}
}

func (d *BytesLabelFilter) isLabelFilterer() {}

func (d *BytesLabelFilter) RequiredLabelNames() []string {
	return []string{d.Name}
}

func formatBytesExact(v uint64) string {
	if v == 0 {
		return "0B"
	}
	type unit struct {
		size   uint64
		suffix string
	}
	// Prefer exact SI multiples first (matching historic humanize.Bytes output such as 1MB, 10GB, 42kB),
	// then exact IEC binary multiples (KiB, MiB, GiB, TiB, PiB) including exact binary fractions (e.g. 2.5KiB, 1.5MiB),
	// and fall back to exact raw bytes (<N>B) whenever humanize rounding would alter the threshold.
	siUnits := [...]unit{
		{1_000_000_000_000_000, "PB"},
		{1_000_000_000_000, "TB"},
		{1_000_000_000, "GB"},
		{1_000_000, "MB"},
		{1_000, "kB"},
	}
	for _, u := range siUnits {
		if v >= u.size && v%u.size == 0 {
			return fmt.Sprintf("%d%s", v/u.size, u.suffix)
		}
	}
	iecUnits := [...]unit{
		{1 << 50, "PiB"},
		{1 << 40, "TiB"},
		{1 << 30, "GiB"},
		{1 << 20, "MiB"},
		{1 << 10, "KiB"},
	}
	for _, u := range iecUnits {
		if v >= u.size {
			if v%u.size == 0 {
				return fmt.Sprintf("%d%s", v/u.size, u.suffix)
			}
			// Check if v / u.size has a short exact decimal representation that round-trips cleanly through humanize.ParseBytes
			for _, scale := range [...]uint64{10, 100, 1000} {
				if (v*scale)%u.size == 0 {
					cand := fmt.Sprintf("%g%s", float64(v)/float64(u.size), u.suffix)
					if parsed, err := humanize.ParseBytes(cand); err == nil && parsed == v {
						return cand
					}
				}
			}
		}
	}
	for _, u := range siUnits {
		if v >= u.size {
			for _, scale := range [...]uint64{10, 100, 1000} {
				if (v*scale)%u.size == 0 {
					cand := fmt.Sprintf("%g%s", float64(v)/float64(u.size), u.suffix)
					if parsed, err := humanize.ParseBytes(cand); err == nil && parsed == v {
						return cand
					}
				}
			}
		}
	}
	return fmt.Sprintf("%dB", v)
}

func (d *BytesLabelFilter) String() string {
	return fmt.Sprintf("%s%s%s", d.Name, d.Type, formatBytesExact(d.Value))
}

type DurationLabelFilter struct {
	Name  string
	Value time.Duration
	Type  LabelFilterType
}

// NewDurationLabelFilter creates a new label filterer which parses duration string representation (5s)
// from the value of the named label and compares it with the given d value.
func NewDurationLabelFilter(t LabelFilterType, name string, d time.Duration) *DurationLabelFilter {
	return &DurationLabelFilter{
		Name:  name,
		Type:  t,
		Value: d,
	}
}

func (d *DurationLabelFilter) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	v, ok := lbs.Get(d.Name)
	if !ok {
		// we have not found this label.
		return line, false
	}
	value, err := time.ParseDuration(v)
	if err != nil {
		// Don't overwrite what might be a more useful error
		if !lbs.HasErr() {
			lbs.SetErr(errLabelFilter, err)
		}
		return line, true
	}
	switch d.Type {
	case LabelFilterEqual:
		return line, value == d.Value
	case LabelFilterNotEqual:
		return line, value != d.Value
	case LabelFilterGreaterThan:
		return line, value > d.Value
	case LabelFilterGreaterThanOrEqual:
		return line, value >= d.Value
	case LabelFilterLesserThan:
		return line, value < d.Value
	case LabelFilterLesserThanOrEqual:
		return line, value <= d.Value
	default:
		if !lbs.HasErr() {
			lbs.SetErr(errLabelFilter, nil)
		}
		return line, true
	}
}

// Hints implements Stage.
func (d *DurationLabelFilter) Hints() StageHints {
	return StageHints{
		// It sets __error__ when the label value does not parse as a duration, which changes the output labels.
		CanModifyLabels:      true,
		CanModifyLine:        false,
		ReadsLine:            false,
		ReadsArbitraryLabels: false,
	}
}

func (d *DurationLabelFilter) isLabelFilterer() {}

func (d *DurationLabelFilter) RequiredLabelNames() []string {
	return []string{d.Name}
}

func (d *DurationLabelFilter) String() string {
	return fmt.Sprintf("%s%s%s", d.Name, d.Type, d.Value)
}

type NumericLabelFilter struct {
	Name  string
	Value float64
	Type  LabelFilterType
}

// NewNumericLabelFilter creates a new label filterer which parses float64 string representation (5.2)
// from the value of the named label and compares it with the given f value.
func NewNumericLabelFilter(t LabelFilterType, name string, v float64) *NumericLabelFilter {
	return &NumericLabelFilter{
		Name:  name,
		Type:  t,
		Value: v,
	}
}

func (n *NumericLabelFilter) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	v, ok := lbs.Get(n.Name)
	if !ok {
		// we have not found this label.
		return line, false
	}
	value, err := strconv.ParseFloat(v, 64)
	if err != nil {
		// Don't overwrite what might be a more useful error
		if !lbs.HasErr() {
			lbs.SetErr(errLabelFilter, err)
		}
		return line, true
	}
	switch n.Type {
	case LabelFilterEqual:
		return line, value == n.Value
	case LabelFilterNotEqual:
		return line, value != n.Value
	case LabelFilterGreaterThan:
		return line, value > n.Value
	case LabelFilterGreaterThanOrEqual:
		return line, value >= n.Value
	case LabelFilterLesserThan:
		return line, value < n.Value
	case LabelFilterLesserThanOrEqual:
		return line, value <= n.Value
	default:
		if !lbs.HasErr() {
			lbs.SetErr(errLabelFilter, nil)
		}
		return line, true
	}

}

// Hints implements Stage.
func (n *NumericLabelFilter) Hints() StageHints {
	return StageHints{
		// It sets __error__ when the label value does not parse as a number, which changes the output labels.
		CanModifyLabels:      true,
		CanModifyLine:        false,
		ReadsLine:            false,
		ReadsArbitraryLabels: false,
	}
}

func (n *NumericLabelFilter) isLabelFilterer() {}

func (n *NumericLabelFilter) RequiredLabelNames() []string {
	return []string{n.Name}
}

func (n *NumericLabelFilter) String() string {
	return fmt.Sprintf("%s%s%s", n.Name, n.Type, strconv.FormatFloat(n.Value, 'f', -1, 64))
}

type StringLabelFilter struct {
	*labels.Matcher
}

// NewStringLabelFilter creates a new label filterer which compares string label.
// This is the only LabelFilterer that can filter out the __error__ label.
// Unlike other LabelFilterer which apply conversion, if the label name doesn't exist it is compared with an empty value.
func NewStringLabelFilter(m *labels.Matcher) LabelFilterer {
	f, err := NewLabelFilter(m.Value, m.Type)
	if err != nil {
		return &StringLabelFilter{Matcher: m}
	}

	// An always-true comparison reduces to a no-op, which reports no required label name. A
	// comparison against a reserved error label must stay a real filter: the pipeline reads its
	// required name and its matcher to learn that the query asks for the errored lines.
	if f == TrueFilter && m.Name != logqlerr.ErrorLabel && m.Name != logqlerr.ErrorDetailsLabel {
		return &NoopLabelFilter{m}
	}

	return &LineFilterLabelFilter{
		Matcher: m,
		Filter:  f,
	}
}

func (s *StringLabelFilter) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	return line, s.Matches(labelValue(s.Name, lbs))
}

// Hints implements Stage.
func (s *StringLabelFilter) Hints() StageHints {
	readsError, keepsError := errorLabelHints(s.Matcher, s.Matches)
	return StageHints{
		// It only reads a label value to decide the match, never writing a label.
		CanModifyLabels:      false,
		ReadsErrorLabel:      readsError,
		KeepsErroredLines:    keepsError,
		CanModifyLine:        false,
		ReadsLine:            false,
		ReadsArbitraryLabels: false,
	}
}

func (s *StringLabelFilter) isLabelFilterer() {}

func (s *StringLabelFilter) RequiredLabelNames() []string {
	return []string{s.Name}
}

// LineFilterLabelFilter filters the desired label using an optimized line filter
type LineFilterLabelFilter struct {
	*labels.Matcher
	Filter Filterer
}

// overrides the matcher.String() function in case there is a regexpFilter
func (s *LineFilterLabelFilter) String() string {
	if unwrappedFilter, ok := s.Filter.(regexpFilter); ok {
		rStr := unwrappedFilter.String()
		if strings.Contains(rStr, "`") {
			rStr = strconv.Quote(rStr)
		} else {
			rStr = fmt.Sprintf("`%s`", rStr)
		}
		str := fmt.Sprintf("%s%s%s", s.Name, s.Type, rStr)
		return str
	}
	return s.Matcher.String()
}

func (s *LineFilterLabelFilter) Process(_ int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	v := labelValue(s.Name, lbs)
	return line, s.Filter.Filter(unsafeGetBytes(v))
}

// Hints implements Stage.
func (s *LineFilterLabelFilter) Hints() StageHints {
	readsError, keepsError := errorLabelHints(s.Matcher, func(v string) bool {
		return s.Filter.Filter(unsafeGetBytes(v))
	})
	return StageHints{
		// It only reads a label value to decide the match, never writing a label.
		CanModifyLabels:   false,
		ReadsErrorLabel:   readsError,
		KeepsErroredLines: keepsError,
		CanModifyLine:     false,
		// It applies a line filter to the value of a label, not to the line.
		ReadsLine:            false,
		ReadsArbitraryLabels: false,
	}
}

func (s *LineFilterLabelFilter) isLabelFilterer() {}

func (s *LineFilterLabelFilter) RequiredLabelNames() []string {
	return []string{s.Name}
}

func labelValue(name string, lbs *LabelsBuilder) string {
	if name == logqlerr.ErrorLabel {
		return lbs.GetErr()
	}
	v, _ := lbs.Get(name)
	return v
}
