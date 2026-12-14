package labelaccess

import (
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v4/pkg/util/constants"
)

// excludeInternalStreams returns a copy of matchers with `__aggregated_metric__=""` and
// `__pattern__=""` appended, unless an equal matcher for that label is already present.
func excludeInternalStreams(matchers []*labels.Matcher) []*labels.Matcher {
	out := make([]*labels.Matcher, 0, len(matchers)+2)
	out = append(out, matchers...)
	for _, name := range []string{constants.AggregatedMetricLabel, constants.PatternLabel} {
		excluded := false
		for _, m := range matchers {
			if m.Name == name && m.Type == labels.MatchEqual && m.Value == "" {
				excluded = true
				break
			}
		}
		if !excluded {
			out = append(out, labels.MustNewMatcher(labels.MatchEqual, name, ""))
		}
	}
	return out
}
