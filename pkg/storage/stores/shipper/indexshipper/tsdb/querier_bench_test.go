package tsdb

import (
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

// BenchmarkPostingsForMatchers measures PostingsForMatchers on a synthetic
// index with a high-cardinality label (pod: one value per series).
func BenchmarkPostingsForMatchers(b *testing.B) {
	reader, err := (index.MmapOptions{}).OpenReader(buildIndex(b))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, reader.Close()) })

	m := labels.MustNewMatcher
	cases := []struct {
		name     string
		matchers []*labels.Matcher
	}{
		{
			// Builds the list of every pod value: the l!="" path.
			name:     "pod_not_empty",
			matchers: []*labels.Matcher{m(labels.MatchNotEqual, "pod", "")},
		},
		{
			name: "pod_not_empty_then_no_match",
			matchers: []*labels.Matcher{
				m(labels.MatchNotEqual, "pod", ""),
				m(labels.MatchEqual, "namespace", "does-not-exist"),
			},
		},
		{
			name: "no_match_then_pod_not_empty",
			matchers: []*labels.Matcher{
				m(labels.MatchEqual, "namespace", "does-not-exist"),
				m(labels.MatchNotEqual, "pod", ""),
			},
		},
		{
			name: "pod_regexp_no_match",
			matchers: []*labels.Matcher{
				m(labels.MatchNotEqual, "pod", ""),
				m(labels.MatchRegexp, "pod", "nothing-.+"),
			},
		},
		{
			name: "match_all_regexp_and_equal",
			matchers: []*labels.Matcher{
				m(labels.MatchRegexp, "pod", ".*"),
				m(labels.MatchEqual, "namespace", "namespace-a000"),
			},
		},
	}

	for _, shard := range []struct {
		name   string
		filter index.FingerprintFilter
	}{{"unsharded", nil}, {"shard_1_of_16", index.NewShard(1, 16)}} {
		for _, tc := range cases {
			b.Run(tc.name+"/"+shard.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					p, err := PostingsForMatchers(reader, shard.filter, tc.matchers...)
					if err != nil {
						b.Fatal(err)
					}
					p.Close()
				}
			})
		}
	}
}
