package log

import (
	"context"
	"unsafe"

	"github.com/prometheus/prometheus/model/labels"
)

// NoopStage is a stage that doesn't process a log line.
var NoopStage Stage = &noopStage{}

// Pipeline can create pipelines for each log stream.
type Pipeline interface {
	ForStream(labels labels.Labels) StreamPipeline
	Reset()
}

// StreamPipeline transform and filter log lines and labels.
// A StreamPipeline never mutate the received line.
type StreamPipeline interface {
	BaseLabels() LabelsResult
	// Process processes a log line and returns the transformed line and the labels.
	// The buffer returned for the log line can be reused on subsequent calls to Process and therefore must be copied.
	//
	// Process must not retain the input line, or any portion of it, after it returns. The returned
	// line can alias the input line. The caller must not overwrite the input line until it has
	// finished with the returned line.
	//
	// The returned line can alias structuredMetadata, as it can alias the input line. For example,
	// line_format with a template that is one label name returns the value of that label. So the
	// caller must not overwrite the memory of structuredMetadata until it has finished with the
	// returned line. Process must not use structuredMetadata, or any part of it such as a label name
	// or value, after it returns. It must copy what it needs later. The returned labels do not alias
	// it.
	Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (resultLine UnsafeBytes, resultLabels LabelsResult, matches bool)
	// ProcessString is Process for a line that the caller holds as a string. The same rules apply
	// to the line: ProcessString must not retain it, or any portion of it, after it returns. The
	// returned line can alias the input line. The caller must not overwrite the memory of the
	// input line until it has finished with the returned line.
	//
	// The returned line can alias structuredMetadata, as it can alias the input line. So the caller
	// must not overwrite the memory of structuredMetadata until it has finished with the returned
	// line. ProcessString must not use structuredMetadata, or any part of it such as a label name or
	// value, after it returns. It must copy what it needs later. The returned labels do not alias
	// it.
	ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (resultLine string, resultLabels LabelsResult, matches bool)
	ReferencedStructuredMetadata() bool
	// LineFilter returns a function that reports whether a line can pass the line filters that the
	// query starts with. It returns nil when the query does not start with a line filter.
	//
	// A caller can skip Process for a line that the function rejects, because Process would drop
	// it. A line that the function accepts still needs Process. The function does not retain the
	// line. It is not safe for concurrent use.
	LineFilter() func(line []byte) bool
}

// Stage is a single step of a Pipeline.
// A Stage implementation should never mutate the line passed, but instead either
// return the line unchanged or allocate a new line.
type Stage interface {
	// Process runs the stage on a single log line at timestamp ts. It reads and may modify the line's
	// labels through lbs: it can add, remove, or replace a label, or set __error__. It returns the
	// resulting line and whether the line passes the stage. A false result means the line is filtered
	// out, and the returned line is then unspecified.
	//
	// A stage must not retain the input line, or any portion of it, after it returns. The returned
	// line can alias the input line, or a label value that the stage read through lbs. The next stage
	// gets the returned line as its input.
	//
	// A stage must not use a label name or value that it read through lbs after it returns. The
	// only exception is a returned line that aliases such a value.
	//
	// The caller of the pipeline owns the memory of a structured metadata label. The caller can
	// overwrite that memory only after the caller has finished with the line that the pipeline
	// returns.
	Process(ts int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool)

	RequiredLabelNames() []string

	// Hints reports static properties of the stage, so a caller can reason about a whole pipeline
	// without running it.
	Hints() StageHints
}

// Stages is the ordered sequence of stages a pipeline runs on a line.
type Stages []Stage

// RequiredLabelNames returns the unique label names that the stages read, in stage order.
func (s Stages) RequiredLabelNames() []string {
	var names []string
	for _, stage := range s {
		names = append(names, stage.RequiredLabelNames()...)
	}
	return uniqueString(names)
}

// RequiredLabelNamesForParsers returns the label names that the parsers may need to extract.
func (s Stages) RequiredLabelNamesForParsers() []string {
	// It starts at the first stage that can modify labels or reads the error label. It returns
	// each name once, in stage order.
	var names []string
	started := false
	for _, stage := range s {
		hints := stage.Hints()
		started = started || hints.CanModifyLabels || hints.ReadsErrorLabel
		if started {
			names = append(names, stage.RequiredLabelNames()...)
		}
	}
	return uniqueString(names)
}

// Hints returns the hints of the stages as one.
func (s Stages) Hints() StageHints {
	var hints StageHints
	for _, stage := range s {
		hints = hints.Merge(stage.Hints())
	}
	return hints
}

// StageHints holds static properties of a Stage, or of a reduced pipeline of stages.
//
// Every field must be mergeable between two hints.
type StageHints struct {
	// CanModifyLabels reports whether the stage can change a line's output labels: add, remove, or
	// replace a label, or set __error__.
	CanModifyLabels bool

	// ReadsErrorLabel reports whether the result of the stage depends on the error of the line.
	// A comparison of __error__ or __error_details__ does, whatever it does with the value.
	//
	// Only a label filter reports it. A converting comparison against either label cannot report
	// it, and the parser rejects that form instead.
	ReadsErrorLabel bool

	// KeepsErroredLines reports whether the stage asks to keep the lines that carry __error__.
	//
	// The hints of a pipeline answer for the whole of it rather than per stage: they report true
	// when any stage asks. A filter on __error__ therefore also covers an error returned by a
	// stage placed after the __error__ filter.
	KeepsErroredLines bool

	// CanModifyLine reports whether the stage can return a line that differs from the one it received.
	CanModifyLine bool

	// ReadsLine reports whether the result of the stage can depend on the line.
	ReadsLine bool

	// ReadsArbitraryLabels reports whether the result of the stage can depend on labels that
	// RequiredLabelNames does not list.
	ReadsArbitraryLabels bool
}

// Merge combines the hints of two stages that both run on a line.
func (h StageHints) Merge(other StageHints) StageHints {
	return StageHints{
		CanModifyLabels:      h.CanModifyLabels || other.CanModifyLabels,
		ReadsErrorLabel:      h.ReadsErrorLabel || other.ReadsErrorLabel,
		KeepsErroredLines:    h.KeepsErroredLines || other.KeepsErroredLines,
		CanModifyLine:        h.CanModifyLine || other.CanModifyLine,
		ReadsLine:            h.ReadsLine || other.ReadsLine,
		ReadsArbitraryLabels: h.ReadsArbitraryLabels || other.ReadsArbitraryLabels,
	}
}

// PipelineWrapper takes a pipeline, wraps it is some desired functionality and
// returns a new pipeline
type PipelineWrapper interface {
	Wrap(ctx context.Context, pipeline Pipeline, query, tenant string) Pipeline
}

// NewNoopPipeline creates a pipelines that does not process anything and returns log streams as is.
func NewNoopPipeline() Pipeline {
	return &noopPipeline{
		cache:       map[uint64]*noopStreamPipeline{},
		baseBuilder: NewBaseLabelsBuilder(),
	}
}

// noopPipeline is a Pipeline that does not apply any stages. It caches a
// noopStreamPipeline per unique labels hash it has seen.
//
// noopPipeline is not safe for concurrent use by multiple goroutines.
// Callers that share a noopPipeline across goroutines must serialize
// access externally — see pkg/ingester/tailer.go for an example.
type noopPipeline struct {
	cache       map[uint64]*noopStreamPipeline
	baseBuilder *BaseLabelsBuilder
}

func (n *noopPipeline) ForStream(labels labels.Labels) StreamPipeline {
	h := n.baseBuilder.Hash(labels)
	if cached, ok := n.cache[h]; ok {
		return cached
	}
	sp := &noopStreamPipeline{n.baseBuilder.ForLabels(labels, h)}
	n.cache[h] = sp
	return sp
}

func (n *noopPipeline) Reset() {
	clear(n.cache)
}

// IsNoopPipeline tells if a pipeline is a Noop.
func IsNoopPipeline(p Pipeline) bool {
	_, ok := p.(*noopPipeline)
	return ok
}

type noopStreamPipeline struct {
	builder *LabelsBuilder
}

func (n noopStreamPipeline) ReferencedStructuredMetadata() bool {
	return false
}

func (n noopStreamPipeline) Process(_ int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (UnsafeBytes, LabelsResult, bool) {
	n.builder.Reset()
	n.builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)
	return line, n.builder.LabelsResult(), true
}

func (n noopStreamPipeline) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (string, LabelsResult, bool) {
	_, lr, ok := n.Process(ts, UnsafeBytes{UnsafeData: unsafeGetBytes(line)}, structuredMetadata)
	return line, lr, ok
}

func (n noopStreamPipeline) LineFilter() func(line []byte) bool { return nil }

func (n noopStreamPipeline) BaseLabels() LabelsResult { return n.builder.currentResult }

type noopStage struct{}

func (noopStage) Process(_ int64, line UnsafeBytes, _ *LabelsBuilder) (UnsafeBytes, bool) {
	return line, true
}

// Hints implements Stage.
func (noopStage) Hints() StageHints {
	// It does nothing, so it changes and reads no labels and no line.
	return StageHints{
		CanModifyLabels:      false,
		CanModifyLine:        false,
		ReadsLine:            false,
		ReadsArbitraryLabels: false,
	}
}

func (noopStage) RequiredLabelNames() []string { return []string{} }

type StageFunc struct {
	process        func(ts int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool)
	requiredLabels []string
	hints          StageHints
	lineFilter     Filterer // the line filter the stage runs, for the filters whose literals NewLabelFilterHints reads.

	// matchLine reports whether the stage keeps a line. It is set only for a stage that reads
	// nothing but the line, and that changes neither the line nor the labels.
	matchLine func(line []byte) bool
}

// NewStageFunc builds a StageFunc from its required label names, its hints, and its process function.
func NewStageFunc(requiredLabels []string, hints StageHints, process func(ts int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool)) StageFunc {
	return StageFunc{
		process:        process,
		requiredLabels: requiredLabels,
		hints:          hints,
	}
}

// withLineFilter returns fn with the line filter it runs, for NewLabelFilterHints.
func (fn StageFunc) withLineFilter(f Filterer) StageFunc {
	fn.lineFilter = f
	return fn
}

func (fn StageFunc) Process(ts int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
	return fn.process(ts, line, lbs)
}

// Hints implements Stage.
func (fn StageFunc) Hints() StageHints {
	return fn.hints
}

func (fn StageFunc) RequiredLabelNames() []string {
	if fn.requiredLabels == nil {
		return []string{}
	}
	return fn.requiredLabels
}

// pipeline is a combination of multiple stages. It caches a
// StreamPipeline per unique labels hash it has seen. It can also be
// reduced into a single stage for convenience.
//
// pipeline is not safe for concurrent use by multiple goroutines.
// Callers that share a pipeline across goroutines must serialize
// access externally — see pkg/ingester/tailer.go for an example.
type pipeline struct {
	AnalyzablePipeline
	stages      []Stage
	baseBuilder *BaseLabelsBuilder

	streamPipelines map[uint64]StreamPipeline
}

func (p *pipeline) Stages() []Stage {
	return p.stages
}

func (p *pipeline) LabelsBuilder() *BaseLabelsBuilder {
	return p.baseBuilder
}

type AnalyzablePipeline interface {
	Pipeline
	Stages() []Stage
	LabelsBuilder() *BaseLabelsBuilder
}

// NewPipeline creates a new pipeline for a given set of stages.
func NewPipeline(stages Stages) Pipeline {
	if len(stages) == 0 {
		return NewNoopPipeline()
	}

	hints := NewParserHint(nil, nil, false, false, "")

	builder := NewBaseLabelsBuilderWithGrouping(nil, hints, false, false).
		WithLabelFilterHints(NewLabelFilterHints(stages))
	return &pipeline{
		stages:          stages,
		baseBuilder:     builder,
		streamPipelines: make(map[uint64]StreamPipeline),
	}
}

type streamPipeline struct {
	stages  []Stage
	builder *LabelsBuilder
}

func NewStreamPipeline(stages Stages, labelsBuilder *LabelsBuilder) StreamPipeline {
	return &streamPipeline{stages, labelsBuilder}
}

func (p *pipeline) ForStream(labels labels.Labels) StreamPipeline {
	hash := p.baseBuilder.Hash(labels)
	if res, ok := p.streamPipelines[hash]; ok {
		return res
	}
	res := NewStreamPipeline(p.stages, p.baseBuilder.ForLabels(labels, hash))
	p.streamPipelines[hash] = res
	return res
}

func (p *pipeline) Reset() {
	p.baseBuilder.Reset()
	clear(p.streamPipelines)
}

func (p *streamPipeline) ReferencedStructuredMetadata() bool {
	return p.builder.referencedStructuredMetadata
}

func (p *streamPipeline) Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (UnsafeBytes, LabelsResult, bool) {
	var ok bool
	p.builder.Reset()

	p.builder.Add(StructuredMetadataLabel, structuredMetadata.UnsafeData)

	for _, s := range p.stages {
		line, ok = s.Process(ts, line, p.builder)
		if !ok {
			return UnsafeBytes{}, nil, false
		}
	}
	return line, p.builder.LabelsResult(), true
}

func (p *streamPipeline) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (string, LabelsResult, bool) {
	// Stages only read from the line.
	lb, lr, ok := p.Process(ts, UnsafeBytes{UnsafeData: unsafeGetBytes(line)}, structuredMetadata)
	// but the returned line needs to be copied.
	return lb.SafeCopyString(), lr, ok
}

func (p *streamPipeline) LineFilter() func(line []byte) bool { return leadingLineFilter(p.stages) }

func (p *streamPipeline) BaseLabels() LabelsResult { return p.builder.currentResult }

// PipelineFilter contains a set of matchers and a pipeline that, when matched,
// causes an entry from a log stream to be skipped. Matching entries must also
// fall between 'start' and 'end', inclusive
type PipelineFilter struct {
	Start    int64
	End      int64
	Matchers []*labels.Matcher
	Pipeline Pipeline
}

// NewFilteringPipeline creates a pipeline where entries from the underlying
// log stream are filtered by pipeline filters before being passed to the
// pipeline representing the queried data. Filters are always upstream of the
// pipeline
func NewFilteringPipeline(f []PipelineFilter, p Pipeline) Pipeline {
	return &filteringPipeline{
		filters:  f,
		pipeline: p,
	}
}

type filteringPipeline struct {
	filters  []PipelineFilter
	pipeline Pipeline
}

func (p *filteringPipeline) ForStream(labels labels.Labels) StreamPipeline {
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

	return &filteringStreamPipeline{
		filters:  streamFilters,
		pipeline: p.pipeline.ForStream(labels),
	}
}

func (p *filteringPipeline) Reset() {
	p.pipeline.Reset()
}

func allMatch(matchers []*labels.Matcher, labels labels.Labels) bool {
	for _, m := range matchers {
		if !m.Matches(labels.Get(m.Name)) {
			return false
		}
	}
	return true
}

type streamFilter struct {
	start    int64
	end      int64
	pipeline StreamPipeline
}

type filteringStreamPipeline struct {
	filters  []streamFilter
	pipeline StreamPipeline
}

func (sp *filteringStreamPipeline) ReferencedStructuredMetadata() bool {
	return false
}

// LineFilter implements StreamPipeline. The filters only drop lines, so a line that the inner
// pipeline rejects is dropped whichever of them runs first.
func (sp *filteringStreamPipeline) LineFilter() func(line []byte) bool {
	return sp.pipeline.LineFilter()
}

func (sp *filteringStreamPipeline) BaseLabels() LabelsResult {
	return sp.pipeline.BaseLabels()
}

func (sp *filteringStreamPipeline) Process(ts int64, line UnsafeBytes, structuredMetadata UnsafeLabels) (UnsafeBytes, LabelsResult, bool) {
	for _, filter := range sp.filters {
		if ts < filter.start || ts > filter.end {
			continue
		}

		_, _, matches := filter.pipeline.Process(ts, line, structuredMetadata)
		if matches { // When the filter matches, don't run the next step
			return UnsafeBytes{}, nil, false
		}
	}

	return sp.pipeline.Process(ts, line, structuredMetadata)
}

func (sp *filteringStreamPipeline) ProcessString(ts int64, line string, structuredMetadata UnsafeLabels) (string, LabelsResult, bool) {
	for _, filter := range sp.filters {
		if ts < filter.start || ts > filter.end {
			continue
		}

		_, _, matches := filter.pipeline.ProcessString(ts, line, structuredMetadata)
		if matches { // When the filter matches, don't run the next step
			return "", nil, false
		}
	}

	return sp.pipeline.ProcessString(ts, line, structuredMetadata)
}

// ReduceStages reduces multiple stages into one.
func ReduceStages(stages Stages) Stage {
	if len(stages) == 0 {
		return NoopStage
	}
	return NewStageFunc(stages.RequiredLabelNames(), stages.Hints(), func(ts int64, line UnsafeBytes, lbs *LabelsBuilder) (UnsafeBytes, bool) {
		var ok bool
		for _, p := range stages {
			line, ok = p.Process(ts, line, lbs)
			if !ok {
				return UnsafeBytes{}, false
			}
		}
		return line, true
	})
}

func unsafeGetBytes(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s)) // #nosec G103 -- we know the string is not mutated -- nosemgrep: use-of-unsafe-block
}

func unsafeGetString(buf []byte) string {
	return *((*string)(unsafe.Pointer(&buf))) // #nosec G103 -- we know the string is not mutated -- nosemgrep: use-of-unsafe-block
}
