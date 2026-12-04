package distributor

import (
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/validation"
)

const demoteTestTenant = "tenant"

func newDemotingDistributor(t *testing.T, demoted ...string) *Distributor {
	t.Helper()
	limits := &validation.Limits{}
	flagext.DefaultValues(limits)
	limits.AggregatedLabels = demoted
	require.NoError(t, limits.Validate())
	overrides, err := validation.NewOverrides(*limits, nil)
	require.NoError(t, err)
	validator, err := NewValidator(overrides, nil)
	require.NoError(t, err)
	return &Distributor{validator: validator}
}

func demoteTestStream(lbs labels.Labels, policy string, entries ...logproto.Entry) acceptedStream {
	stream := *logproto.FromStream(logproto.Stream{Labels: lbs.String(), Hash: labels.StableHash(lbs), Entries: entries})
	var size int
	for i := range entries {
		size += util.EntryTotalSize(&entries[i])
	}
	return acceptedStream{
		stream: stream,
		lbs:    lbs,
		policy: policy,
		stats:  streamStats{entriesKept: len(entries), unexpandedSize: size, expandedSize: size},
	}
}

func demoteTestEntry(line string, metadata ...string) logproto.Entry {
	entry := logproto.Entry{Timestamp: time.Unix(0, 0), Line: line}
	for i := 0; i < len(metadata); i += 2 {
		entry.StructuredMetadata = append(entry.StructuredMetadata, logproto.LabelAdapter{Name: metadata[i], Value: metadata[i+1]})
	}
	return entry
}

// flatMetadata returns the structured metadata of each entry of s, as it is written to an ingester.
func flatMetadata(s acceptedStream) [][]logproto.LabelAdapter {
	var out [][]logproto.LabelAdapter
	for _, e := range s.stream.FlatView().Entries {
		out = append(out, e.StructuredMetadata)
	}
	return out
}

func TestDemoteLabels_MergesStreams(t *testing.T) {
	d := newDemotingDistributor(t, "pod")

	got := d.demoteLabels(demoteTestTenant, []acceptedStream{
		demoteTestStream(labels.FromStrings("env", "prod", "pod", "pod-okai2a"), "", demoteTestEntry("a")),
		demoteTestStream(labels.FromStrings("env", "prod", "pod", "pod-iew8aa"), "", demoteTestEntry("b"), demoteTestEntry("c")),
		demoteTestStream(labels.FromStrings("env", "prod", "pod", "pod-ieb2iu"), "", demoteTestEntry("d")),
	})

	want := labels.FromStrings("env", "prod", constants.AggregatedLabel, "pod")
	require.Len(t, got, 1)
	require.Equal(t, want, got[0].lbs)
	require.Equal(t, want.String(), got[0].stream.Labels)
	require.Equal(t, labels.StableHash(want), got[0].stream.Hash)
	require.Equal(t, 4, got[0].stream.EntryCount())
	require.Equal(t, 4, got[0].stats.entriesKept)

	flat := got[0].stream.FlatView()
	require.Equal(t, want.String(), flat.Labels)
	var lines, pods []string
	for _, e := range flat.Entries {
		lines = append(lines, e.Line)
		require.Len(t, e.StructuredMetadata, 1)
		require.Equal(t, "pod", e.StructuredMetadata[0].Name)
		pods = append(pods, e.StructuredMetadata[0].Value)
	}
	require.Equal(t, []string{"a", "b", "c", "d"}, lines)
	require.Equal(t, []string{"pod-okai2a", "pod-iew8aa", "pod-iew8aa", "pod-ieb2iu"}, pods)
}

func TestDemoteLabels_AggregatedLabelListsDemotedLabels(t *testing.T) {
	for _, tc := range []struct {
		name    string
		demoted []string
		lbs     labels.Labels
		want    labels.Labels
	}{
		{
			name:    "all of them, in the order of the limit",
			demoted: []string{"pod", "k8s_pod_name"},
			lbs:     labels.FromStrings("env", "prod", "pod", "a", "k8s_pod_name", "b"),
			want:    labels.FromStrings("env", "prod", constants.AggregatedLabel, "pod,k8s_pod_name"),
		},
		{
			name:    "order of the limit, not of the labels",
			demoted: []string{"pod", "k8s_pod_name"},
			lbs:     labels.FromStrings("k8s_pod_name", "b", "pod", "a"),
			want:    labels.FromStrings(constants.AggregatedLabel, "pod,k8s_pod_name"),
		},
		{
			name:    "only the ones the stream has",
			demoted: []string{"pod", "k8s_pod_name", "instance"},
			lbs:     labels.FromStrings("env", "prod", "k8s_pod_name", "b"),
			want:    labels.FromStrings("env", "prod", constants.AggregatedLabel, "k8s_pod_name"),
		},
		{
			name:    "a name listed twice",
			demoted: []string{"pod", "pod"},
			lbs:     labels.FromStrings("env", "prod", "pod", "a"),
			want:    labels.FromStrings("env", "prod", constants.AggregatedLabel, "pod"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDemotingDistributor(t, tc.demoted...)
			got := d.demoteLabels(demoteTestTenant, []acceptedStream{demoteTestStream(tc.lbs, "", demoteTestEntry("line"))})
			require.Len(t, got, 1)
			require.Equal(t, tc.want, got[0].lbs)
			require.Equal(t, tc.want.String(), got[0].stream.Labels)

			// Every demoted label is in the metadata of the entry, with its value.
			metadata := flatMetadata(got[0])
			require.Len(t, metadata, 1)
			for _, name := range tc.demoted {
				if tc.lbs.Has(name) {
					require.Contains(t, metadata[0], logproto.LabelAdapter{Name: name, Value: tc.lbs.Get(name)})
				}
			}
		})
	}
}

func TestDemoteLabels_LeavesStreamsAlone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		demoted []string
		lbs     labels.Labels
	}{
		{name: "nothing is demoted", lbs: labels.FromStrings("env", "prod", "pod", "a")},
		{name: "the stream has none of the labels", demoted: []string{"pod"}, lbs: labels.FromStrings("env", "prod")},
		{
			name:    "the stream is internal",
			demoted: []string{"service_name"},
			lbs:     labels.FromStrings("service_name", "a", constants.PatternLabel, "true"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDemotingDistributor(t, tc.demoted...)
			in := demoteTestStream(tc.lbs, "", demoteTestEntry("line"))
			want := demoteTestStream(tc.lbs, "", demoteTestEntry("line"))

			got := d.demoteLabels(demoteTestTenant, []acceptedStream{in})
			require.Equal(t, []acceptedStream{want}, got)
		})
	}
}

func TestDemoteLabels_KeepsOrderAndUnrelatedStreams(t *testing.T) {
	d := newDemotingDistributor(t, "pod")

	got := d.demoteLabels(demoteTestTenant, []acceptedStream{
		demoteTestStream(labels.FromStrings("app", "b", "pod", "1"), "", demoteTestEntry("b1")),
		demoteTestStream(labels.FromStrings("app", "c"), "", demoteTestEntry("c")),
		demoteTestStream(labels.FromStrings("app", "a", "pod", "1"), "", demoteTestEntry("a1")),
		demoteTestStream(labels.FromStrings("app", "b", "pod", "2"), "", demoteTestEntry("b2")),
	})

	var lbs []string
	for _, s := range got {
		lbs = append(lbs, s.stream.Labels)
	}
	require.Equal(t, []string{
		`{__aggregated__="pod", app="b"}`,
		`{app="c"}`,
		`{__aggregated__="pod", app="a"}`,
	}, lbs)
	require.Equal(t, 2, got[0].stream.EntryCount())
}

func TestDemoteLabels_DoesNotMergeAcrossPolicies(t *testing.T) {
	d := newDemotingDistributor(t, "pod")

	got := d.demoteLabels(demoteTestTenant, []acceptedStream{
		demoteTestStream(labels.FromStrings("env", "prod", "pod", "1"), "alpha", demoteTestEntry("a1")),
		demoteTestStream(labels.FromStrings("env", "prod", "pod", "2"), "beta", demoteTestEntry("b")),
		demoteTestStream(labels.FromStrings("env", "prod", "pod", "3"), "alpha", demoteTestEntry("a2")),
	})

	require.Len(t, got, 2)
	require.Equal(t, "alpha", got[0].policy)
	require.Equal(t, 2, got[0].stream.EntryCount())
	require.Equal(t, "beta", got[1].policy)
	require.Equal(t, 1, got[1].stream.EntryCount())
	require.Equal(t, got[0].stream.Labels, got[1].stream.Labels)
}

func TestDemoteLabels_ExistingMetadataTakesPrecedence(t *testing.T) {
	d := newDemotingDistributor(t, "pod")

	got := d.demoteLabels(demoteTestTenant, []acceptedStream{demoteTestStream(
		labels.FromStrings("env", "prod", "pod", "from-label"),
		"",
		demoteTestEntry("has pod", "pod", "from-entry"),
		demoteTestEntry("has other", "trace_id", "abc"),
	)})

	require.Len(t, got, 1)
	require.Equal(t, [][]logproto.LabelAdapter{
		{{Name: "pod", Value: "from-entry"}},
		{{Name: "trace_id", Value: "abc"}, {Name: "pod", Value: "from-label"}},
	}, flatMetadata(got[0]))
}

func TestDemoteLabels_KeepsSharedAttributes(t *testing.T) {
	d := newDemotingDistributor(t, "pod")

	in := demoteTestStream(labels.FromStrings("env", "prod", "pod", "a"), "", demoteTestEntry("line"))
	in.stream.ResourceLogs[0].Attrs = []logproto.LabelAdapter{{Name: "region", Value: "eu"}}
	shared := in.stream.ResourceLogs[0].Attrs

	got := d.demoteLabels(demoteTestTenant, []acceptedStream{in})

	require.Len(t, got, 1)
	require.ElementsMatch(t, []logproto.LabelAdapter{{Name: "region", Value: "eu"}, {Name: "pod", Value: "a"}}, flatMetadata(got[0])[0])
	require.Equal(t, []logproto.LabelAdapter{{Name: "region", Value: "eu"}}, shared, "the attributes of the client's resource must not change")
}

func TestDemoteLabels_Stats(t *testing.T) {
	d := newDemotingDistributor(t, "pod")

	a := demoteTestStream(labels.FromStrings("env", "prod", "pod", "a"), "", demoteTestEntry("12345"), demoteTestEntry("123"))
	b := demoteTestStream(labels.FromStrings("env", "prod", "pod", "bb"), "", demoteTestEntry("1"))
	unexpanded := a.stats.unexpandedSize + b.stats.unexpandedSize

	got := d.demoteLabels(demoteTestTenant, []acceptedStream{a, b})

	require.Len(t, got, 1)
	require.Equal(t, streamStats{
		entriesKept: 3,
		// The rate limit has charged these already, and does not charge for labels.
		unexpandedSize: unexpanded,
		// Each entry carries its pod name: len("pod") + len("a") for two entries and len("pod") + len("bb") for one.
		expandedSize: unexpanded + 2*len("poda") + len("podbb"),
	}, got[0].stats)
}
