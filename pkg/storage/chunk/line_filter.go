package chunk

import (
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/logql/log"
)

// SetupLineFilterPipeline wraps p so that the lines f's LineFilterForStream rejects are
// dropped before p sees them. A nil f leaves p unchanged.
func SetupLineFilterPipeline(f Filterer, p log.Pipeline) log.Pipeline {
	if f == nil {
		return p
	}
	return &lineFilteringPipeline{filterer: f, pipeline: p}
}

// SetupLineFilterExtractor wraps e so that the lines f's LineFilterForStream rejects are
// dropped before e sees them. A nil f leaves e unchanged.
func SetupLineFilterExtractor(f Filterer, e log.SampleExtractor) log.SampleExtractor {
	if f == nil {
		return e
	}
	return &lineFilteringSampleExtractor{filterer: f, extractor: e}
}

type lineFilteringPipeline struct {
	filterer Filterer
	pipeline log.Pipeline
}

func (p *lineFilteringPipeline) ForStream(lbs labels.Labels) log.StreamPipeline {
	sp := p.pipeline.ForStream(lbs)
	drop := p.filterer.LineFilterForStream(lbs)
	if drop == nil {
		return sp
	}
	return &lineFilteringStreamPipeline{drop: drop, pipeline: sp}
}

func (p *lineFilteringPipeline) Reset() {
	p.pipeline.Reset()
}

type lineFilteringStreamPipeline struct {
	drop     func(line []byte) bool
	pipeline log.StreamPipeline
}

func (sp *lineFilteringStreamPipeline) BaseLabels() log.LabelsResult {
	return sp.pipeline.BaseLabels()
}

// LineFilter returns the filter of the inner pipeline. It does not include drop.
func (sp *lineFilteringStreamPipeline) LineFilter() func(line []byte) bool {
	return sp.pipeline.LineFilter()
}

func (sp *lineFilteringStreamPipeline) ReferencedStructuredMetadata() bool {
	return sp.pipeline.ReferencedStructuredMetadata()
}

func (sp *lineFilteringStreamPipeline) Process(ts int64, line log.UnsafeBytes, structuredMetadata log.UnsafeLabels) (resultLine log.UnsafeBytes, resultLabels log.LabelsResult, matches bool) {
	if sp.drop(line.UnsafeData) {
		return log.UnsafeBytes{}, nil, false
	}
	return sp.pipeline.Process(ts, line, structuredMetadata)
}

func (sp *lineFilteringStreamPipeline) ProcessString(ts int64, line string, structuredMetadata log.UnsafeLabels) (string, log.LabelsResult, bool) {
	if sp.drop(unsafeGetBytes(line)) {
		return "", nil, false
	}
	return sp.pipeline.ProcessString(ts, line, structuredMetadata)
}

type lineFilteringSampleExtractor struct {
	filterer  Filterer
	extractor log.SampleExtractor
}

func (e *lineFilteringSampleExtractor) ForStream(lbs labels.Labels) log.StreamSampleExtractor {
	se := e.extractor.ForStream(lbs)
	drop := e.filterer.LineFilterForStream(lbs)
	if drop == nil {
		return se
	}
	return &lineFilteringStreamExtractor{drop: drop, extractor: se}
}

type lineFilteringStreamExtractor struct {
	drop      func(line []byte) bool
	extractor log.StreamSampleExtractor
}

func (se *lineFilteringStreamExtractor) BaseLabels() log.LabelsResult {
	return se.extractor.BaseLabels()
}

// LineFilter returns the filter of the inner extractor. It does not include drop.
func (se *lineFilteringStreamExtractor) LineFilter() func(line []byte) bool {
	return se.extractor.LineFilter()
}

func (se *lineFilteringStreamExtractor) ReferencedStructuredMetadata() bool {
	return se.extractor.ReferencedStructuredMetadata()
}

func (se *lineFilteringStreamExtractor) Process(ts int64, line log.UnsafeBytes, structuredMetadata log.UnsafeLabels) (log.ExtractedSample, bool) {
	if se.drop(line.UnsafeData) {
		return log.ExtractedSample{}, false
	}
	return se.extractor.Process(ts, line, structuredMetadata)
}

func (se *lineFilteringStreamExtractor) ProcessString(ts int64, line string, structuredMetadata log.UnsafeLabels) (log.ExtractedSample, bool) {
	if se.drop(unsafeGetBytes(line)) {
		return log.ExtractedSample{}, false
	}
	return se.extractor.ProcessString(ts, line, structuredMetadata)
}
