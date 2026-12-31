package chunk

import (
	"bytes"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/log"
)

// dropLinesFilterer checks only the lines of streams with checked="true", and drops the ones
// that contain "drop".
type dropLinesFilterer struct{}

func (dropLinesFilterer) ShouldFilter(labels.Labels) bool             { return false }
func (dropLinesFilterer) ShouldFilterReadingLines(labels.Labels) bool { return false }
func (dropLinesFilterer) RequiredLabelNames() []string                { return nil }
func (dropLinesFilterer) PushableLabelMatchers() []*labels.Matcher    { return nil }

func (dropLinesFilterer) LineFilterForStream(stream labels.Labels) func([]byte) bool {
	if stream.Get("checked") != "true" {
		return nil
	}
	return func(line []byte) bool { return bytes.Contains(line, []byte("drop")) }
}

// resetPipeline records whether Reset was called.
type resetPipeline struct {
	log.Pipeline
	resetCalled bool
}

func (p *resetPipeline) Reset() { p.resetCalled = true }

func TestSetupLineFilterPipeline(t *testing.T) {
	checked := labels.FromStrings("checked", "true")
	unchecked := labels.FromStrings("checked", "false")

	tests := []struct {
		name   string
		stream labels.Labels
		line   string
		want   bool
	}{
		{"checked stream, line kept", checked, "keep me", true},
		{"checked stream, line dropped", checked, "drop me", false},
		{"unchecked stream, line kept", unchecked, "drop me", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := SetupLineFilterPipeline(dropLinesFilterer{}, log.NewNoopPipeline())

			line, _, ok := p.ForStream(tt.stream).Process(0, log.UnsafeBytes{UnsafeData: []byte(tt.line)}, log.UnsafeLabels{})
			require.Equal(t, tt.want, ok)
			if ok {
				require.Equal(t, tt.line, line.SafeCopyString())
			}

			lineStr, _, ok := p.ForStream(tt.stream).ProcessString(0, tt.line, log.UnsafeLabels{})
			require.Equal(t, tt.want, ok)
			if ok {
				require.Equal(t, tt.line, lineStr)
			}
		})
	}

	t.Run("nil filterer leaves the pipeline unchanged", func(t *testing.T) {
		inner := log.NewNoopPipeline()
		require.Equal(t, inner, SetupLineFilterPipeline(nil, inner))
	})

	t.Run("unchecked stream gets the inner stream pipeline", func(t *testing.T) {
		inner := log.NewNoopPipeline()
		p := SetupLineFilterPipeline(dropLinesFilterer{}, inner)
		require.Equal(t, inner.ForStream(unchecked), p.ForStream(unchecked))
	})

	t.Run("reset reaches the inner pipeline", func(t *testing.T) {
		inner := &resetPipeline{Pipeline: log.NewNoopPipeline()}
		SetupLineFilterPipeline(dropLinesFilterer{}, inner).Reset()
		require.True(t, inner.resetCalled)
	})
}

func TestSetupLineFilterExtractor(t *testing.T) {
	checked := labels.FromStrings("checked", "true")
	unchecked := labels.FromStrings("checked", "false")

	tests := []struct {
		name   string
		stream labels.Labels
		line   string
		want   bool
	}{
		{"checked stream, line kept", checked, "keep me", true},
		{"checked stream, line dropped", checked, "drop me", false},
		{"unchecked stream, line kept", unchecked, "drop me", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
			require.NoError(t, err)
			e := SetupLineFilterExtractor(dropLinesFilterer{}, inner)

			sample, ok := e.ForStream(tt.stream).Process(0, log.UnsafeBytes{UnsafeData: []byte(tt.line)}, log.UnsafeLabels{})
			require.Equal(t, tt.want, ok)
			if ok {
				require.Equal(t, 1.0, sample.Value)
			}

			sample, ok = e.ForStream(tt.stream).ProcessString(0, tt.line, log.UnsafeLabels{})
			require.Equal(t, tt.want, ok)
			if ok {
				require.Equal(t, 1.0, sample.Value)
			}
		})
	}

	t.Run("nil filterer leaves the extractor unchanged", func(t *testing.T) {
		inner, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
		require.NoError(t, err)
		require.Equal(t, inner, SetupLineFilterExtractor(nil, inner))
	})
}

func TestSetupLineFilter_LineFilter(t *testing.T) {
	keep, err := log.NewFilter("keep", log.LineMatchEqual)
	require.NoError(t, err)
	stages := log.Stages{keep.ToStage()}
	extractor, err := log.NewLineSampleExtractor(log.CountExtractor, stages, nil, false, false)
	require.NoError(t, err)
	checked := labels.FromStrings("checked", "true")

	for name, filter := range map[string]func([]byte) bool{
		"pipeline":  SetupLineFilterPipeline(dropLinesFilterer{}, log.NewPipeline(stages)).ForStream(checked).LineFilter(),
		"extractor": SetupLineFilterExtractor(dropLinesFilterer{}, extractor).ForStream(checked).LineFilter(),
	} {
		t.Run(name, func(t *testing.T) {
			require.True(t, filter([]byte("keep")))
			require.False(t, filter([]byte("other")))
		})
	}
}
