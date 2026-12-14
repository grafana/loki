package tsdb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

func mustParseLabels(s string) labels.Labels {
	ls, err := syntax.ParseLabels(s)
	if err != nil {
		panic(err)
	}
	return ls
}

func TestQueryIndex(t *testing.T) {
	dir := t.TempDir()
	b := NewBuilder(index.FormatV3)
	cases := []struct {
		labels labels.Labels
		chunks []index.ChunkMeta
	}{
		{
			labels: mustParseLabels(`{foo="bar"}`),
			chunks: []index.ChunkMeta{
				{
					Checksum: 1,
					MinTime:  1,
					MaxTime:  10,
					KB:       10,
					Entries:  10,
				},
				{
					Checksum: 2,
					MinTime:  5,
					MaxTime:  15,
					KB:       10,
					Entries:  10,
				},
			},
		},
		{
			labels: mustParseLabels(`{foo="bar", bazz="buzz"}`),
			chunks: []index.ChunkMeta{
				{
					Checksum: 3,
					MinTime:  20,
					MaxTime:  30,
					KB:       10,
					Entries:  10,
				},
				{
					Checksum: 4,
					MinTime:  40,
					MaxTime:  50,
					KB:       10,
					Entries:  10,
				},
			},
		},
		{
			labels: mustParseLabels(`{unrelated="true"}`),
			chunks: []index.ChunkMeta{
				{
					Checksum: 1,
					MinTime:  1,
					MaxTime:  10,
					KB:       10,
					Entries:  10,
				},
				{
					Checksum: 2,
					MinTime:  5,
					MaxTime:  15,
					KB:       10,
					Entries:  10,
				},
			},
		},
	}
	for _, s := range cases {
		b.AddSeries(s.labels, model.Fingerprint(labels.StableHash(s.labels)), s.chunks)
	}

	dst, err := b.Build(context.Background(), dir, func(from, through model.Time, checksum uint32) Identifier {
		id := SingleTenantTSDBIdentifier{
			TS:       time.Now(),
			From:     from,
			Through:  through,
			Checksum: checksum,
		}
		return NewPrefixedIdentifier(id, dir, dir)
	})
	require.Nil(t, err)

	reader, err := index.NewMmapFileReader(dst.Path())
	require.Nil(t, err)

	p, err := PostingsForMatchers(reader, nil, labels.MustNewMatcher(labels.MatchEqual, "foo", "bar"))
	require.Nil(t, err)

	var (
		chks []index.ChunkMeta
		ls   labels.Labels
	)

	require.True(t, p.Next())
	_, err = reader.Series(p.At(), 0, math.MaxInt64, &ls, &chks, nil)
	require.Nil(t, err)
	require.Equal(t, cases[0].labels.String(), ls.String())
	require.Equal(t, cases[0].chunks, chks)
	require.True(t, p.Next())
	_, err = reader.Series(p.At(), 0, math.MaxInt64, &ls, &chks, nil)
	require.Nil(t, err)
	require.Equal(t, cases[1].labels.String(), ls.String())
	require.Equal(t, cases[1].chunks, chks)
	require.False(t, p.Next())

	mint, maxt := reader.Bounds()
	require.Equal(t, int64(1), mint)
	require.Equal(t, int64(50), maxt)
}

// closeTrackingReader wraps every postings list its reader hands out, to
// count which of them get closed. Postings fails on call failOn, if set.
type closeTrackingReader struct {
	IndexReader
	calls, failOn  int
	opened, closed int
}

type closeTrackingPostings struct {
	index.Postings
	r      *closeTrackingReader
	closed bool
}

func (p *closeTrackingPostings) Close() {
	if !p.closed {
		p.closed = true
		p.r.closed++
	}
	p.Postings.Close()
}

func (r *closeTrackingReader) Postings(name string, filter index.FingerprintFilter, values ...string) (index.Postings, error) {
	r.calls++
	if r.calls == r.failOn {
		return nil, errors.New("postings failed")
	}
	p, err := r.IndexReader.Postings(name, filter, values...)
	if err != nil {
		return nil, err
	}
	if index.IsEmptyPostingsType(p) {
		// The shared empty postings hold nothing to close.
		return p, nil
	}
	r.opened++
	return &closeTrackingPostings{Postings: p, r: r}, nil
}

func TestPostingsAreClosedWhenQueriesFinish(t *testing.T) {
	matchers := []*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "api"),
		labels.MustNewMatcher(labels.MatchRegexp, "id", "1.*"),
	}
	// readOne stops after the first series, leaving every list part-read.
	readOne := func(p index.Postings) error {
		p.Next()
		return p.Err()
	}
	inner := newPostingsReaderSpy(t).IndexReader

	for _, tc := range []struct {
		name   string
		failOn int
		query  func(r IndexReader) error
	}{
		{name: "sharded forPostings", query: func(r IndexReader) error {
			return (&TSDBIndex{reader: r}).forPostings(context.Background(), index.NewShard(0, 4), 0, 10, matchers, readOne)
		}},
		{name: "cached forPostings", query: func(r IndexReader) error {
			c := newPostingsCache(&postingsTestCache{}, "test", prometheus.NewRegistry(), log.NewNopLogger())
			idx := &TSDBIndex{reader: r, postingsCache: c, postingsID: "file"}
			return idx.forPostings(context.Background(), index.NewShard(0, 4), 0, 10, matchers, readOne)
		}},
		{name: "label values", query: func(r IndexReader) error {
			_, err := labelValuesWithMatchers(r, "id", matchers...)
			return err
		}},
		{name: "label names", query: func(r IndexReader) error {
			_, err := labelNamesWithMatchers(r, matchers...)
			return err
		}},
		{name: "second matcher fails", failOn: 2, query: func(r IndexReader) error {
			_, err := PostingsForMatchers(r, nil, matchers...)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &closeTrackingReader{IndexReader: inner, failOn: tc.failOn}
			err := tc.query(r)
			if tc.failOn > 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Positive(t, r.opened)
			require.Equal(t, r.opened, r.closed, "every postings list must be closed")
		})
	}
}

func TestPostingsForMatchers_MatchAllRegexp(t *testing.T) {
	r := newPostingsReaderSpy(t).IndexReader
	m := func(typ labels.MatchType, name, value string) *labels.Matcher {
		return labels.MustNewMatcher(typ, name, value)
	}

	for _, tc := range []struct {
		name     string
		matchers []*labels.Matcher
		want     int
	}{
		{name: "match all alone", matchers: []*labels.Matcher{m(labels.MatchRegexp, "id", ".*")}, want: 4096},
		{name: "match all on missing label", matchers: []*labels.Matcher{m(labels.MatchRegexp, "nope", ".*")}, want: 4096},
		{name: "match all with equal", matchers: []*labels.Matcher{m(labels.MatchRegexp, "app", ".*"), m(labels.MatchEqual, "id", "5")}, want: 1},
		{name: "match all with not equal", matchers: []*labels.Matcher{m(labels.MatchRegexp, "id", ".*"), m(labels.MatchNotEqual, "id", "5")}, want: 4095},
		{name: "match all with other label not equal", matchers: []*labels.Matcher{m(labels.MatchRegexp, "app", ".*"), m(labels.MatchNotEqual, "id", "5")}, want: 4095},
		{name: "not match all alone", matchers: []*labels.Matcher{m(labels.MatchNotRegexp, "id", ".*")}, want: 0},
		{name: "not match all with equal", matchers: []*labels.Matcher{m(labels.MatchEqual, "app", "api"), m(labels.MatchNotRegexp, "id", ".*")}, want: 0},
		{name: "not match all on missing label", matchers: []*labels.Matcher{m(labels.MatchNotRegexp, "nope", ".*")}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := PostingsForMatchers(r, nil, tc.matchers...)
			require.NoError(t, err)
			refs, err := index.ExpandPostings(p)
			require.NoError(t, err)
			require.Len(t, refs, tc.want)
		})
	}
}

func TestPostingsForMatchers_EmptyIntersectingMatcherReturnsEarly(t *testing.T) {
	inner := newPostingsReaderSpy(t).IndexReader
	m := func(typ labels.MatchType, name, value string) *labels.Matcher {
		return labels.MustNewMatcher(typ, name, value)
	}

	for _, tc := range []struct {
		name      string
		matchers  []*labels.Matcher
		wantCalls int // Postings calls made before the empty result is known.
	}{
		{
			name:      "equal matches nothing",
			matchers:  []*labels.Matcher{m(labels.MatchEqual, "app", "api"), m(labels.MatchEqual, "id", "missing"), m(labels.MatchRegexp, "id", "1.*")},
			wantCalls: 2,
		},
		{
			name:      "regexp matches nothing",
			matchers:  []*labels.Matcher{m(labels.MatchEqual, "app", "api"), m(labels.MatchRegexp, "id", "x.+"), m(labels.MatchRegexp, "id", "1.*")},
			wantCalls: 1, // The matching values are filtered out of LabelValues, so no Postings call is needed.
		},
		{
			name:      "not empty on missing label",
			matchers:  []*labels.Matcher{m(labels.MatchEqual, "app", "api"), m(labels.MatchNotEqual, "nope", ""), m(labels.MatchRegexp, "id", "1.*")},
			wantCalls: 2,
		},
		{
			name:      "subtracting matcher written first is not evaluated",
			matchers:  []*labels.Matcher{m(labels.MatchNotEqual, "id", "1"), m(labels.MatchEqual, "app", "api"), m(labels.MatchEqual, "id", "missing")},
			wantCalls: 2,
		},
		{
			name:      "cheap empty matcher written last still short-circuits",
			matchers:  []*labels.Matcher{m(labels.MatchNotEqual, "id", ""), m(labels.MatchRegexp, "id", "1.*"), m(labels.MatchEqual, "app", "missing")},
			wantCalls: 1,
		},
	} {
		for _, shard := range []index.FingerprintFilter{nil, index.NewShard(0, 4)} {
			t.Run(fmt.Sprintf("%s/shard=%v", tc.name, shard != nil), func(t *testing.T) {
				r := &closeTrackingReader{IndexReader: inner}
				p, err := PostingsForMatchers(r, shard, tc.matchers...)
				require.NoError(t, err)
				require.True(t, index.IsEmptyPostingsType(p), "expected the shared empty postings")
				require.False(t, p.Next())
				require.NoError(t, p.Err())
				require.Equal(t, tc.wantCalls, r.calls)
				require.Equal(t, r.opened, r.closed, "every postings list must be closed")
			})
		}
	}
}

func TestSortMatchers(t *testing.T) {
	m := func(typ labels.MatchType, name, value string) *labels.Matcher {
		return labels.MustNewMatcher(typ, name, value)
	}
	notEmpty := m(labels.MatchNotEqual, "pod", "")
	regexp := m(labels.MatchRegexp, "pod", "pod-.*000")
	eqA := m(labels.MatchEqual, "namespace", "a")
	eqB := m(labels.MatchEqual, "app", "b")
	notFoo := m(labels.MatchNotEqual, "pod", "foo")
	emptyEq := m(labels.MatchEqual, "missing", "")

	for _, tc := range []struct {
		name string
		in   []*labels.Matcher
		want []*labels.Matcher
	}{
		{name: "equal before not-empty", in: []*labels.Matcher{notEmpty, eqA}, want: []*labels.Matcher{eqA, notEmpty}},
		{name: "equal before regexp", in: []*labels.Matcher{regexp, eqA}, want: []*labels.Matcher{eqA, regexp}},
		{name: "intersecting before subtracting", in: []*labels.Matcher{notFoo, emptyEq, notEmpty, eqA}, want: []*labels.Matcher{eqA, notEmpty, notFoo, emptyEq}},
		{name: "stable for equal cost", in: []*labels.Matcher{eqB, eqA}, want: []*labels.Matcher{eqB, eqA}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mustBeSet := map[string]bool{}
			for _, mm := range tc.in {
				if !mm.Matches("") {
					mustBeSet[mm.Name] = true
				}
			}
			orig := append([]*labels.Matcher(nil), tc.in...)
			require.Equal(t, tc.want, sortMatchers(tc.in, mustBeSet))
			require.Equal(t, orig, tc.in, "input must not be mutated")
		})
	}
}

func TestPostingsForMatchers_OrderIndependent(t *testing.T) {
	r := newPostingsReaderSpy(t).IndexReader
	m := func(typ labels.MatchType, name, value string) *labels.Matcher {
		return labels.MustNewMatcher(typ, name, value)
	}
	for _, tc := range [][]*labels.Matcher{
		{m(labels.MatchNotEqual, "id", ""), m(labels.MatchEqual, "app", "api"), m(labels.MatchRegexp, "id", "1.*"), m(labels.MatchNotEqual, "id", "10")},
		{m(labels.MatchNotEqual, "id", ""), m(labels.MatchEqual, "app", "missing")},
		{m(labels.MatchRegexp, "app", ".*"), m(labels.MatchNotEqual, "id", "5"), m(labels.MatchEqual, "nope", "")},
	} {
		var want []storage.SeriesRef
		for i, perm := range permutations(tc) {
			for _, shard := range []index.FingerprintFilter{nil, index.NewShard(1, 4)} {
				p, err := PostingsForMatchers(r, shard, perm...)
				require.NoError(t, err)
				refs, err := index.ExpandPostings(p)
				require.NoError(t, err)
				if i == 0 && shard == nil {
					want = refs
				}
				if shard == nil {
					require.Equal(t, want, refs, "permutation %d", i)
				}
			}
		}
	}
}

func permutations(ms []*labels.Matcher) [][]*labels.Matcher {
	if len(ms) <= 1 {
		return [][]*labels.Matcher{append([]*labels.Matcher(nil), ms...)}
	}
	var out [][]*labels.Matcher
	for i := range ms {
		rest := append(append([]*labels.Matcher(nil), ms[:i]...), ms[i+1:]...)
		for _, p := range permutations(rest) {
			out = append(out, append([]*labels.Matcher{ms[i]}, p...))
		}
	}
	return out
}
