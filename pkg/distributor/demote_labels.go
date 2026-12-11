package distributor

import (
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
)

// demoteLabels moves the labels listed in the tenant's aggregated_labels limit from the labels of each
// stream to its structured metadata, and merges the streams that then have the same labels. It
// makes streams that differ only in labels with many distinct values one stream.
//
// A stream that has demoted labels loses them and gets the label __aggregated__, whose value lists
// the names of the demoted labels in the order of the limit, separated by commas. Each demoted
// label is added to the entries of the stream as a resource attribute, so structured metadata that
// an entry or scope already has with the same name takes precedence.
//
// The stage runs after validation and the rate limit, so that the policy, the retention and the
// limits of a stream are resolved from, and charged for, the labels the client sent. Streams are
// merged only when they also have the same policy, so that the stages that follow apply the
// limits of a policy to the entries of the policy only. The merged stream keeps the retention
// of the first stream.
//
// Streams that Loki writes for its own use are left alone. It returns the streams in the order of
// their first appearance, with the resources of the streams edited in place.
func (d *Distributor) demoteLabels(tenantID string, accepted []acceptedStream) []acceptedStream {
	names := d.validator.AggregatedLabels(tenantID)
	if len(names) == 0 {
		return accepted
	}

	type identity struct{ labels, policy string }
	var merged map[identity]int
	result := make([]acceptedStream, 0, len(accepted))
	for _, a := range accepted {
		if constants.IsInternalStream(a.lbs.Has) || !demoteStreamLabels(&a, names) {
			result = append(result, a)
			continue
		}

		id := identity{a.stream.Labels, a.policy}
		if i, ok := merged[id]; ok {
			result[i].merge(a)
			continue
		}
		if merged == nil {
			merged = make(map[identity]int)
		}
		merged[id] = len(result)
		result = append(result, a)
	}
	return result
}

// demoteStreamLabels moves the labels called names from the labels of a to the structured
// metadata of its entries. It returns false, and leaves a as it is, if a has none of them.
func demoteStreamLabels(a *acceptedStream, names []string) bool {
	builder := labels.NewBuilder(a.lbs)
	var (
		demoted      []logproto.LabelAdapter
		demotedNames []string
	)
	for _, name := range names {
		// A name that is listed twice is gone after its first occurrence.
		value := builder.Get(name)
		if value == "" {
			continue
		}
		builder.Del(name)
		demoted = append(demoted, logproto.LabelAdapter{Name: name, Value: value})
		demotedNames = append(demotedNames, name)
	}
	if len(demoted) == 0 {
		return false
	}

	a.lbs = builder.Set(constants.AggregatedLabel, strings.Join(demotedNames, ",")).Labels()
	a.stream.Labels = a.lbs.String()
	a.stream.Hash = labels.StableHash(a.lbs)

	// Resources without attributes share demoted, which is never written to. Capping it makes
	// sure that nobody appends to it either.
	demoted = slices.Clip(demoted)
	size := util.StructuredMetadataSize(demoted)
	for i := range a.stream.ResourceLogs {
		resource := &a.stream.ResourceLogs[i]
		if len(resource.Attrs) == 0 {
			resource.Attrs = demoted
		} else {
			resource.Attrs = slices.Concat(resource.Attrs, demoted)
		}
		for j := range resource.ScopeLogs {
			a.stats.expandedSize += len(resource.ScopeLogs[j].Entries) * size
		}
	}
	// unexpandedSize stays as it is: the rate limit has charged it already, and it does not
	// charge for labels, which is what the demoted ones were.
	return true
}

// merge adds the entries and sizes of other to a. Both must have the same labels and policy.
func (a *acceptedStream) merge(other acceptedStream) {
	a.stream.ResourceLogs = append(a.stream.ResourceLogs, other.stream.ResourceLogs...)
	a.stats.entriesKept += other.stats.entriesKept
	a.stats.unexpandedSize += other.stats.unexpandedSize
	a.stats.expandedSize += other.stats.expandedSize
}
