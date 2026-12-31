package log

// newLineFilterStage returns a stage that keeps the lines that f accepts.
func newLineFilterStage(f Filterer) StageFunc {
	stage := NewStageFunc(nil, lineFilterHints(), func(_ int64, line UnsafeBytes, _ *LabelsBuilder) (UnsafeBytes, bool) {
		return line, f.Filter(line.UnsafeData)
	})
	stage.matchLine = f.Filter
	return stage
}

// leadingLineFilter returns a function that reports whether a line passes every line filter that
// stages start with. It stops at the first stage that is not a line filter. It returns nil when
// stages do not start with a line filter.
func leadingLineFilter(stages Stages) func(line []byte) bool {
	var filters []func(line []byte) bool

collect:
	for _, stage := range stages {
		if stage == NoopStage {
			continue
		}
		switch s := stage.(type) {
		case StageFunc:
			if s.matchLine == nil {
				break collect
			}
			filters = append(filters, s.matchLine)
		case *IPLineFilter:
			filters = append(filters, s.Filter)
		default:
			break collect
		}
	}

	switch len(filters) {
	case 0:
		return nil
	case 1:
		return filters[0]
	}
	return func(line []byte) bool {
		for _, filter := range filters {
			if !filter(line) {
				return false
			}
		}
		return true
	}
}
