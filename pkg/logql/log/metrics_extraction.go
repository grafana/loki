package log

import (
	"context"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/dustin/go-humanize"
	"github.com/pkg/errors"
	"github.com/prometheus/prometheus/model/labels"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
)

const (
	ConvertBytes    = "bytes"
	ConvertDuration = "duration"
	ConvertFloat    = "float"
)

// LineExtractor extracts a float64 from a log line.
type LineExtractor func(UnsafeBytes) float64

var (
	CountExtractor LineExtractor = func(_ UnsafeBytes) float64 { return 1. }
	BytesExtractor LineExtractor = func(line UnsafeBytes) float64 { return float64(len(line.UnsafeData)) }
)

// SampleExtractor creates StreamSampleExtractor that can extract samples for a given log stream.
type SampleExtractor interface {
	ForStream(labels labels.Labels) StreamSampleExtractor
}

// StreamSampleExtractor extracts at most one sample from a log line.
// A StreamSampleExtractor never mutates the received line.
type StreamSampleExtractor interface {
	BaseLabels() LabelsResult
	// Process extracts the sample for a log line. It returns the zero sample and
	// false when it extracts none. A true result always carries non-nil Labels.
	//
	// The line and structuredMetadata are valid only until Process returns, because the caller can
	// overwrite their memory afterwards. Process must not use them, or any part of them such as a
	// label name or value, after it returns. It must copy what it needs later. The returned sample
	// does not alias them.
	Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (ExtractedSample, bool)
	// ProcessString extracts the sample for a log line. It returns the zero sample
	// and false when it extracts none. A true result always carries non-nil Labels.
	//
	// The line and structuredMetadata are valid only until ProcessString returns, because the
	// caller can overwrite their memory afterwards. ProcessString must not use them, or any part of
	// them such as a label name or value, after it returns. It must copy what it needs later. The
	// returned sample does not alias them.
	ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (ExtractedSample, bool)
	ReferencedStructuredMetadata() bool
	// LineFilter returns a function that reports whether a line can pass the line filters that the
	// query starts with. It returns nil when the query does not start with a line filter.
	//
	// A caller can skip Process for a line that the function rejects, because Process would drop
	// it. A line that the function accepts still needs Process. The function does not retain the
	// line. It is not safe for concurrent use.
	LineFilter() func(line []byte) bool
}

// ExtractedSample is the sample a StreamSampleExtractor derives from a log line.
type ExtractedSample struct {
	Value  float64
	Labels LabelsResult
}

// SampleExtractorWrapper takes an extractor, wraps it is some desired functionality
// and returns a new pipeline
type SampleExtractorWrapper interface {
	Wrap(ctx context.Context, extractor SampleExtractor, query, tenant string) SampleExtractor
}

type lineSampleExtractor struct {
	Stage
	LineExtractor
	lineFilter func(line []byte) bool // the leading line filters, see StreamSampleExtractor.LineFilter.

	baseBuilder      *BaseLabelsBuilder
	streamExtractors map[uint64]cachedStreamSampleExtractor
}

// cachedStreamSampleExtractor is a per-stream extractor cached by labels hash.
type cachedStreamSampleExtractor struct {
	extractor  StreamSampleExtractor
	baseLabels labels.Labels
}

// NewLineSampleExtractor creates a SampleExtractor from a LineExtractor.
// Multiple log stages are run before converting the log line.
func NewLineSampleExtractor(ex LineExtractor, stages Stages, groups []string, without, noLabels bool) (SampleExtractor, error) {
	s := ReduceStages(stages)
	hints := NewParserHint(stages, groups, without, noLabels, "")
	baseBuilder := NewBaseLabelsBuilderWithGrouping(groups, hints, without, noLabels).
		WithLabelFilterHints(NewLabelFilterHints(stages))
	return &lineSampleExtractor{
		Stage:            s,
		LineExtractor:    ex,
		lineFilter:       leadingLineFilter(stages),
		baseBuilder:      baseBuilder,
		streamExtractors: make(map[uint64]cachedStreamSampleExtractor),
	}, nil
}

func (l *lineSampleExtractor) ForStream(lbls labels.Labels) StreamSampleExtractor {
	hash := l.baseBuilder.Hash(lbls)

	// Verify the cached extractor is for these exact labels: Hash can collide, and serving a
	// colliding stream's extractor would report its samples under the wrong labels.
	if c, ok := l.streamExtractors[hash]; ok && labels.Equal(c.baseLabels, lbls) {
		return c.extractor
	}

	se := l.newStreamSampleExtractor(lbls, hash)
	l.streamExtractors[hash] = cachedStreamSampleExtractor{extractor: se, baseLabels: lbls}
	return se
}

func (l *lineSampleExtractor) newStreamSampleExtractor(lbls labels.Labels, hash uint64) StreamSampleExtractor {
	builder := l.baseBuilder.ForLabels(lbls, hash)

	// Fast path: when the output labels are the same for every line of the stream, build them once and
	// skip the per-line label builder.
	if l.canUseConstantLabelsWithoutStructuredMetadata(lbls) {
		// Build the stream's constant label sets once:
		// 1. Reset clears any pipeline overlay left on the shared builder, so only the stream's base labels remain.
		// 2. LabelsResult then returns those base labels (the constant stream identity)
		// 3. GroupedLabels returns the grouping applied to them (the constant output labels)
		builder.Reset()
		baseLabels := builder.LabelsResult()
		groupedLabels := builder.GroupedLabels()

		if l.Stage == NoopStage {
			return &noopConstantLabelStreamExtractor{line: l.LineExtractor, groupedLabels: groupedLabels, baseLabels: baseLabels, builder: builder}
		}

		return &filteredConstantLabelStreamExtractor{stage: l.Stage, line: l.LineExtractor, groupedLabels: groupedLabels, baseLabels: baseLabels, builder: builder, lineFilter: l.lineFilter}
	}

	return &streamLineSampleExtractor{
		Stage:         l.Stage,
		LineExtractor: l.LineExtractor,
		builder:       builder,
		lineFilter:    l.lineFilter,
	}
}

// canUseConstantLabelsWithoutStructuredMetadata reports whether the output labels are the same for every
// log line, and the pipeline needs no per-line label builder.
func (l *lineSampleExtractor) canUseConstantLabelsWithoutStructuredMetadata(streamLabels labels.Labels) bool {
	// First, no stage can write labels. A stage that adds, removes, or replaces a label, or sets __error__,
	// makes the output vary per line.
	if l.Stage.Hints().CanModifyLabels {
		return false
	}

	// Second, no stage reads a label the stream does not carry. The fast path never adds per-line structured
	// metadata to the builder, so a stage that reads a non-stream label would see it missing and mis-filter.
	for _, name := range l.RequiredLabelNames() {
		if !streamLabels.Has(name) {
			return false
		}
	}

	// Third, the grouping resolves to stream labels only. Grouping to nothing (noLabels) or to labels the
	// stream already carries is constant; a `without`, no grouping, or a group key the stream lacks (so it
	// comes from metadata) is not.
	b := l.baseBuilder
	if b.noLabels {
		return true
	}
	if b.without || len(b.groups) == 0 {
		return false
	}
	for _, g := range b.groups {
		if !streamLabels.Has(g) {
			return false
		}
	}
	return true
}

// structuredMetadataHasError reports whether structuredMetadata carries a literal __error__ label.
func structuredMetadataHasError(structuredMetadata UnsafeLabels) bool {
	return structuredMetadata.UnsafeData.Has(logqlerr.ErrorLabel)
}

type streamLineSampleExtractor struct {
	Stage
	LineExtractor
	builder    *LabelsBuilder
	lineFilter func(line []byte) bool
}

func (l *streamLineSampleExtractor) ReferencedStructuredMetadata() bool {
	return l.builder.referencedStructuredMetadata
}

func (l *streamLineSampleExtractor) Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	l.builder.Reset()
	l.builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)

	// short circuit.
	if l.Stage == NoopStage {
		return ExtractedSample{Value: l.LineExtractor(line), Labels: l.builder.GroupedLabels()}, true
	}

	line, ok := l.Stage.Process(ts, line, l.builder)
	if !ok {
		return ExtractedSample{}, false
	}

	return ExtractedSample{Value: l.LineExtractor(line), Labels: l.builder.GroupedLabels()}, true
}

func (l *streamLineSampleExtractor) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	// unsafe get bytes since we have the guarantee that the line won't be mutated.
	return l.Process(ts, UnsafeBytes{UnsafeData: unsafeGetBytes(line)}, structuredMetadata)
}

func (l *streamLineSampleExtractor) LineFilter() func(line []byte) bool { return l.lineFilter }

func (l *streamLineSampleExtractor) BaseLabels() LabelsResult { return l.builder.currentResult }

// noopConstantLabelStreamExtractor is a constant-label specialization for the NoopStage case. It
// requires that the output labels are the same for every line and that no stage runs, so no line is
// filtered.
//
// Every line yields a sample with the cached constant labels, and only the value depends on the line,
// except a line whose structured metadata carries __error__, which falls back to the per-line builder.
type noopConstantLabelStreamExtractor struct {
	line          LineExtractor
	groupedLabels LabelsResult // the grouped output labels, constant for the stream
	baseLabels    LabelsResult // the stream's own labels, for series identity (BaseLabels/StreamHash)
	builder       *LabelsBuilder
}

func (e *noopConstantLabelStreamExtractor) Process(_ int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	groupedLabels := e.groupedLabels
	if structuredMetadataHasError(structuredMetadata) {
		e.builder.Reset()
		e.builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)
		groupedLabels = e.builder.GroupedLabels()
	}
	return ExtractedSample{Value: e.line(line), Labels: groupedLabels}, true
}

func (e *noopConstantLabelStreamExtractor) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	// We can use unsafeGetBytes() since we have the guarantee that the line won't be mutated.
	return e.Process(ts, UnsafeBytes{UnsafeData: unsafeGetBytes(line)}, structuredMetadata)
}

func (e *noopConstantLabelStreamExtractor) LineFilter() func(line []byte) bool { return nil }

func (e *noopConstantLabelStreamExtractor) BaseLabels() LabelsResult {
	return e.baseLabels
}

func (e *noopConstantLabelStreamExtractor) ReferencedStructuredMetadata() bool {
	return false
}

// filteredConstantLabelStreamExtractor is a constant-label specialization for a pipeline with a stage. It
// requires that:
// 1. The output labels are the same for every line.
// 2. The stage cannot change any of the labels.
// 3. The stage does not read the line's structured metadata (it reads only stream labels).
//
// The stage runs per line to drop or transform the line; the output labels are the cached constant set,
// except a line whose structured metadata carries __error__, which falls back to the per-line builder.
type filteredConstantLabelStreamExtractor struct {
	stage         Stage
	line          LineExtractor
	groupedLabels LabelsResult
	baseLabels    LabelsResult
	builder       *LabelsBuilder
	lineFilter    func(line []byte) bool
}

func (e *filteredConstantLabelStreamExtractor) Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	// The base builder is shared among extractors for different log streams, so we have to Reset
	// it each time, right before using it.
	e.builder.Reset()

	// We add structured metadata only for an errored line, so GroupedLabels below can surface
	// __error__ in the output. The stage still never reads it, errored or not.
	hasError := structuredMetadataHasError(structuredMetadata)
	if hasError {
		e.builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)
	}

	out, ok := e.stage.Process(ts, line, e.builder)
	if !ok {
		return ExtractedSample{}, false
	}

	groupedLabels := e.groupedLabels
	if hasError {
		groupedLabels = e.builder.GroupedLabels()
	}
	return ExtractedSample{Value: e.line(out), Labels: groupedLabels}, true
}

func (e *filteredConstantLabelStreamExtractor) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	return e.Process(ts, UnsafeBytes{UnsafeData: unsafeGetBytes(line)}, structuredMetadata)
}

func (e *filteredConstantLabelStreamExtractor) LineFilter() func(line []byte) bool {
	return e.lineFilter
}

func (e *filteredConstantLabelStreamExtractor) BaseLabels() LabelsResult {
	return e.baseLabels
}

func (e *filteredConstantLabelStreamExtractor) ReferencedStructuredMetadata() bool {
	return false
}

type conversionFn func(value string) (float64, error)

type labelSampleExtractor struct {
	preStage     Stage
	postFilter   Stage
	labelName    string
	conversionFn conversionFn
	lineFilter   func(line []byte) bool // the leading line filters, see StreamSampleExtractor.LineFilter.

	baseBuilder      *BaseLabelsBuilder
	streamExtractors map[uint64]StreamSampleExtractor
}

// LabelExtractorWithStages creates a SampleExtractor that will extract metrics from a labels.
// A set of log stage is executed before the conversion. A Filtering stage is executed after the conversion allowing
// to remove sample containing the __error__ label.
func LabelExtractorWithStages(
	labelName, conversion string,
	groups []string, without, noLabels bool,
	preStages Stages,
	postFilter Stage,
) (SampleExtractor, error) {
	var convFn conversionFn
	switch conversion {
	case ConvertBytes:
		convFn = convertBytes
	case ConvertDuration:
		convFn = convertDuration
	case ConvertFloat:
		convFn = convertFloat
	default:
		return nil, errors.Errorf("unsupported conversion operation %s", conversion)
	}
	if len(groups) == 0 || without {
		without = true
		groups = append(groups, labelName)
		sort.Strings(groups)
	}
	stages := make(Stages, 0, len(preStages)+1)
	stages = append(append(stages, preStages...), postFilter)
	hints := NewParserHint(stages, groups, without, noLabels, labelName)
	baseBuilder := NewBaseLabelsBuilderWithGrouping(groups, hints, without, noLabels).
		WithLabelFilterHints(NewLabelFilterHints(stages))
	return &labelSampleExtractor{
		preStage:         ReduceStages(preStages),
		lineFilter:       leadingLineFilter(preStages),
		conversionFn:     convFn,
		labelName:        labelName,
		postFilter:       postFilter,
		baseBuilder:      baseBuilder,
		streamExtractors: make(map[uint64]StreamSampleExtractor),
	}, nil
}

type streamLabelSampleExtractor struct {
	*labelSampleExtractor
	builder *LabelsBuilder
}

func (l *labelSampleExtractor) ReferencedStructuredMetadata() bool {
	return l.baseBuilder.referencedStructuredMetadata
}

func (l *labelSampleExtractor) ForStream(labels labels.Labels) StreamSampleExtractor {
	hash := l.baseBuilder.Hash(labels)
	if res, ok := l.streamExtractors[hash]; ok {
		return res
	}

	res := &streamLabelSampleExtractor{
		labelSampleExtractor: l,
		builder:              l.baseBuilder.ForLabels(labels, hash),
	}
	l.streamExtractors[hash] = res
	return res
}

func (l *streamLabelSampleExtractor) Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	// Apply the pipeline first.
	l.builder.Reset()
	l.builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)
	line, ok := l.preStage.Process(ts, line, l.builder)
	if !ok {
		return ExtractedSample{}, false
	}
	// convert the label value.
	var v float64
	stringValue, _ := l.builder.Get(l.labelName)
	if stringValue == "" {
		// NOTE: It's totally fine for log line to not have this particular label.
		// See Issue: https://github.com/grafana/loki/issues/6713
		return ExtractedSample{}, false
	}

	var err error
	v, err = l.conversionFn(stringValue)
	if err != nil {
		l.builder.SetErr(errSampleExtraction, err)
	}

	// post filters
	if _, ok = l.postFilter.Process(ts, line, l.builder); !ok {
		return ExtractedSample{}, false
	}
	return ExtractedSample{Value: v, Labels: l.builder.GroupedLabels()}, true
}

func (l *streamLabelSampleExtractor) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	// unsafe get bytes since we have the guarantee that the line won't be mutated.
	return l.Process(ts, UnsafeBytes{UnsafeData: unsafeGetBytes(line)}, structuredMetadata)
}

func (l *streamLabelSampleExtractor) LineFilter() func(line []byte) bool { return l.lineFilter }

func (l *streamLabelSampleExtractor) BaseLabels() LabelsResult { return l.builder.currentResult }

// NewDistinctValueSampleExtractor hashes the raw string value of a label or
// extracted field into Sample.Value via xxhash64 / Float64frombits. Missing or
// empty values are skipped.
//
// Grouping matches range aggregations: without=true drops only those groups
// (used when grouping is omitted, to keep stream labels minus the counted
// field); noLabels=true is by () and emits one unlabeled series; otherwise
// output labels are restricted to groups.
func NewDistinctValueSampleExtractor(labelName string, stages Stages, groups []string, without, noLabels bool) (SampleExtractor, error) {
	if labelName == "" {
		return nil, errors.New("distinct value extractor requires a non-empty label name")
	}
	sortedGroups := make([]string, len(groups))
	copy(sortedGroups, groups)
	sort.Strings(sortedGroups)
	preStage := ReduceStages(stages)
	hints := NewParserHint(stages, sortedGroups, without, noLabels, labelName)
	baseBuilder := NewBaseLabelsBuilderWithGrouping(sortedGroups, hints, without, noLabels).
		WithLabelFilterHints(NewLabelFilterHints(stages))
	return &distinctValueSampleExtractor{
		preStage:         preStage,
		lineFilter:       leadingLineFilter(stages),
		labelName:        labelName,
		baseBuilder:      baseBuilder,
		streamExtractors: make(map[uint64]StreamSampleExtractor),
	}, nil
}

type distinctValueSampleExtractor struct {
	preStage         Stage
	lineFilter       func(line []byte) bool // the leading line filters, see StreamSampleExtractor.LineFilter.
	labelName        string
	baseBuilder      *BaseLabelsBuilder
	streamExtractors map[uint64]StreamSampleExtractor
}

type streamDistinctValueSampleExtractor struct {
	*distinctValueSampleExtractor
	builder *LabelsBuilder
}

func (d *distinctValueSampleExtractor) ForStream(labels labels.Labels) StreamSampleExtractor {
	hash := d.baseBuilder.Hash(labels)
	if res, ok := d.streamExtractors[hash]; ok {
		return res
	}
	res := &streamDistinctValueSampleExtractor{
		distinctValueSampleExtractor: d,
		builder:                      d.baseBuilder.ForLabels(labels, hash),
	}
	d.streamExtractors[hash] = res
	return res
}

func (d *distinctValueSampleExtractor) ReferencedStructuredMetadata() bool {
	return d.baseBuilder.referencedStructuredMetadata
}

func (d *streamDistinctValueSampleExtractor) Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	d.builder.Reset()
	d.builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)
	_, ok := d.preStage.Process(ts, line, d.builder)
	if !ok {
		return ExtractedSample{}, false
	}
	stringValue, found := d.builder.Get(d.labelName)
	if !found || stringValue == "" {
		return ExtractedSample{}, false
	}
	h := xxhash.Sum64(unsafeGetBytes(stringValue))
	return ExtractedSample{
		Value:  math.Float64frombits(h),
		Labels: d.builder.GroupedLabels(),
	}, true
}

func (d *streamDistinctValueSampleExtractor) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	return d.Process(ts, UnsafeBytes{UnsafeData: unsafeGetBytes(line)}, structuredMetadata)
}

func (d *streamDistinctValueSampleExtractor) LineFilter() func(line []byte) bool { return d.lineFilter }

func (d *streamDistinctValueSampleExtractor) BaseLabels() LabelsResult {
	return d.builder.currentResult
}

// NewFilteringSampleExtractor creates a sample extractor where entries from
// the underlying log stream are filtered by pipeline filters before being
// passed to extract samples. Filters are always upstream of the extractor.
func NewFilteringSampleExtractor(f []PipelineFilter, e SampleExtractor) SampleExtractor {
	return &filteringSampleExtractor{
		filters:   f,
		extractor: e,
	}
}

type filteringSampleExtractor struct {
	filters   []PipelineFilter
	extractor SampleExtractor
}

func (p *filteringSampleExtractor) ForStream(labels labels.Labels) StreamSampleExtractor {
	var streamFilters []streamFilter
	for _, f := range p.filters {
		if allMatch(f.Matchers, labels) {
			streamFilters = append(streamFilters, streamFilter{
				start:    f.Start,
				end:      f.End,
				pipeline: f.Pipeline.ForStream(labels),
			})
		}
	}

	return &filteringStreamExtractor{
		filters:   streamFilters,
		extractor: p.extractor.ForStream(labels),
	}
}

type filteringStreamExtractor struct {
	filters   []streamFilter
	extractor StreamSampleExtractor
}

func (sp *filteringStreamExtractor) ReferencedStructuredMetadata() bool {
	return false
}

// LineFilter implements StreamSampleExtractor. The filters only drop lines, so a line that the
// inner extractor rejects is dropped whichever of them runs first.
func (sp *filteringStreamExtractor) LineFilter() func(line []byte) bool {
	return sp.extractor.LineFilter()
}

func (sp *filteringStreamExtractor) BaseLabels() LabelsResult {
	return sp.extractor.BaseLabels()
}

func (sp *filteringStreamExtractor) Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	for _, filter := range sp.filters {
		if ts < filter.start || ts > filter.end {
			continue
		}

		_, _, matches := filter.pipeline.Process(ts, line, structuredMetadata)
		if matches { // When the filter matches, don't run the next step
			return ExtractedSample{}, false
		}
	}

	return sp.extractor.Process(ts, line, structuredMetadata)
}

func (sp *filteringStreamExtractor) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (ExtractedSample, bool) {
	for _, filter := range sp.filters {
		if ts < filter.start || ts > filter.end {
			continue
		}

		_, _, matches := filter.pipeline.ProcessString(ts, line, structuredMetadata)
		if matches { // When the filter matches, don't run the next step
			return ExtractedSample{}, false
		}
	}

	return sp.extractor.ProcessString(ts, line, structuredMetadata)
}

func convertFloat(v string) (float64, error) {
	return strconv.ParseFloat(v, 64)
}

func convertDuration(v string) (float64, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, err
	}
	return d.Seconds(), nil
}

func convertBytes(v string) (float64, error) {
	b, err := humanize.ParseBytes(v)
	if err != nil {
		return 0, err
	}
	return float64(b), nil
}
