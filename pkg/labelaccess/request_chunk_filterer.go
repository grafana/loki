package labelaccess

import (
	"context"
	"slices"

	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v4/pkg/labelaccess/types"
	"github.com/grafana/loki/v4/pkg/logql/log/logfmt"
	"github.com/grafana/loki/v4/pkg/storage/chunk"
	"github.com/grafana/loki/v4/pkg/util/constants"
	util_log "github.com/grafana/loki/v4/pkg/util/log"
)

type RequestChunkFilterer struct{}

func (r *RequestChunkFilterer) ForRequest(ctx context.Context) chunk.Filterer {
	f := filtererForRequest(ctx)
	if f == nil {
		// Return nil chunk.Filterer instead of (*ChunkFilterer)(nil)
		// to avoid typed nil wrapped in interface issues.
		return nil
	}
	return f
}

// filtererForRequest extracts LBAC policies from the context and returns a ChunkFilterer.
// It returns nil, which disables filtering, when the context has no policy for
// the tenant or when it cannot read the policies or the tenant.
func filtererForRequest(ctx context.Context) *ChunkFilterer {
	// Extract policies from context
	instancePolicyMap, err := ExtractLabelMatchersContext(ctx)
	if err != nil {
		if err == errNoMatcherSource {
			// No LBAC policies, return nil (no filtering)
			return nil
		}
		_ = level.Debug(util_log.Logger).Log("msg", "unable to find instance policy map in context", "err", err)
		return nil
	}

	instanceName, err := user.ExtractOrgID(ctx)
	if err != nil {
		_ = level.Debug(util_log.Logger).Log("msg", "unable to find instance name", "err", err)
		return nil
	}

	policies, exist := instancePolicyMap[instanceName]
	if !exist {
		return nil
	}

	// Store in ChunkFilterer
	cf := ChunkFilterer{
		policies: policies,
	}
	cf.loadMatchers()

	return &cf
}

type ChunkFilterer struct {
	policies []*types.LabelPolicy
	matchers map[string]*labels.Matcher
}

func (c *ChunkFilterer) loadMatchers() {
	matchers := make(map[string]*labels.Matcher)
	for _, p := range c.policies {
		for _, lm := range p.Selector {
			matcher, err := types.LabelMatcherToPromLabel(lm)
			if err != nil {
				// This shouldn't happen: log it and do not match
				_ = level.Debug(util_log.Logger).Log("msg", "unable to encode matcher as prometheus matcher", "err", err)
				break
			}

			matchers[lm.GoString()] = matcher
		}
	}
	c.matchers = matchers
}

func (c *ChunkFilterer) ShouldFilter(metric labels.Labels) bool {
	if c.policyRejects(metric) {
		return true
	}
	// Pattern ingester streams carry their labels in the log body, so aren't compatible
	// with LBAC policies unless we are reading the log body and can apply the policies
	// at that point.
	return len(c.policies) > 0 && (metric.Get(constants.AggregatedMetricLabel) != "" || metric.Get(constants.PatternLabel) != "")
}

// ShouldFilterReadingLines is ShouldFilter for callers that read a stream's log lines.
// Aggregated metrics streams are permitted, and must be later filtered when the log
// lines are read to apply LBAC policies.
func (c *ChunkFilterer) ShouldFilterReadingLines(metric labels.Labels) bool {
	if c.policyRejects(metric) {
		return true
	}
	return len(c.policies) > 0 && metric.Get(constants.PatternLabel) != ""
}

// LineFilterForStream implements chunk.Filterer. Aggregated metrics streams carry the labels
// of the stream they summarise within the log body, formatted as logfmt. This is used to apply
// LBAC policies as aggregated metrics log lines are read, which requires parsing the logfmt.
func (c *ChunkFilterer) LineFilterForStream(stream labels.Labels) func(line []byte) bool {
	if len(c.policies) == 0 || stream.Get(constants.AggregatedMetricLabel) == "" {
		return nil
	}

	var (
		dec     = logfmt.NewDecoder(nil)
		builder = labels.NewScratchBuilder(8)
	)
	return func(line []byte) bool {
		builder.Reset()
		var seenTS, seenBytes, seenCount bool
		dec.Reset(line)
		for dec.ScanKeyval() {
			key := dec.Key()
			// The fixed fields come first, so skip only their first occurrence: a later
			// one is a label of the summarised stream.
			switch {
			case !seenTS && string(key) == "ts":
				seenTS = true
				continue
			case !seenBytes && string(key) == "bytes":
				seenBytes = true
				continue
			case !seenCount && string(key) == "count":
				seenCount = true
				continue
			}
			builder.Add(string(key), string(dec.Value()))
		}
		// Fail closed for invalid logfmt. This should only happen for the old format.
		if dec.Err() != nil {
			return true
		}
		builder.Sort()
		return c.policyRejects(builder.Labels())
	}
}

// policyRejects reports whether the stream matches none of the policies.
func (c *ChunkFilterer) policyRejects(metric labels.Labels) bool {
	if len(c.policies) == 0 {
		return false
	}

	if len(c.matchers) == 0 {
		c.loadMatchers()
	}

	for _, p := range c.policies {
		// For one selector all must match
		matching := true
		for _, lm := range p.Selector {
			labelValue := metric.Get(lm.Name)

			matcher, ok := c.matchers[lm.GoString()]
			if !ok {
				// This shouldn't happen: log it and do not match
				_ = level.Debug(util_log.Logger).Log("msg", "unable to find matcher as prometheus matcher", "name", lm.Name)
				matching = false
				break
			}

			if !matcher.Matches(labelValue) {
				matching = false
				break
			}
		}
		// If any of the selectors match we should not filter
		if matching {
			return false
		}
	}
	return true
}

func (c *ChunkFilterer) RequiredLabelNames() []string {
	if len(c.policies) == 0 {
		return nil
	}
	// Needed to allow `ShouldFilter` and `ShouldFilterReadingLines` to filter these streams
	labelNames := map[string]struct{}{
		constants.AggregatedMetricLabel: {},
		constants.PatternLabel:          {},
	}
	for _, p := range c.policies {
		for _, lm := range p.Selector {
			labelNames[lm.Name] = struct{}{}
		}
	}

	names := make([]string, 0, len(labelNames))
	for k := range labelNames {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}
