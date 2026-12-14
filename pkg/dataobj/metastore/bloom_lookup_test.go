package metastore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/go-logfmt/logfmt"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/uploader"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

// bloomLookupSections is the number of logs sections in the first index object of the fixture of
// the bloom lookup tests.
const bloomLookupSections = 6

func TestBloomLookupModeFromContext(t *testing.T) {
	cases := []struct {
		name string
		tags string
		want bloomLookupMode
	}{
		{name: "selects the current mode when the request has no tag", tags: "", want: bloomLookupCurrent},
		{name: "selects the current mode when the request has other tags only", tags: "source=grafana,feature=beta", want: bloomLookupCurrent},
		{name: "selects the skip mode for the tag bloom-mode=skip", tags: "bloom-mode=skip", want: bloomLookupSkip},
		{name: "selects the lazy mode for the tag bloom-mode=lazy", tags: "bloom-mode=lazy", want: bloomLookupLazy},
		{name: "selects the current mode for the tag bloom-mode=current", tags: "bloom-mode=current", want: bloomLookupCurrent},
		{name: "selects the lazy mode among other tags", tags: "source=grafana,bloom-ab=batch1,bloom-mode=lazy,feature=beta", want: bloomLookupLazy},
		{name: "ignores the case of the key and of the value", tags: "Bloom-Mode=SKIP", want: bloomLookupSkip},
		{name: "ignores the spaces around a tag", tags: "bloom-ab=batch1, bloom-mode=lazy", want: bloomLookupLazy},
		{name: "accepts an underscore in the key", tags: "bloom_mode=lazy", want: bloomLookupLazy},
		{name: "accepts a key with no separator", tags: "bloommode=lazy", want: bloomLookupLazy},
		{name: "accepts a dot in a key with capitals", tags: "Bloom.Mode=skip", want: bloomLookupSkip},
		{name: "accepts the same value twice", tags: "bloom-mode=lazy,bloom_mode=LAZY", want: bloomLookupLazy},
		{name: "does not read a tag that only ends with the name of the tag", tags: "not-bloom-mode=skip", want: bloomLookupCurrent},
		{name: "does not read a tag whose value names the mode only", tags: "source=bloom-mode", want: bloomLookupCurrent},
		{name: "does not read a tag whose value holds the name of the tag after other characters", tags: "Source=grafana,feature=nobloom-mode=1", want: bloomLookupCurrent},
		{name: "does not read a tag whose value was sanitized into one word with the name of the tag", tags: "url=x_bloom-mode=skip", want: bloomLookupCurrent},
		{name: "does not read a tag whose value holds a word that names another key", tags: "Source=grafana,team=bloom mode=fast", want: bloomLookupCurrent},
		{name: "does not read a tag whose value holds a later word that only ends with the name of the tag", tags: "Source=grafana,team=a nobloom-mode=1", want: bloomLookupCurrent},
		{name: "does not read a tag whose first word of the value holds the tag", tags: "source=bloom-mode=skip", want: bloomLookupCurrent},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.tags != "" {
				ctx = httpreq.InjectQueryTags(ctx, tc.tags)
			}

			got, _, err := bloomLookupModeFromContext(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	errorCases := []struct {
		name string
		tags string
		want string
	}{
		{name: "returns an error for a value that is not a mode", tags: "bloom-mode=fast", want: `unknown value "fast" of the query tag bloom-mode, want one of current, skip, lazy`},
		{name: "returns an error for a misspelled value", tags: "bloom-mode=lazzy", want: `unknown value "lazzy" of the query tag bloom-mode, want one of current, skip, lazy`},
		{name: "returns an error for a tag with an empty value", tags: "bloom-mode=", want: `unknown value "" of the query tag bloom-mode, want one of current, skip, lazy`},
		{name: "returns an error for a tag with no value", tags: "source=grafana,bloom-mode", want: `unknown value "" of the query tag bloom-mode, want one of current, skip, lazy`},
		{name: "returns an error for a value with a second equal sign", tags: "bloom-mode=lazy=skip", want: `unknown value "lazy=skip" of the query tag bloom-mode, want one of current, skip, lazy`},
		{name: "returns an error for two different values", tags: "bloom-mode=lazy,bloom_mode=skip", want: "the query tag bloom-mode has two different values: lazy and skip"},
		{name: "returns an error for a tag after a space instead of a comma", tags: "source=test bloom-mode=skip", want: `the query tag bloom-mode is not separated by a comma from the tag "source"`},
		{name: "returns an error for a tag after a flag that has no value", tags: "flag bloom-mode=skip", want: `the query tag bloom-mode is not separated by a comma from the tag "flag"`},
		{name: "returns an error for a tag that has a spaced key after a flag", tags: "foo bloom mode=skip", want: `the query tag bloom-mode is not separated by a comma from the tag "foo"`},
		{name: "returns an error for a tag in the value of a second tag", tags: "source=test,bloom-ab=batch1 bloom-mode=lazy", want: `the query tag bloom-mode is not separated by a comma from the tag "bloom-ab"`},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := bloomLookupModeFromContext(httpreq.InjectQueryTags(t.Context(), tc.tags))
			require.EqualError(t, err, tc.want)

			_, isUserError := errors.AsType[serverutil.UserError](err)
			require.True(t, isUserError, "the query frontend must not retry the error")
		})
	}
}

func TestBloomLookupRequestFromContext(t *testing.T) {
	t.Run("returns the current mode and no tag for a request with no query tags", func(t *testing.T) {
		got, err := bloomLookupRequestFromContext(t.Context())

		require.NoError(t, err)
		require.Equal(t, bloomLookupRequest{mode: bloomLookupCurrent}, got)
	})

	t.Run("returns the current mode and no tag for a request with other tags", func(t *testing.T) {
		got, err := bloomLookupRequestFromContext(httpreq.InjectQueryTags(t.Context(), "source=grafana"))

		require.NoError(t, err)
		require.Equal(t, bloomLookupRequest{mode: bloomLookupCurrent, queryTags: "source=grafana"}, got)
	})

	t.Run("returns the mode, the tag and the query tags for a request with a bloom-mode tag", func(t *testing.T) {
		got, err := bloomLookupRequestFromContext(httpreq.InjectQueryTags(t.Context(), "source=grafana,bloom-mode=lazy"))

		require.NoError(t, err)
		require.Equal(t, bloomLookupRequest{mode: bloomLookupLazy, tagged: true, queryTags: "source=grafana,bloom-mode=lazy"}, got)
	})

	t.Run("returns the error of a bloom-mode tag that holds no mode", func(t *testing.T) {
		_, err := bloomLookupRequestFromContext(httpreq.InjectQueryTags(t.Context(), "bloom-mode=lazzy"))

		require.EqualError(t, err, `unknown value "lazzy" of the query tag bloom-mode, want one of current, skip, lazy`)
	})
}

func TestBloomLookupEnumNames(t *testing.T) {
	requireDistinctNames := func(t *testing.T, names []string) {
		t.Helper()

		seen := make(map[string]struct{}, len(names))
		for i, name := range names {
			require.NotEmpty(t, name, "the name at position %d", i)
			require.NotContains(t, seen, name)
			seen[name] = struct{}{}
		}
	}

	t.Run("gives each bloom lookup mode a distinct name that selects it", func(t *testing.T) {
		requireDistinctNames(t, bloomLookupModeNames[:])

		for mode := range bloomLookupModeCount {
			got, _, err := bloomLookupModeFromContext(httpreq.InjectQueryTags(t.Context(), bloomModeTag+"="+mode.String()))
			require.NoError(t, err)
			require.Equal(t, mode, got)
		}
	})

	t.Run("gives each predicate outcome a distinct name", func(t *testing.T) {
		requireDistinctNames(t, predicateOutcomeNames[:])
	})

	t.Run("gives each phase a distinct name", func(t *testing.T) {
		requireDistinctNames(t, bloomPhaseNames[:])
	})
}

func TestBloomLookupMode_readMode(t *testing.T) {
	t.Run("reads the filters in the reader in the current mode", func(t *testing.T) {
		require.Equal(t, postings.BloomReadEager, bloomLookupCurrent.readMode())
	})

	t.Run("reads the filters in the scanner in the lazy mode", func(t *testing.T) {
		require.Equal(t, postings.BloomReadLazy, bloomLookupLazy.readMode())
	})

	t.Run("panics in the skip mode, which reads no filter", func(t *testing.T) {
		require.Panics(t, func() { bloomLookupSkip.readMode() })
	})
}

func TestEqualityPredicateNames(t *testing.T) {
	t.Run("returns the names of the equality predicates once each, in order", func(t *testing.T) {
		got := equalityPredicateNames([]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "level", "error"),
			labels.MustNewMatcher(labels.MatchRegexp, "user", "a.*"),
			labels.MustNewMatcher(labels.MatchEqual, "pod", "a"),
			labels.MustNewMatcher(labels.MatchEqual, "level", "info"),
			labels.MustNewMatcher(labels.MatchNotEqual, "trace_id", "x"),
		})
		require.Equal(t, []string{"level", "pod"}, got)
	})

	t.Run("returns no name when there is no equality predicate", func(t *testing.T) {
		require.Empty(t, equalityPredicateNames(nil))
		require.Empty(t, equalityPredicateNames([]*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "user", "a.*")}))
	})

	t.Run("skips an equality predicate with an empty value, which no bloom filter can judge", func(t *testing.T) {
		require.Empty(t, equalityPredicateNames([]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "level", "")}))
	})
}

func TestPredicateAdmission_outcome(t *testing.T) {
	section := func(index int64) postings.SectionRef {
		return postings.SectionRef{ObjectPath: "obj", SectionIndex: index}
	}
	set := func(sections ...postings.SectionRef) map[postings.SectionRef]struct{} {
		out := make(map[postings.SectionRef]struct{}, len(sections))
		for _, s := range sections {
			out[s] = struct{}{}
		}
		return out
	}

	eager := &predicateAdmission{bloomHitSections: set(section(1)), labelNameHitSections: set(section(2))}
	lazy := &predicateAdmission{bloomHitSections: set(section(1)), labelNameHitSections: set(section(2)), bloomRowSections: set(section(1), section(3))}
	emptyLazy := &predicateAdmission{bloomHitSections: set(), labelNameHitSections: set(), bloomRowSections: set()}

	cases := []struct {
		name      string
		admission *predicateAdmission
		section   postings.SectionRef
		want      predicateOutcome
	}{
		{name: "returns stream_label for a section with a label row of the name", admission: eager, section: section(2), want: outcomeStreamLabel},
		{name: "returns pass for a section with a bloom hit", admission: eager, section: section(1), want: outcomePass},
		{name: "returns fail for another section of an eager admission, which cannot tell the reason", admission: eager, section: section(3), want: outcomeFail},
		{name: "returns stream_label for a section with a label row in a lazy admission", admission: lazy, section: section(2), want: outcomeStreamLabel},
		{name: "returns pass for a section with a bloom hit in a lazy admission", admission: lazy, section: section(1), want: outcomePass},
		{name: "returns filter_negative for a section with a bloom row and no hit", admission: lazy, section: section(3), want: outcomeFilterNegative},
		{name: "returns no_row for a section with no bloom row", admission: lazy, section: section(4), want: outcomeNoRow},
		{name: "returns no_row for every section of a lazy admission with no bloom row, which is not an eager one", admission: emptyLazy, section: section(1), want: outcomeNoRow},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.admission.outcome(tc.section))
		})
	}
}

func TestAdmissionLoadStats_validate(t *testing.T) {
	valid := func(mode bloomLookupMode) admissionLoadStats {
		stats := admissionLoadStats{mode: mode, indexObjects: 2, postingsSections: 3, labelNamesBytes: 10, bloomBytes: 20, bloomHitSections: 1, labelNameHitSections: 1}
		if mode == bloomLookupLazy {
			stats.bloomRows, stats.filterBytes, stats.maxFilterBytes, stats.bloomRowSections = 3, 30, 20, 2
		}
		return stats
	}

	for _, mode := range []bloomLookupMode{bloomLookupCurrent, bloomLookupLazy} {
		t.Run("accepts consistent stats of the "+mode.String()+" mode", func(t *testing.T) {
			stats := valid(mode)

			require.NoError(t, stats.validate())
		})
	}

	cases := []struct {
		name   string
		mode   bloomLookupMode
		mutate func(*admissionLoadStats)
		want   string
	}{
		{name: "rejects the skip mode, which loads no admission", mode: bloomLookupSkip, mutate: func(*admissionLoadStats) {}, want: "the 1 bloom lookup mode loads no admission"},
		{name: "rejects a negative byte count", mode: bloomLookupCurrent, mutate: func(s *admissionLoadStats) { s.bloomBytes = -1 }, want: "bloom bytes is negative: -1"},
		{name: "rejects a negative section count", mode: bloomLookupCurrent, mutate: func(s *admissionLoadStats) { s.bloomHitSections = -1 }, want: "sections with a bloom hit is negative: -1"},
		{name: "rejects a negative phase", mode: bloomLookupCurrent, mutate: func(s *admissionLoadStats) { s.phases[phaseScan] = -time.Nanosecond }, want: "the scan phase is negative: -1ns"},
		{name: "rejects a largest filter above the sum of the filters", mode: bloomLookupLazy, mutate: func(s *admissionLoadStats) { s.maxFilterBytes = 31 }, want: "the largest filter (31 bytes) is above the sum of the filters (30 bytes)"},
		{name: "rejects bloom rows in the current mode", mode: bloomLookupCurrent, mutate: func(s *admissionLoadStats) { s.bloomRows = 1 }, want: "the current mode counts no bloom row, but the stats hold 1 rows, 0 filter bytes and 0 sections with a row"},
		{name: "rejects a bloom hit in a section with no bloom row", mode: bloomLookupLazy, mutate: func(s *admissionLoadStats) { s.bloomHitSections = 3 }, want: "sections with a bloom hit (3) are above sections with a bloom row (2)"},
		{name: "rejects fewer bloom rows than sections with a row", mode: bloomLookupLazy, mutate: func(s *admissionLoadStats) { s.bloomRows = 1 }, want: "bloom rows (1) are below sections with a bloom row (2)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stats := valid(tc.mode)
			tc.mutate(&stats)

			require.EqualError(t, stats.validate(), tc.want)
		})
	}
}

func TestRunLookupStats_validate(t *testing.T) {
	stats := func(outcomes map[predicateOutcome]int) runLookupStats {
		s := runLookupStats{equalPredicates: 1, candidateSections: 3, keptSectionsWithoutBloom: 2, keptSections: 1}
		for outcome, count := range outcomes {
			s.outcomes[outcome] = count
		}
		return s
	}

	t.Run("accepts consistent stats of the current mode", func(t *testing.T) {
		s := stats(map[predicateOutcome]int{outcomeStreamLabel: 1, outcomePass: 1, outcomeFail: 1})

		require.NoError(t, s.validate(bloomLookupCurrent))
	})

	t.Run("accepts the outcomes of an admission that a lazy load made in the current mode", func(t *testing.T) {
		s := stats(map[predicateOutcome]int{outcomePass: 1, outcomeNoRow: 1, outcomeFilterNegative: 1})

		require.NoError(t, s.validate(bloomLookupCurrent))
	})

	t.Run("accepts the outcomes of an admission that an eager load made in the lazy mode", func(t *testing.T) {
		s := stats(map[predicateOutcome]int{outcomePass: 1, outcomeFail: 2})

		require.NoError(t, s.validate(bloomLookupLazy))
	})

	t.Run("accepts consistent stats of the skip mode", func(t *testing.T) {
		s := runLookupStats{equalPredicates: 2, candidateSections: 3, keptSectionsWithoutBloom: 2, keptSections: 2}
		s.outcomes[outcomeSkipped] = 6

		require.NoError(t, s.validate(bloomLookupSkip))
	})

	cases := []struct {
		name   string
		mode   bloomLookupMode
		stats  runLookupStats
		mutate func(*runLookupStats)
		want   string
	}{
		{name: "rejects a negative outcome count", mode: bloomLookupCurrent, stats: stats(map[predicateOutcome]int{outcomePass: 4, outcomeFail: -1}), want: "the count of the fail outcome is negative: -1"},
		{name: "rejects the skipped outcome in the current mode", mode: bloomLookupCurrent, stats: stats(map[predicateOutcome]int{outcomeSkipped: 3}), want: "the current mode cannot have the skipped outcome, but the count is 3"},
		{name: "rejects the pass outcome in the skip mode", mode: bloomLookupSkip, stats: stats(map[predicateOutcome]int{outcomePass: 3}), want: "the skip mode cannot have the pass outcome, but the count is 3"},
		{name: "rejects a negative count of kept sections", mode: bloomLookupCurrent, stats: stats(map[predicateOutcome]int{outcomePass: 3}), mutate: func(s *runLookupStats) { s.keptSections = -1 }, want: "kept sections is negative: -1"},
		{name: "rejects more kept sections than kept sections without the bloom lookup", mode: bloomLookupCurrent, stats: stats(map[predicateOutcome]int{outcomePass: 3}), mutate: func(s *runLookupStats) { s.keptSections = 3 }, want: "kept sections without the bloom lookup (2) is below kept sections (3)"},
		{name: "rejects more kept sections without the bloom lookup than candidates", mode: bloomLookupCurrent, stats: stats(map[predicateOutcome]int{outcomePass: 3}), mutate: func(s *runLookupStats) { s.keptSectionsWithoutBloom = 4 }, want: "candidate sections (3) is below kept sections without the bloom lookup (4)"},
		{name: "rejects outcomes that differ from the candidates times the predicates", mode: bloomLookupCurrent, stats: stats(map[predicateOutcome]int{outcomePass: 2}), want: "the outcomes (2) differ from the candidate sections (3) times the equality predicates (1)"},
		{name: "rejects a skip mode that removes a section", mode: bloomLookupSkip, stats: stats(map[predicateOutcome]int{outcomeSkipped: 3}), want: "the skip mode removes no section, but kept sections (1) differ from kept sections without the bloom lookup (2)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.stats
			if tc.mutate != nil {
				tc.mutate(&s)
			}

			require.EqualError(t, s.validate(tc.mode), tc.want)
		})
	}
}

func TestObjectMetastore_SectionsFromIndexRun_BloomLookup(t *testing.T) {
	levelMatcher := func(value string) []*labels.Matcher {
		return []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "level", value)}
	}
	userMatcher := func(value string) []*labels.Matcher {
		return []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "user", value)}
	}
	appMatcher := func(value string) []*labels.Matcher {
		return []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", value)}
	}
	join := func(matchers ...[]*labels.Matcher) []*labels.Matcher {
		var out []*labels.Matcher
		for _, m := range matchers {
			out = append(out, m...)
		}
		return out
	}

	t.Run("returns the same sections in the current and the lazy mode, and every section in the skip mode", func(t *testing.T) {
		cases := []struct {
			name       string
			predicates []*labels.Matcher
			want       []string

			// allowsFalsePositives is set for a value that a filter of 20,000 values can match by
			// chance. The test then requires the sections of want and allows more, as long as the
			// modes agree.
			allowsFalsePositives bool
		}{
			{name: "returns obj-0 and obj-1 for a value that two sections hold", predicates: levelMatcher("error"), want: []string{"obj-0", "obj-1"}},
			{name: "returns obj-0 to obj-4 for a value that five sections hold", predicates: levelMatcher("info"), want: []string{"obj-0", "obj-1", "obj-2", "obj-3", "obj-4"}},
			{name: "returns no section for a value that no section holds", predicates: levelMatcher("trace"), want: nil},
			{name: "returns obj-2 for a value of a large filter that one section holds", predicates: userMatcher("needle"), want: []string{"obj-2"}, allowsFalsePositives: true},
			{name: "returns obj-2 for two columns", predicates: join(levelMatcher("info"), userMatcher("needle")), want: []string{"obj-2"}, allowsFalsePositives: true},
			{name: "returns obj-0 and obj-1 for a stream label and a value that two sections hold", predicates: join(appMatcher("foo"), levelMatcher("error")), want: []string{"obj-0", "obj-1"}},
			{
				name:       "ignores a regex predicate on another column",
				predicates: join(levelMatcher("error"), []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "user", "anonymous.*")}),
				want:       []string{"obj-0", "obj-1"},
			},
			{
				name:       "ignores a not-equal predicate on another column",
				predicates: join(levelMatcher("error"), []*labels.Matcher{labels.MustNewMatcher(labels.MatchNotEqual, "user", "someone")}),
				want:       []string{"obj-0", "obj-1"},
			},
		}

		fixture := newBloomLookupFixture(t)
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				current := fixture.sections(t, "bloom-mode=current", tc.predicates)
				lazy := fixture.sections(t, "bloom-mode=lazy", tc.predicates)

				require.Equal(t, current, lazy, "the lazy mode must return the sections of the current mode")
				require.Equal(t, current, fixture.sections(t, "", tc.predicates), "a request with no tag runs the current mode")
				require.Equal(t, fixture.allSections(), fixture.sections(t, "bloom-mode=skip", tc.predicates))

				if tc.allowsFalsePositives {
					for _, want := range tc.want {
						require.Contains(t, current, want)
					}
					return
				}
				require.Equal(t, tc.want, current)
			})
		}
	})

	for _, mode := range []string{"current", "lazy"} {
		t.Run("the "+mode+" mode counts the candidate and the pruned sections", func(t *testing.T) {
			fixture := newBloomLookupFixture(t)
			fixture.sections(t, "bloom-mode="+mode, levelMatcher("error"))

			require.Equal(t, float64(bloomLookupSections), fixture.counter(t, fixture.metrics().sections, mode, sectionOutcomeCandidate))
			require.Equal(t, float64(4), fixture.counter(t, fixture.metrics().sections, mode, sectionOutcomePruned))
			require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().runLookups, mode, "true"))
			require.Zero(t, fixture.counter(t, fixture.metrics().runLookups, mode, "false"))
			require.Equal(t, uint64(1), histogramCount(t, fixture.metrics().runLookupSeconds.WithLabelValues(mode)))
		})
	}

	for _, mode := range []string{"current", "lazy"} {
		t.Run("the "+mode+" mode does not count as pruned a section that the time window removes anyway", func(t *testing.T) {
			fixture := newBloomLookupFixture(t, withSectionOutsideWindow())
			got := fixture.sections(t, "bloom-mode="+mode, levelMatcher("error"))

			require.Equal(t, []string{"obj-0", "obj-1"}, got)
			require.Equal(t, float64(bloomLookupSections+1), fixture.counter(t, fixture.metrics().sections, mode, sectionOutcomeCandidate), "obj-6 passes the stream matchers")
			require.Equal(t, float64(4), fixture.counter(t, fixture.metrics().sections, mode, sectionOutcomePruned), "obj-6 rejects error too, but the time window removes it")
		})
	}

	for _, mode := range []string{"current", "lazy"} {
		t.Run("the "+mode+" mode does not count as pruned a section that passes the filter and that the time window removes", func(t *testing.T) {
			fixture := newBloomLookupFixture(t, withSectionOutsideWindow())
			got := fixture.sections(t, "bloom-mode="+mode, levelMatcher("info"))

			require.Equal(t, []string{"obj-0", "obj-1", "obj-2", "obj-3", "obj-4"}, got)
			require.Equal(t, float64(bloomLookupSections+1), fixture.counter(t, fixture.metrics().sections, mode, sectionOutcomeCandidate))
			require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().sections, mode, sectionOutcomePruned), "only obj-5 has no level column, and obj-6 holds info")
		})
	}

	t.Run("counts a run lookup as pruned only when the bloom lookup removes a section", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=current", userMatcher("anonymous"))

		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().runLookups, "current", "false"), "every section holds anonymous")
		require.Zero(t, fixture.counter(t, fixture.metrics().runLookups, "current", "true"))
		require.Zero(t, fixture.counter(t, fixture.metrics().sections, "current", sectionOutcomePruned))

		fixture.sections(t, "bloom-mode=current", levelMatcher("info"))

		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().runLookups, "current", "true"), "obj-5 has no level column")
		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().sections, "current", sectionOutcomePruned))
	})

	t.Run("counts every section as a stream label outcome and prunes none for a predicate on a stream label", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		got := fixture.sections(t, "bloom-mode=lazy", appMatcher("foo"))

		require.Equal(t, fixture.allSections(), got)
		require.Equal(t, float64(bloomLookupSections), fixture.counter(t, fixture.metrics().predicateOutcomes, "lazy", "stream_label"))
		require.Zero(t, fixture.counter(t, fixture.metrics().sections, "lazy", sectionOutcomePruned))
	})

	t.Run("tells a missing bloom row from a rejecting filter in the lazy mode only", func(t *testing.T) {
		current := newBloomLookupFixture(t)
		current.sections(t, "bloom-mode=current", levelMatcher("error"))

		require.Equal(t, float64(2), current.counter(t, current.metrics().predicateOutcomes, "current", "pass"))
		require.Equal(t, float64(4), current.counter(t, current.metrics().predicateOutcomes, "current", "fail"))
		require.Zero(t, current.counter(t, current.metrics().predicateOutcomes, "current", "no_row"))
		require.Zero(t, current.counter(t, current.metrics().predicateOutcomes, "current", "filter_negative"))

		lazy := newBloomLookupFixture(t)
		lazy.sections(t, "bloom-mode=lazy", levelMatcher("error"))

		require.Equal(t, float64(2), lazy.counter(t, lazy.metrics().predicateOutcomes, "lazy", "pass"))
		require.Equal(t, float64(3), lazy.counter(t, lazy.metrics().predicateOutcomes, "lazy", "filter_negative"), "obj-2 to obj-4 have a level filter without error")
		require.Equal(t, float64(1), lazy.counter(t, lazy.metrics().predicateOutcomes, "lazy", "no_row"), "obj-5 has no level column")
		require.Zero(t, lazy.counter(t, lazy.metrics().predicateOutcomes, "lazy", "fail"))
	})

	t.Run("counts the outcome of every predicate of two predicates, without stopping at the first that fails", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		got := fixture.sections(t, "bloom-mode=lazy", join(levelMatcher("info"), userMatcher("needle")))

		require.Contains(t, got, "obj-2")
		outcomes := fixture.metrics().predicateOutcomes
		pass := fixture.counter(t, outcomes, "lazy", "pass")
		filterNegative := fixture.counter(t, outcomes, "lazy", "filter_negative")
		require.Equal(t, float64(1), fixture.counter(t, outcomes, "lazy", "no_row"), "obj-5 has no level column")
		require.Zero(t, fixture.counter(t, outcomes, "lazy", "fail"))
		require.Equal(t, float64(2*bloomLookupSections-1), pass+filterNegative, "every other pair of a section and a predicate has a filter")
		require.GreaterOrEqual(t, pass, float64(6), "level info in obj-0 to obj-4, and the needle in obj-2")
		require.LessOrEqual(t, filterNegative, float64(5), "five sections lack the needle, and a filter can match it by chance")
	})

	t.Run("loads no admission in the skip mode and counts every pair of a section and a predicate as skipped", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		got := fixture.sections(t, "bloom-mode=skip", join(appMatcher("foo"), levelMatcher("error")))

		require.Equal(t, fixture.allSections(), got)
		require.Equal(t, float64(2*bloomLookupSections), fixture.counter(t, fixture.metrics().predicateOutcomes, "skip", "skipped"), "the mode cannot tell a stream label from a column")
		require.Zero(t, fixture.counter(t, fixture.metrics().predicateOutcomes, "skip", "stream_label"))
		require.Zero(t, fixture.counter(t, fixture.metrics().sections, "skip", sectionOutcomePruned))
		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().runLookups, "skip", "false"))
		for _, mode := range []string{"current", "lazy"} {
			require.Zero(t, fixture.counter(t, fixture.metrics().admissionLoads, mode), mode)
		}
	})

	t.Run("downloads fewer bloom bytes in the lazy mode when the name column has one page", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=current", levelMatcher("error"))
		fixture.sections(t, "bloom-mode=lazy", levelMatcher("error"))

		current := fixture.counter(t, fixture.metrics().downloadedBytes, "current", readerBloom)
		lazy := fixture.counter(t, fixture.metrics().downloadedBytes, "lazy", readerBloom)
		require.Positive(t, lazy)
		require.Less(t, lazy*3, current, "current %v B, lazy %v B", current, lazy)
	})

	t.Run("reports the bytes of the reader of the stream label names for a predicate on a stream label", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=current", join(appMatcher("foo"), levelMatcher("error")))

		require.Positive(t, fixture.counter(t, fixture.metrics().downloadedBytes, "current", readerLabelNames))
	})

	t.Run("reports no byte of the reader of the stream label names when no predicate names a stream label", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=current", levelMatcher("error"))

		require.Zero(t, fixture.counter(t, fixture.metrics().downloadedBytes, "current", readerLabelNames))
		require.Positive(t, fixture.counter(t, fixture.metrics().downloadedBytes, "current", readerBloom))
	})

	t.Run("reports the layout of the index object and the time of each phase of a load", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=lazy", levelMatcher("error"))

		metrics := fixture.metrics()
		require.Equal(t, float64(1), fixture.counter(t, metrics.admissionLoads, "lazy"))
		require.Equal(t, uint64(1), histogramCount(t, metrics.indexObjects), "one observation for the load")
		require.Equal(t, float64(1), histogramSum(t, metrics.indexObjects), "one index object")
		require.Equal(t, uint64(1), histogramCount(t, metrics.bloomSectionBytes))
		require.Positive(t, histogramSum(t, metrics.bloomSectionBytes))
		require.Equal(t, float64(7), histogramSum(t, metrics.bloomFilterPages), "one page for the level filters, and one for each user filter")
		require.Equal(t, float64(1), histogramSum(t, metrics.bloomNamePages))

		for phase := range bloomPhaseCount {
			observer := metrics.phaseSeconds.WithLabelValues("lazy", phase.String())
			require.Equal(t, uint64(1), histogramCount(t, observer), phase.String())
			require.Positive(t, histogramSum(t, observer), "the phase %s took time", phase)
		}
	})

	t.Run("counts the sections of the admission by kind in the lazy mode", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=lazy", join(appMatcher("foo"), levelMatcher("error")))

		sections := fixture.metrics().admissionSections
		require.Equal(t, float64(bloomLookupSections), fixture.counter(t, sections, "lazy", admissionKindLabelNameHit), "the load of app=foo")
		require.Equal(t, float64(2), fixture.counter(t, sections, "lazy", admissionKindBloomHit), "obj-0 and obj-1 hold level=error")
		require.Equal(t, float64(5), fixture.counter(t, sections, "lazy", admissionKindBloomRow), "obj-0 to obj-4 have a level row")
	})

	t.Run("counts no section with a bloom row in the current mode", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=current", levelMatcher("error"))

		sections := fixture.metrics().admissionSections
		require.Equal(t, float64(2), fixture.counter(t, sections, "current", admissionKindBloomHit))
		require.Zero(t, fixture.counter(t, sections, "current", admissionKindBloomRow))
	})

	t.Run("reports one load for each index run and the sums of both", func(t *testing.T) {
		fixture := newBloomLookupFixture(t, withSecondIndexObject())
		got := fixture.sections(t, "bloom-mode=lazy", levelMatcher("error"))

		require.Equal(t, []string{"obj-0", "obj-1"}, got, "objb-0 to objb-2 have no level column")
		require.Equal(t, float64(2), fixture.counter(t, fixture.metrics().admissionLoads, "lazy"), "each index object is a run of its own")
		require.Equal(t, float64(2), fixture.counter(t, fixture.metrics().runLookups, "lazy", "true"))
		require.Equal(t, float64(bloomLookupSections+3), fixture.counter(t, fixture.metrics().sections, "lazy", sectionOutcomeCandidate))
		require.Equal(t, float64(4+3), fixture.counter(t, fixture.metrics().sections, "lazy", sectionOutcomePruned))
		require.Equal(t, uint64(2), histogramCount(t, fixture.metrics().indexObjects), "one observation for each load")
		require.Equal(t, uint64(2), histogramCount(t, fixture.metrics().bloomSectionBytes))
	})

	t.Run("counts a logs section once when several shard buckets list it", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), tenantID)
		observe := func(value string, streamID int64, bucket uint32, at time.Time) postings.LabelObservation {
			return postings.LabelObservation{
				ObjectPath: "obj-a", SectionIndex: 0, ColumnName: "app", LabelValue: value,
				StreamID: streamID, Time: postings.At(at), ShardBucket: bucket,
			}
		}
		bucket := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, bucket.Close()) })
		createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			observe("foo-1", 1, 3, now.Add(-30*time.Second)),
			observe("foo-2", 2, 20, now.Add(30*time.Second)),
		})
		m, _, _ := newTestMetastore(bucket)
		request := SectionsRequest{
			Start:      now.Add(-time.Hour),
			End:        now.Add(time.Hour),
			Matchers:   []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "foo-.*")},
			Predicates: levelMatcher("error"),
		}

		sections, _, err := m.SectionsFromIndexRun(ctx, request, prunedRunOf(ctx, t, m, request))

		require.NoError(t, err)
		require.Empty(t, sections, "no bloom row holds level=error")
		metrics := m.metrics.bloomLookup
		require.Equal(t, float64(1), testutil.ToFloat64(metrics.sections.WithLabelValues("current", sectionOutcomeCandidate)), "the section sits in two shard buckets")
		require.Equal(t, float64(1), testutil.ToFloat64(metrics.sections.WithLabelValues("current", sectionOutcomePruned)))
		require.Equal(t, float64(1), testutil.ToFloat64(metrics.predicateOutcomes.WithLabelValues("current", "fail")))
	})

	noPredicateCases := []struct {
		name       string
		predicates []*labels.Matcher
	}{
		{name: "reports nothing for a request with no predicate", predicates: nil},
		{name: "reports nothing for a request with a regex predicate only", predicates: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "level", "err.*")}},
		{name: "reports nothing for a request with a not-equal predicate only", predicates: []*labels.Matcher{labels.MustNewMatcher(labels.MatchNotEqual, "level", "info")}},
		{name: "reports nothing for a request with an equal predicate with an empty value", predicates: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "level", "")}},
		{name: "reports nothing for a request with a regex and a not-equal predicate", predicates: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "level", "err.*"), labels.MustNewMatcher(labels.MatchNotEqual, "user", "x")}},
	}
	for _, tc := range noPredicateCases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newBloomLookupFixture(t)
			fixture.sections(t, "bloom-mode=lazy", tc.predicates)

			require.Zero(t, fixture.counter(t, fixture.metrics().sections, "lazy", sectionOutcomeCandidate))
			require.Zero(t, fixture.counter(t, fixture.metrics().runLookups, "lazy", "false"))
			require.Zero(t, fixture.counter(t, fixture.metrics().admissionLoads, "lazy"))
			require.Zero(t, histogramCount(t, fixture.metrics().indexObjects))
			require.NotContains(t, fixture.logs.String(), "bloom run lookup stats")
			require.NotContains(t, fixture.logs.String(), "bloom admission load stats")
		})
	}

	t.Run("reports nothing when the read of the index object fails", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		require.NoError(t, fixture.indexBucket.Delete(t.Context(), fixture.indexPaths[0]))

		_, err := fixture.resolve(httpreq.InjectQueryTags(fixture.ctx, "bloom-mode=lazy"), fixture.request(levelMatcher("error")))

		require.ErrorContains(t, err, fixture.indexPaths[0])
		require.Zero(t, fixture.counter(t, fixture.metrics().sections, "lazy", sectionOutcomeCandidate))
		require.Zero(t, fixture.counter(t, fixture.metrics().runLookups, "lazy", "true"))
		require.Zero(t, fixture.counter(t, fixture.metrics().admissionLoads, "lazy"))
		require.Zero(t, histogramCount(t, fixture.metrics().indexObjects))
		require.NotContains(t, fixture.logs.String(), "bloom run lookup stats")
		require.NotContains(t, fixture.logs.String(), "bloom admission load stats")
	})

	for _, mode := range []string{"current", "lazy"} {
		t.Run("returns the error of a failed filter page download and reports nothing in the "+mode+" mode", func(t *testing.T) {
			fixture := newBloomLookupFixture(t)
			m := NewObjectMetastore(&failingFilterPagesBucket{Bucket: fixture.bucket}, Config{}, log.NewNopLogger(), prometheus.NewRegistry())
			failing := &bloomLookupFixture{metastore: m, ctx: fixture.ctx}

			_, err := failing.resolve(httpreq.InjectQueryTags(fixture.ctx, "bloom-mode="+mode), fixture.request(userMatcher("needle")))

			require.ErrorContains(t, err, "object store unavailable")
			require.Zero(t, testutil.ToFloat64(m.metrics.bloomLookup.admissionLoads.WithLabelValues(mode)))
			require.Zero(t, testutil.ToFloat64(m.metrics.bloomLookup.runLookups.WithLabelValues(mode, "true")))
			require.Zero(t, testutil.ToFloat64(m.metrics.bloomLookup.runLookups.WithLabelValues(mode, "false")))
		})
	}

	t.Run("fails the request with an invalid request error for a value of the bloom-mode tag that is not a mode", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)

		_, err := fixture.resolve(httpreq.InjectQueryTags(fixture.ctx, "bloom-mode=lazzy"), fixture.request(levelMatcher("error")))

		require.ErrorIs(t, err, ErrInvalidRequest)
		require.ErrorContains(t, err, `unknown value "lazzy" of the query tag bloom-mode, want one of current, skip, lazy`)
		_, isUserError := errors.AsType[serverutil.UserError](err)
		require.True(t, isUserError, "the query frontend must not retry the error")
		require.Zero(t, fixture.counter(t, fixture.metrics().runLookups, "current", "true"), "the request must not run in the current mode")
		require.Zero(t, fixture.counter(t, fixture.metrics().admissionLoads, "current"))
	})

	t.Run("selects the lazy mode for a key with an underscore", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom_mode=lazy", levelMatcher("error"))

		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().runLookups, "lazy", "true"))
		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().admissionLoads, "lazy"))
	})
}

func TestObjectMetastore_SectionsFromIndexRun_BloomLookupCache(t *testing.T) {
	level := func(value string) []*labels.Matcher {
		return []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "level", value)}
	}

	t.Run("loads the admission once for two requests with the same predicate", func(t *testing.T) {
		fixture := newBloomLookupFixture(t, withResolverCache())

		fixture.sections(t, "bloom-mode=current", level("error"))
		fixture.sections(t, "bloom-mode=current", level("error"))

		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().admissionLoads, "current"))
		require.Equal(t, float64(2), fixture.counter(t, fixture.metrics().runLookups, "current", "true"), "each request reports its lookup")
		require.Equal(t, float64(2*4), fixture.counter(t, fixture.metrics().sections, "current", sectionOutcomePruned))
	})

	t.Run("loads an admission again for another value of the predicate", func(t *testing.T) {
		fixture := newBloomLookupFixture(t, withResolverCache())

		fixture.sections(t, "bloom-mode=current", level("error"))
		fixture.sections(t, "bloom-mode=current", level("info"))

		require.Equal(t, float64(2), fixture.counter(t, fixture.metrics().admissionLoads, "current"))
	})

	t.Run("reads the admission of an eager load in a lazy request, so it cannot tell a missing row from a rejecting filter", func(t *testing.T) {
		fixture := newBloomLookupFixture(t, withResolverCache())

		fixture.sections(t, "bloom-mode=current", level("error"))
		got := fixture.sections(t, "bloom-mode=lazy", level("error"))

		require.Equal(t, []string{"obj-0", "obj-1"}, got)
		require.Zero(t, fixture.counter(t, fixture.metrics().admissionLoads, "lazy"), "the cache holds the admission")
		outcomes := fixture.metrics().predicateOutcomes
		require.Equal(t, float64(2), fixture.counter(t, outcomes, "lazy", "pass"))
		require.Equal(t, float64(4), fixture.counter(t, outcomes, "lazy", "fail"))
		require.Zero(t, fixture.counter(t, outcomes, "lazy", "no_row"))
		require.Zero(t, fixture.counter(t, outcomes, "lazy", "filter_negative"))
	})

	t.Run("reads the admission of a lazy load in a current request, so it tells a missing row from a rejecting filter", func(t *testing.T) {
		fixture := newBloomLookupFixture(t, withResolverCache())

		fixture.sections(t, "bloom-mode=lazy", level("error"))
		got := fixture.sections(t, "bloom-mode=current", level("error"))

		require.Equal(t, []string{"obj-0", "obj-1"}, got)
		require.Zero(t, fixture.counter(t, fixture.metrics().admissionLoads, "current"), "the cache holds the admission")
		outcomes := fixture.metrics().predicateOutcomes
		require.Equal(t, float64(2), fixture.counter(t, outcomes, "current", "pass"))
		require.Equal(t, float64(3), fixture.counter(t, outcomes, "current", "filter_negative"))
		require.Equal(t, float64(1), fixture.counter(t, outcomes, "current", "no_row"))
		require.Zero(t, fixture.counter(t, outcomes, "current", "fail"))
	})

	t.Run("loads no admission in the skip mode, and leaves the cache to the other modes", func(t *testing.T) {
		fixture := newBloomLookupFixture(t, withResolverCache())

		fixture.sections(t, "bloom-mode=skip", level("error"))
		got := fixture.sections(t, "bloom-mode=current", level("error"))

		require.Equal(t, []string{"obj-0", "obj-1"}, got, "the skip request must not leave a wrong admission in the cache")
		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().admissionLoads, "current"))
	})
}

func TestObjectMetastore_SectionsFromIndexRun_BloomLookupLogs(t *testing.T) {
	level := func(value string) []*labels.Matcher {
		return []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "level", value)}
	}

	t.Run("writes no line for a request with no bloom-mode tag", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "source=test", level("error"))
		fixture.sections(t, "", level("error"))

		require.NotContains(t, fixture.logs.String(), "bloom run lookup stats")
		require.NotContains(t, fixture.logs.String(), "bloom admission load stats")
		require.Equal(t, float64(2), fixture.counter(t, fixture.metrics().runLookups, "current", "true"), "the metrics count the requests with no tag")
	})

	t.Run("writes one line for the run lookup, with no predicate value", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "source=test,bloom-mode=lazy", level("a-value-that-the-line-must-not-hold"))

		require.Equal(t, 1, bytes.Count(fixture.logs.Bytes(), []byte("bloom run lookup stats")))
		require.NotContains(t, fixture.logs.String(), "a-value-that-the-line-must-not-hold")

		line := parseLogLine(t, fixture.logs.String(), "bloom run lookup stats")
		require.Equal(t, tenantID, line["org_id"])
		require.Equal(t, "lazy", line["mode"])
		require.Equal(t, "level", line["predicates"])
		require.Equal(t, "source=test,bloom-mode=lazy", line["query_tags"])
		require.Equal(t, "6", line["candidate_sections"])
		require.Equal(t, "0", line["kept_sections"])
		require.Equal(t, "6", line["pruned_sections"])
		require.Equal(t, "5", line["outcome_filter_negative"])
		require.Equal(t, "1", line["outcome_no_row"])
		require.Equal(t, "0", line["outcome_fail"])
		for outcome := range predicateOutcomeCount {
			require.Equal(t, strconv.FormatInt(int64(fixture.counter(t, fixture.metrics().predicateOutcomes, "lazy", outcome.String())), 10), line["outcome_"+outcome.String()], outcome.String())
		}

		duration, err := time.ParseDuration(line["duration"])
		require.NoError(t, err)
		require.Equal(t, histogramSum(t, fixture.metrics().runLookupSeconds.WithLabelValues("lazy")), duration.Seconds())
	})

	t.Run("writes one line for the load of the admission, with no predicate value", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "source=test,bloom-mode=lazy", level("a-value-that-the-line-must-not-hold"))

		require.Equal(t, 1, bytes.Count(fixture.logs.Bytes(), []byte("bloom admission load stats")))

		line := parseLogLine(t, fixture.logs.String(), "bloom admission load stats")
		require.Equal(t, tenantID, line["org_id"])
		require.Equal(t, "lazy", line["mode"])
		require.Equal(t, "level", line["predicate"])
		require.Equal(t, "source=test,bloom-mode=lazy", line["query_tags"])
		require.Equal(t, "1", line["index_objects"])
		require.Equal(t, "2", line["postings_sections"], "one section of label rows and one of bloom rows")
		require.Equal(t, "1", line["bloom_sections"])
		require.Equal(t, "7", line["bloom_filter_pages"], "one page for the level filters, and one for each user filter")
		require.Equal(t, "1", line["bloom_name_pages"])
		require.Equal(t, "5", line["bloom_rows"], "obj-0 to obj-4 have a level row")
		require.Equal(t, "5", line["bloom_row_sections"])
		require.Equal(t, "0", line["bloom_hit_sections"])
		require.Equal(t, "0", line["label_name_hit_sections"])

		for _, field := range []string{"bloom_filter_bytes", "max_filter_bytes", "index_bloom_bytes", "bloom_section_bytes"} {
			value, err := strconv.ParseInt(line[field], 10, 64)
			require.NoError(t, err, field)
			require.Positive(t, value, field)
		}
		downloaded := func(reader string) string {
			return strconv.FormatInt(int64(fixture.counter(t, fixture.metrics().downloadedBytes, "lazy", reader)), 10)
		}
		require.Equal(t, downloaded(readerLabelNames), line["index_label_names_bytes"])
		require.Equal(t, downloaded(readerBloom), line["index_bloom_bytes"])
		require.Equal(t, strconv.FormatInt(int64(histogramSum(t, fixture.metrics().bloomSectionBytes)), 10), line["bloom_section_bytes"])
		maxFilter, _ := strconv.ParseInt(line["max_filter_bytes"], 10, 64)
		totalFilters, _ := strconv.ParseInt(line["bloom_filter_bytes"], 10, 64)
		require.LessOrEqual(t, maxFilter, totalFilters)
		require.LessOrEqual(t, totalFilters, 5*maxFilter, "five level rows")

		for phase := range bloomPhaseCount {
			phaseDuration, err := time.ParseDuration(line["phase_"+phase.String()])
			require.NoError(t, err, phase.String())
			require.Equal(t, histogramSum(t, fixture.metrics().phaseSeconds.WithLabelValues("lazy", phase.String())), phaseDuration.Seconds(), phase.String())
		}
	})

	t.Run("writes the current mode, and no bloom row, for a request with the current tag", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=current", []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "level", "error"),
			labels.MustNewMatcher(labels.MatchEqual, "user", "needle"),
		})

		line := parseLogLine(t, fixture.logs.String(), "bloom run lookup stats")
		require.Equal(t, "current", line["mode"])
		require.Equal(t, "level,user", line["predicates"])
		for _, field := range []string{"outcome_no_row", "outcome_filter_negative"} {
			require.Equal(t, "0", line[field], "the current mode leaves %s at zero", field)
		}
		require.Equal(t, 2, bytes.Count(fixture.logs.Bytes(), []byte("bloom admission load stats")), "one load for each predicate")
	})

	t.Run("writes the skip mode and loads no admission for a request with the skip tag", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		fixture.sections(t, "bloom-mode=skip", level("error"))

		line := parseLogLine(t, fixture.logs.String(), "bloom run lookup stats")
		require.Equal(t, "skip", line["mode"])
		require.Equal(t, "6", line["outcome_skipped"])
		require.Equal(t, "0", line["pruned_sections"])
		require.NotContains(t, fixture.logs.String(), "bloom admission load stats")
	})
}

func TestObjectMetastore_reportAdmissionLoad(t *testing.T) {
	const message = "the bloom admission load stats are inconsistent, so the load does not report them"

	predicate := labels.MustNewMatcher(labels.MatchEqual, "level", "error")
	lookup := bloomLookupRequest{mode: bloomLookupLazy, tagged: true, queryTags: "bloom-mode=lazy"}

	cases := []struct {
		name  string
		stats admissionLoadStats
		want  string
	}{
		{name: "reports nothing and logs one error for a negative byte count", stats: admissionLoadStats{mode: bloomLookupLazy, bloomBytes: -1}, want: "bloom bytes is negative: -1"},
		{name: "reports nothing and logs one error for the skip mode", stats: admissionLoadStats{mode: bloomLookupSkip}, want: "the 1 bloom lookup mode loads no admission"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newBloomLookupFixture(t)

			require.NotPanics(t, func() {
				fixture.metastore.reportAdmissionLoad(fixture.ctx, lookup, predicate, &tc.stats)
			})

			line := parseLogLine(t, fixture.logs.String(), message)
			require.Equal(t, tenantID, line["org_id"])
			require.Equal(t, "error", line["level"])
			require.Equal(t, tc.want, line["err"])
			require.NotContains(t, fixture.logs.String(), `msg="bloom admission load stats"`)
			require.Zero(t, fixture.counter(t, fixture.metrics().admissionLoads, "lazy"))
			require.Zero(t, histogramCount(t, fixture.metrics().indexObjects))
		})
	}

	t.Run("reports the metrics and one line for stats that keep their invariants", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		stats := admissionLoadStats{mode: bloomLookupLazy, indexObjects: 1, bloomBytes: 10, bloomRows: 2, filterBytes: 8, maxFilterBytes: 5, bloomRowSections: 2, bloomHitSections: 1}

		fixture.metastore.reportAdmissionLoad(fixture.ctx, lookup, predicate, &stats)

		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().admissionLoads, "lazy"))
		require.Equal(t, float64(10), fixture.counter(t, fixture.metrics().downloadedBytes, "lazy", readerBloom))
		require.Equal(t, "level", parseLogLine(t, fixture.logs.String(), "bloom admission load stats")["predicate"])
		require.NotContains(t, fixture.logs.String(), message)
	})

	t.Run("reports the metrics and no line for a request with no bloom-mode tag", func(t *testing.T) {
		fixture := newBloomLookupFixture(t)
		stats := admissionLoadStats{mode: bloomLookupCurrent, indexObjects: 1, bloomBytes: 10}

		fixture.metastore.reportAdmissionLoad(fixture.ctx, bloomLookupRequest{mode: bloomLookupCurrent}, predicate, &stats)

		require.Equal(t, float64(1), fixture.counter(t, fixture.metrics().admissionLoads, "current"))
		require.NotContains(t, fixture.logs.String(), "bloom admission load stats")
	})
}

// bloomLookupFixture is a metastore over index objects of logs sections. The first index object has
// bloomLookupSections logs sections. Each one is in its own data object, obj-0 to obj-5, and all
// have the stream app=foo.
//
//   - level: obj-0 and obj-1 hold "error" and "info". obj-2 to obj-4 hold "info" only. obj-5 has no
//     level column.
//   - user: every section holds 20,000 values, including "anonymous". obj-2 also holds "needle".
//
// Each user filter is large, so it fills a page of the filter column. The level filters share one
// page of that column. All bloom rows share one page of the name column.
//
// The options add a section outside the time window of the queries. They also add a second index
// object with three more logs sections, objb-0 to objb-2, that have no level column. Each index
// object is a run of its own. The options can also turn the sections resolver cache on.
type bloomLookupFixture struct {
	metastore   *ObjectMetastore
	registry    *prometheus.Registry
	logs        *bytes.Buffer
	ctx         context.Context
	indexBucket objstore.Bucket
	indexPaths  []string

	// bucket is the bucket that the metastore reads.
	bucket objstore.Bucket
}

type bloomLookupFixtureConfig struct {
	sectionOutsideWindow bool
	secondIndexObject    bool
	resolverCache        bool
}

type bloomLookupFixtureOption func(*bloomLookupFixtureConfig)

// withSectionOutsideWindow adds the section obj-6, which has the stream app=foo only ten hours
// before now. The queries of the tests start four hours before now, so the time window removes
// the section. Its level filter holds "info" only.
func withSectionOutsideWindow() bloomLookupFixtureOption {
	return func(c *bloomLookupFixtureConfig) { c.sectionOutsideWindow = true }
}

// withSecondIndexObject adds a second index object with the sections objb-0 to objb-2. They have the
// stream app=foo and a user column, and no level column.
func withSecondIndexObject() bloomLookupFixtureOption {
	return func(c *bloomLookupFixtureConfig) { c.secondIndexObject = true }
}

// withResolverCache turns the sections resolver cache of the metastore on.
func withResolverCache() bloomLookupFixtureOption {
	return func(c *bloomLookupFixtureConfig) { c.resolverCache = true }
}

func newBloomLookupFixture(t *testing.T, opts ...bloomLookupFixtureOption) *bloomLookupFixture {
	t.Helper()

	var config bloomLookupFixtureConfig
	for _, opt := range opts {
		opt(&config)
	}

	const (
		// The filters have the size that the index builder gives them for these numbers of
		// distinct values. A value that a section lacks passes its filter at most at the nominal
		// false positive rate.
		levelFilterValues = 1_000
		userFilterValues  = 20_000
	)

	userValues := func(path string, extra ...string) []string {
		users := make([]string, 0, userFilterValues)
		users = append(users, "anonymous")
		for i := range userFilterValues - 1 {
			users = append(users, fmt.Sprintf("user-%s-%d", path, i))
		}
		return append(users, extra...)
	}

	observed := now.Add(-3 * time.Hour)

	first := newBloomLookupBuilder(t)
	for section := range bloomLookupSections {
		path := fmt.Sprintf("obj-%d", section)
		observeLabelPostings(first, path, 0, 1, labels.FromStrings("app", "foo"), observed, 5)

		switch {
		case section <= 1:
			observeBloomColumn(t, first, path, observed, "level", levelFilterValues, "error", "info")
		case section <= 4:
			observeBloomColumn(t, first, path, observed, "level", levelFilterValues, "info")
		}

		if section == 2 {
			observeBloomColumn(t, first, path, observed, "user", userFilterValues, userValues(path, "needle")...)
			continue
		}
		observeBloomColumn(t, first, path, observed, "user", userFilterValues, userValues(path)...)
	}

	if config.sectionOutsideWindow {
		outside := now.Add(-10 * time.Hour)
		observeLabelPostings(first, "obj-6", 0, 1, labels.FromStrings("app", "foo"), outside, 5)
		observeBloomColumn(t, first, "obj-6", outside, "level", levelFilterValues, "info")
	}

	builders := []*indexobj.Builder{first}
	if config.secondIndexObject {
		second := newBloomLookupBuilder(t)
		for section := range 3 {
			path := fmt.Sprintf("objb-%d", section)
			observeLabelPostings(second, path, 0, 1, labels.FromStrings("app", "foo"), observed, 5)
			observeBloomColumn(t, second, path, observed, "user", userFilterValues, userValues(path)...)
		}
		builders = append(builders, second)
	}

	var cfg Config
	if config.resolverCache {
		cfg.SectionsResolverCache = SectionsResolverCacheConfig{Enabled: true, MaxMemoryBytes: 1 << 30, ResolveTimeout: time.Minute}
	}
	return newBloomLookupFixtureFromBuilders(t, cfg, builders...)
}

// newBloomLookupBuilder returns an index builder with small pages. The filters of the fixtures fill
// pages of their own.
func newBloomLookupBuilder(t *testing.T) *indexobj.Builder {
	t.Helper()

	return newBloomLookupBuilderForTenant(t, tenantID)
}

// newBloomLookupBuilderForTenant is like newBloomLookupBuilder, for the postings of tenant.
func newBloomLookupBuilderForTenant(t *testing.T, tenant string) *indexobj.Builder {
	t.Helper()

	builder, err := indexobj.NewBuilder(tenant, logsobj.BuilderBaseConfig{
		TargetPageSize:    16 << 10,
		TargetObjectSize:  64 << 20,
		TargetSectionSize: 8 << 20,
	}, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
	require.NoError(t, err)
	return builder
}

// newBloomLookupFixtureFromBuilders publishes one index object for each builder, and returns a
// metastore over them with the config cfg. indexPaths[i] is the path of builder i. The paths hash
// the content, so their sort order can differ from the order of the builders.
func newBloomLookupFixtureFromBuilders(t *testing.T, cfg Config, builders ...*indexobj.Builder) *bloomLookupFixture {
	t.Helper()

	bucket := objstore.NewInMemBucket()
	indexBucket := NewIndexBucket(bucket)

	objUploader := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
	require.NoError(t, objUploader.RegisterMetrics(prometheus.NewPedanticRegistry()))
	tocWriter := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))

	var paths []string
	for _, builder := range builders {
		timeRanges := []dataobj.TimeRange{builder.TimeRange()}
		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		path, err := objUploader.Upload(t.Context(), obj)
		require.NoError(t, err)
		require.NoError(t, writeTimeRanges(t.Context(), tocWriter, path, timeRanges))
		paths = append(paths, path)
	}

	logs := &bytes.Buffer{}
	registry := prometheus.NewRegistry()
	return &bloomLookupFixture{
		metastore:   NewObjectMetastore(bucket, cfg, log.NewSyncLogger(log.NewLogfmtLogger(logs)), registry),
		registry:    registry,
		logs:        logs,
		ctx:         user.InjectOrgID(t.Context(), tenantID),
		indexBucket: indexBucket,
		indexPaths:  paths,
		bucket:      bucket,
	}
}

// request returns the request that the tests send. It asks for the sections of app=foo with the
// predicates, in a window that starts four hours before now.
func (f *bloomLookupFixture) request(predicates []*labels.Matcher) SectionsRequest {
	return SectionsRequest{
		Start:      now.Add(-4 * time.Hour),
		End:        now.Add(time.Hour),
		Matchers:   []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
		Predicates: predicates,
	}
}

// sections resolves the sections of app=foo with the predicates, under the given query tags. It returns
// the sorted data object paths of the sections.
func (f *bloomLookupFixture) sections(t *testing.T, tags string, predicates []*labels.Matcher) []string {
	t.Helper()

	ctx := f.ctx
	if tags != "" {
		ctx = httpreq.InjectQueryTags(ctx, tags)
	}
	paths, err := f.resolve(ctx, f.request(predicates))
	require.NoError(t, err)
	return paths
}

// resolve lists the sections of req the way the gateway does. It reads the ToC, groups the index
// objects into runs, drops the index objects that cannot hold a posting of the request, and calls
// SectionsFromIndexRun for each run. It returns the sorted data object paths of the sections.
func (f *bloomLookupFixture) resolve(ctx context.Context, req SectionsRequest) ([]string, error) {
	indexes, err := f.metastore.GetIndexes(ctx, GetIndexesRequest{Start: req.Start, End: req.End})
	if err != nil {
		return nil, err
	}

	var paths []string
	for _, run := range indexRuns(indexes.Indexes) {
		kept, ok := run.withPostingsFor(req.Matchers, req.Predicates)
		if !ok {
			continue
		}
		sections, _, err := f.metastore.SectionsFromIndexRun(ctx, req, kept)
		if err != nil {
			return nil, err
		}
		for _, section := range sections {
			paths = append(paths, section.Section.ObjectPath)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func (f *bloomLookupFixture) allSections() []string {
	paths := make([]string, 0, bloomLookupSections)
	for section := range bloomLookupSections {
		paths = append(paths, fmt.Sprintf("obj-%d", section))
	}
	return paths
}

func (f *bloomLookupFixture) metrics() *bloomLookupMetrics {
	return f.metastore.metrics.bloomLookup
}

func (f *bloomLookupFixture) counter(t *testing.T, vec *prometheus.CounterVec, labelValues ...string) float64 {
	t.Helper()
	return testutil.ToFloat64(vec.WithLabelValues(labelValues...))
}

// observeBloomColumn records the values of a column of section 0 of the data object at path. It sizes the
// filter for the given number of distinct values.
func observeBloomColumn(t *testing.T, builder *indexobj.Builder, path string, ts time.Time, column string, distinctValues uint, values ...string) {
	t.Helper()

	buckets := int64(streams.DefaultShardLayout().Buckets())
	builder.PrepareBloomColumn(path, 0, column, distinctValues, buckets)
	for _, value := range values {
		require.NoError(t, builder.ObserveBloomPosting(postings.BloomObservation{
			ObjectPath:   path,
			ShardBuckets: buckets,
			SectionIndex: 0,
			ColumnName:   column,
			Value:        value,
			StreamID:     1,
			Timestamp:    ts,
		}))
	}
}

func histogramCount(t *testing.T, observer prometheus.Observer) uint64 {
	t.Helper()

	var metric dto.Metric
	require.NoError(t, observer.(prometheus.Metric).Write(&metric))
	return metric.GetHistogram().GetSampleCount()
}

func histogramSum(t *testing.T, observer prometheus.Observer) float64 {
	t.Helper()

	var metric dto.Metric
	require.NoError(t, observer.(prometheus.Metric).Write(&metric))
	return metric.GetHistogram().GetSampleSum()
}

// parseLogLine returns the fields of the one logfmt line in logs with the given message.
func parseLogLine(t *testing.T, logs, message string) map[string]string {
	t.Helper()

	var found []map[string]string
	decoder := logfmt.NewDecoder(strings.NewReader(logs))
	for decoder.ScanRecord() {
		fields := make(map[string]string)
		for decoder.ScanKeyval() {
			fields[string(decoder.Key())] = string(decoder.Value())
		}
		if fields["msg"] == message {
			found = append(found, fields)
		}
	}
	require.NoError(t, decoder.Err())
	require.Len(t, found, 1, "the log has no line, or more than one line, with the message %q", message)
	return found[0]
}

// failingFilterPagesBucket fails the range reads of the pages of the user filters, which are 20,000
// bytes or more. The reads of the index head, the metadata and the smaller pages pass.
type failingFilterPagesBucket struct {
	objstore.Bucket
}

func (b *failingFilterPagesBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	if off > 0 && length >= 20_000 {
		return nil, errors.New("object store unavailable")
	}
	return b.Bucket.GetRange(ctx, name, off, length)
}
