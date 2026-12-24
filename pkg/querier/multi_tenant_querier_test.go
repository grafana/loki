package querier

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/axiomhq/hyperloglog"
	"github.com/go-kit/log"
	"github.com/grafana/dskit/tenant"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/validation"
)

func TestMultiTenantQuerier_SelectLogs(t *testing.T) {
	for _, tc := range []struct {
		desc      string
		orgID     string
		selector  string
		expLabels []string
		expLines  []string
	}{
		{
			"two tenants",
			"1|2",
			`{type="test"}`,
			[]string{
				`{__tenant_id__="1", type="test"}`,
				`{__tenant_id__="1", type="test"}`,
				`{__tenant_id__="2", type="test"}`,
				`{__tenant_id__="2", type="test"}`,
			},
			[]string{"line 1", "line 2", "line 1", "line 2"},
		},
		{
			"two tenants with selector",
			"1|2",
			`{type="test", __tenant_id__="1"}`,
			[]string{
				`{__tenant_id__="1", type="test"}`,
				`{__tenant_id__="1", type="test"}`,
			},
			[]string{"line 1", "line 2", "line 1", "line 2"},
		},
		{
			"two tenants with selector and pipeline filter",
			"1|2",
			`{type="test", __tenant_id__!="2"} | logfmt | some_lable="foobar"`,
			[]string{
				`{__tenant_id__="1", type="test"}`,
				`{__tenant_id__="1", type="test"}`,
			},
			[]string{"line 1", "line 2", "line 1", "line 2"},
		},
		{
			"one tenant",
			"1",
			`{type="test"}`,
			[]string{
				`{type="test"}`,
				`{type="test"}`,
			},
			[]string{"line 1", "line 2"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			querier := newQuerierMock()
			querier.On("SelectLogs", mock.Anything, mock.Anything).Return(func() iter.EntryIterator { return mockStreamIterator(1, 2) }, nil)

			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())

			ctx := user.InjectOrgID(context.Background(), tc.orgID)
			params := logql.SelectLogParams{QueryRequest: &logproto.QueryRequest{
				Selector:  tc.selector,
				Direction: logproto.BACKWARD,
				Limit:     0,
				Shards:    nil,
				Start:     time.Unix(0, 1),
				End:       time.Unix(0, time.Now().UnixNano()),
				Plan:      testutil.MustPlan(tc.selector),
			}}
			iter, err := multiTenantQuerier.SelectLogs(ctx, params)
			require.NoError(t, err)

			entriesCount := 0
			for iter.Next() {
				require.Equal(t, tc.expLabels[entriesCount], iter.Labels())
				require.Equal(t, tc.expLines[entriesCount], iter.At().Line)
				entriesCount++
			}
			require.Equalf(t, len(tc.expLabels), entriesCount, "Expected %d entries but got %d", len(tc.expLabels), entriesCount)
		})
	}
}

func TestMultiTenantQuerier_SelectSamples(t *testing.T) {
	for _, tc := range []struct {
		desc      string
		orgID     string
		selector  string
		expLabels []string
	}{
		{
			"two tenants",
			"1|2",
			`count_over_time({foo="bar"}[1m]) > 10`,
			[]string{
				`{__tenant_id__="1", app="foo"}`,
				`{__tenant_id__="2", app="foo"}`,
				`{__tenant_id__="2", app="bar"}`,
				`{__tenant_id__="1", app="bar"}`,
				`{__tenant_id__="1", app="foo"}`,
				`{__tenant_id__="2", app="foo"}`,
				`{__tenant_id__="2", app="bar"}`,
				`{__tenant_id__="1", app="bar"}`,
			},
		},
		{
			"two tenants with selector",
			"1|2",
			`count_over_time({foo="bar", __tenant_id__="1"}[1m]) > 10`,
			[]string{
				`{__tenant_id__="1", app="foo"}`,
				`{__tenant_id__="1", app="bar"}`,
				`{__tenant_id__="1", app="foo"}`,
				`{__tenant_id__="1", app="bar"}`,
			},
		},
		{
			"one tenant",
			"1",
			`count_over_time({foo="bar"}[1m]) > 10`,
			[]string{
				`{app="foo"}`,
				`{app="bar"}`,
				`{app="foo"}`,
				`{app="bar"}`,
			},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			querier := newQuerierMock()
			querier.On("SelectSamples", mock.Anything, mock.Anything).Return(func() iter.SampleIterator { return newSampleIterator() }, nil)

			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())

			ctx := user.InjectOrgID(context.Background(), tc.orgID)
			params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
				Selector: tc.selector,
				Plan:     testutil.MustPlan(tc.selector),
			}}
			iter, err := multiTenantQuerier.SelectSamples(ctx, params)
			require.NoError(t, err)

			received := make([]string, 0, len(tc.expLabels))
			for iter.Next() {
				received = append(received, iter.Labels())
			}
			require.ElementsMatch(t, tc.expLabels, received)
		})
	}
}

// The downstream querier resolves deletes and clamps the time range on the request it
// is handed, so every tenant needs its own copy.
func TestMultiTenantQuerier_EachTenantGetsItsOwnRequest(t *testing.T) {
	selector := `count_over_time({foo="bar"}[1m])`
	original := &logproto.SampleQueryRequest{
		Selector: selector,
		Start:    time.Unix(0, 0),
		End:      time.Unix(3600, 0),
		Plan:     testutil.MustPlan(selector),
	}

	var seen []*logproto.SampleQueryRequest
	querier := newQuerierMock()
	querier.On("SelectSamples", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			params := args.Get(1).(logql.SelectSampleParams)
			seen = append(seen, params.SampleQueryRequest)
			// Mirror SingleTenantQuerier.SelectSamples, which writes both in place.
			params.Deletes = append(params.Deletes, &logproto.Delete{Selector: `{app="deleted"}`})
			params.Start = params.Start.Add(time.Minute)
		}).
		Return(func() iter.SampleIterator { return newSampleIterator() }, nil)

	multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
	ctx := user.InjectOrgID(context.Background(), "1|2")

	it, err := multiTenantQuerier.SelectSamples(ctx, logql.SelectSampleParams{SampleQueryRequest: original})
	require.NoError(t, err)
	for it.Next() { //nolint:revive
	}
	require.NoError(t, it.Close())

	require.Len(t, seen, 2)
	require.NotSame(t, seen[0], seen[1], "both tenants were handed the same request")
	require.Len(t, seen[0].Deletes, 1, "one tenant observed another tenant's deletes")
	require.Len(t, seen[1].Deletes, 1, "one tenant observed another tenant's deletes")
	require.Empty(t, original.Deletes, "downstream deletes leaked into the caller's request")
	require.Equal(t, time.Unix(0, 0).UTC(), original.Start.UTC(), "downstream clamped the caller's request")
}

func TestMultiTenantQuerier_SelectSamples_ShouldHonorSampleOrder(t *testing.T) {
	byTenant := func(id string) func(ctx context.Context) bool {
		return func(ctx context.Context) bool {
			got, err := user.ExtractOrgID(ctx)
			return err == nil && got == id
		}
	}

	newQuerier := func() *querierMock {
		querier := newQuerierMock()

		// Both tenants pick a stream with the same labels, and so the same StreamHash: a
		// real fingerprint is a hash of the labels alone. Their samples' timestamps
		// interleave if sorted by timestamp alone. This distinguishes stream-first (grouped
		// by each tenant's own stream) from timestamp-first (interleaved) output.
		querier.On("SelectSamples", mock.MatchedBy(byTenant("1")), mock.Anything).Return(func() iter.SampleIterator {
			return iter.NewSeriesIterator(logproto.Series{
				Labels:     `{app="a"}`,
				StreamHash: 100,
				Samples:    []logproto.Sample{{Timestamp: 5, Hash: 5, Value: 1}, {Timestamp: 6, Hash: 6, Value: 1}},
			})
		}, nil)
		querier.On("SelectSamples", mock.MatchedBy(byTenant("2")), mock.Anything).Return(func() iter.SampleIterator {
			return iter.NewSeriesIterator(logproto.Series{
				Labels:     `{app="a"}`,
				StreamHash: 100,
				Samples:    []logproto.Sample{{Timestamp: 1, Hash: 1, Value: 1}, {Timestamp: 100, Hash: 100, Value: 1}},
			})
		}, nil)
		return querier
	}
	selector := `count_over_time({app="a"}[1m]) > 10`

	t.Run("stream-first groups by stream hash across tenants", func(t *testing.T) {
		multiTenantQuerier := NewMultiTenantQuerier(newQuerier(), log.NewNopLogger())
		ctx := user.InjectOrgID(context.Background(), "1|2")
		params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: selector,
			Plan:     testutil.MustPlan(selector),
			Order:    logproto.SAMPLE_ORDER_BY_STREAM,
		}}

		it, err := multiTenantQuerier.SelectSamples(ctx, params)
		require.NoError(t, err)

		var got []int64
		for it.Next() {
			got = append(got, it.At().Timestamp)
		}
		require.NoError(t, it.Err())
		require.Equal(t, []int64{5, 6, 1, 100}, got, "must group by StreamHash (tenant 1's stream first), not interleave by timestamp")
	})

	t.Run("timestamp-first interleaves by timestamp regardless of stream", func(t *testing.T) {
		multiTenantQuerier := NewMultiTenantQuerier(newQuerier(), log.NewNopLogger())
		ctx := user.InjectOrgID(context.Background(), "1|2")
		params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: selector,
			Plan:     testutil.MustPlan(selector),
			Order:    logproto.SAMPLE_ORDER_BY_TIMESTAMP,
		}}

		it, err := multiTenantQuerier.SelectSamples(ctx, params)
		require.NoError(t, err)

		var got []int64
		for it.Next() {
			got = append(got, it.At().Timestamp)
		}
		require.NoError(t, it.Err())
		require.Equal(t, []int64{1, 5, 6, 100}, got)
	})

	t.Run("unknown order errors instead of silently defaulting", func(t *testing.T) {
		multiTenantQuerier := NewMultiTenantQuerier(newQuerier(), log.NewNopLogger())
		ctx := user.InjectOrgID(context.Background(), "1|2")
		params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: selector,
			Plan:     testutil.MustPlan(selector),
			Order:    logproto.SampleOrder(99),
		}}

		_, err := multiTenantQuerier.SelectSamples(ctx, params)
		require.ErrorContains(t, err, "unknown sample order")
	})
}

func TestTenantSampleIterator_StreamHash(t *testing.T) {
	t.Run("differs across tenants that have the same log stream", func(t *testing.T) {
		newIter := func(tenantID string) iter.SampleIterator {
			return NewTenantSampleIterator(iter.NewSeriesIterator(logproto.Series{
				Labels:     `{app="a"}`,
				StreamHash: 42,
			}), tenantID)
		}

		it1 := newIter("1")
		it2 := newIter("2")

		require.NotEqual(t, it1.Labels(), it2.Labels(), "tenant-qualified labels must differ")
		require.NotEqual(t, it1.StreamHash(), it2.StreamHash(), "StreamHash must differ if two tenants have the same log stream")
	})

	t.Run("stays fixed within one stream even when Labels varies per sample", func(t *testing.T) {
		// structured metadata and label_format can both make a stream report a
		// different Labels() per sample, while its own StreamHash stays fixed.
		inner := &varyingLabelsSampleIterator{streamHash: 42, labels: []string{`{app="a", x="1"}`, `{app="a", x="2"}`}}
		it := NewTenantSampleIterator(inner, "1")

		require.True(t, it.Next())
		h1, l1 := it.StreamHash(), it.Labels()
		require.True(t, it.Next())
		h2, l2 := it.StreamHash(), it.Labels()

		require.NotEqual(t, l1, l2, "the wrapped iterator's Labels() must actually vary per sample for this test to be meaningful")
		require.Equal(t, h1, h2, "StreamHash must stay fixed within one stream regardless of Labels()")
	})
}

// varyingLabelsSampleIterator reports a fixed StreamHash but a different Labels() on
// each successive sample, mimicking structured metadata or label_format.
type varyingLabelsSampleIterator struct {
	streamHash uint64
	labels     []string
	i          int
}

func (it *varyingLabelsSampleIterator) Next() bool {
	it.i++
	return it.i <= len(it.labels)
}
func (it *varyingLabelsSampleIterator) Err() error          { return nil }
func (it *varyingLabelsSampleIterator) At() logproto.Sample { return logproto.Sample{} }
func (it *varyingLabelsSampleIterator) Close() error        { return nil }
func (it *varyingLabelsSampleIterator) Labels() string      { return it.labels[it.i-1] }
func (it *varyingLabelsSampleIterator) StreamHash() uint64  { return it.streamHash }

func TestMultiTenantQuerier_SelectSamples_ClosesOpenedIterators(t *testing.T) {
	selector := `count_over_time({foo="bar"}[1m]) > 10`

	t.Run("closes every opened iterator when rejecting an unknown order", func(t *testing.T) {
		var closed atomic.Int64
		querier := newQuerierMock()
		querier.On("SelectSamples", mock.Anything, mock.Anything).Return(func() iter.SampleIterator {
			return &closeTrackingSampleIterator{SampleIterator: newSampleIterator(), closed: &closed}
		}, nil)

		multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
		ctx := user.InjectOrgID(context.Background(), "1|2")
		params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: selector,
			Plan:     testutil.MustPlan(selector),
			Order:    logproto.SampleOrder(99),
		}}

		_, err := multiTenantQuerier.SelectSamples(ctx, params)
		require.ErrorContains(t, err, "unknown sample order")
		require.Equal(t, int64(2), closed.Load())
	})

	t.Run("closes an already-opened iterator when another tenant's call fails, without letting its close error mask the real one", func(t *testing.T) {
		var opened, closed atomic.Int64
		closeBoom := fmt.Errorf("close tenant 1 failed")
		selectBoom := fmt.Errorf("tenant 2 unavailable")

		byTenant := func(id string) func(ctx context.Context) bool {
			return func(ctx context.Context) bool {
				got, err := user.ExtractOrgID(ctx)
				return err == nil && got == id
			}
		}

		querier := newQuerierMock()
		querier.On("SelectSamples", mock.MatchedBy(byTenant("1")), mock.Anything).Return(func() iter.SampleIterator {
			opened.Add(1)
			return &closeTrackingSampleIterator{SampleIterator: newSampleIterator(), closed: &closed, closeErr: closeBoom}
		}, nil)
		querier.On("SelectSamples", mock.MatchedBy(byTenant("2")), mock.Anything).Return(func() iter.SampleIterator { return nil }, selectBoom)

		multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
		ctx := user.InjectOrgID(context.Background(), "1|2")
		params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: selector,
			Plan:     testutil.MustPlan(selector),
			Order:    logproto.SAMPLE_ORDER_BY_TIMESTAMP,
		}}

		_, err := multiTenantQuerier.SelectSamples(ctx, params)
		require.ErrorIs(t, err, selectBoom)
		require.NotErrorIs(t, err, closeBoom)
		require.Equal(t, opened.Load(), closed.Load())
	})
}

func TestMultiTenantQuerier_TenantFilter(t *testing.T) {
	for _, tc := range []struct {
		selector string
		expected string
	}{
		{
			`count_over_time({foo="bar", __tenant_id__="1"}[1m]) > 10`,
			`(count_over_time({foo="bar"}[1m]) > 10)`,
		},
		{
			`topk(2, count_over_time({app="foo", __tenant_id__="1"}[3m]))`,
			`topk(2, count_over_time({app="foo"}[3m]))`,
		},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
				Selector: tc.selector,
				Plan:     testutil.MustPlan(tc.selector),
			}}
			_, _, updatedSelector, err := removeTenantSelector(params, []string{})
			require.NoError(t, err)
			require.Equal(t, removeWhiteSpace(tc.expected), removeWhiteSpace(updatedSelector.String()))
		})
	}
}

func TestReplaceMatchers(t *testing.T) {
	matchers, err := syntax.ParseMatchers(`{app="foo"}`, true)
	require.NoError(t, err)

	t.Run("single stream selector", func(t *testing.T) {
		expr, err := syntax.ParseExpr(`sum(rate({app="bar", env="prod"}[1m]))`)
		require.NoError(t, err)

		updated, err := replaceMatchers(expr, matchers)
		require.NoError(t, err)
		require.Equal(t, `sum(rate({app="foo"}[1m]))`, updated.String())
	})

	t.Run("multiple stream selectors are rejected", func(t *testing.T) {
		expr, err := syntax.ParseExpr(`sum(rate({app="bar"}[1m])) / sum(rate({app="baz"}[1m]))`)
		require.NoError(t, err)

		_, err = replaceMatchers(expr, matchers)
		require.ErrorContains(t, err, "more than one stream selector")
	})
}

var samples = []logproto.Sample{
	{Timestamp: time.Unix(2, 0).UnixNano(), Hash: 1, Value: 1.},
	{Timestamp: time.Unix(5, 0).UnixNano(), Hash: 2, Value: 1.},
}

var (
	labelFoo, _ = syntax.ParseLabels("{app=\"foo\"}")
	labelBar, _ = syntax.ParseLabels("{app=\"bar\"}")
)

func newSampleIterator() iter.SampleIterator {
	return iter.NewTimestampFirstSortSampleIterator([]iter.SampleIterator{
		iter.NewSeriesIterator(logproto.Series{
			Labels:     labelFoo.String(),
			Samples:    samples,
			StreamHash: labels.StableHash(labelFoo),
		}),
		iter.NewSeriesIterator(logproto.Series{
			Labels:     labelBar.String(),
			Samples:    samples,
			StreamHash: labels.StableHash(labelBar),
		}),
	})
}

func BenchmarkTenantEntryIteratorLabels(b *testing.B) {
	it := newMockEntryIterator(12)
	tenantIter := NewTenantEntryIterator(it, "tenant_1")

	b.ResetTimer()
	b.ReportAllocs()

	for n := 0; n < b.N; n++ {
		tenantIter.Labels()
	}
}

type mockEntryIterator struct {
	labels string
}

func newMockEntryIterator(numLabels int) mockEntryIterator {
	builder := labels.NewBuilder(labels.EmptyLabels())
	for i := 1; i <= numLabels; i++ {
		builder.Set(fmt.Sprintf("label_%d", i), strconv.Itoa(i))
	}
	return mockEntryIterator{labels: builder.Labels().String()}
}

func (it mockEntryIterator) Labels() string {
	return it.labels
}

func (it mockEntryIterator) At() logproto.Entry {
	return logproto.Entry{}
}

func (it mockEntryIterator) Next() bool {
	return true
}

func (it mockEntryIterator) StreamHash() uint64 {
	return 0
}

func (it mockEntryIterator) Err() error {
	return nil
}

func (it mockEntryIterator) Close() error {
	return nil
}

func TestMultiTenantQuerier_Label(t *testing.T) {
	start := time.Unix(0, 0)
	end := time.Unix(10, 0)

	mockLabelRequest := func(name string) *logproto.LabelRequest {
		return &logproto.LabelRequest{
			Name:   name,
			Values: name != "",
			Start:  &start,
			End:    &end,
		}
	}

	for _, tc := range []struct {
		desc           string
		name           string
		orgID          string
		expectedLabels []string
	}{
		{
			desc:           "test label request for multiple tenants",
			name:           "test",
			orgID:          "1|2",
			expectedLabels: []string{"test"},
		},
		{
			desc:           "test label request for a single tenant",
			name:           "test",
			orgID:          "1",
			expectedLabels: []string{"test"},
		},
		{
			desc:           "defaultTenantLabel label request for multiple tenants",
			name:           defaultTenantLabel,
			orgID:          "1|2",
			expectedLabels: []string{"1", "2"},
		},
		{
			desc:           "defaultTenantLabel label request for a single tenant",
			name:           defaultTenantLabel,
			orgID:          "1",
			expectedLabels: []string{"1"},
		},
		{
			desc:           "label names for multiple tenants",
			name:           "",
			orgID:          "1|2",
			expectedLabels: []string{defaultTenantLabel, "test"},
		},
		{
			desc:           "label names for a single tenant",
			name:           "",
			orgID:          "1",
			expectedLabels: []string{"test"},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			querier := newQuerierMock()
			querier.On("Label", mock.Anything, mock.Anything).Return(mockLabelResponse([]string{"test"}), nil)
			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
			ctx := user.InjectOrgID(context.Background(), tc.orgID)

			resp, err := multiTenantQuerier.Label(ctx, mockLabelRequest(tc.name))
			require.NoError(t, err)
			require.Equal(t, tc.expectedLabels, resp.GetValues())
		})
	}
}

func TestMultiTenantQuerierSeries(t *testing.T) {
	for _, tc := range []struct {
		desc           string
		orgID          string
		expectedSeries []logproto.SeriesIdentifier
	}{
		{
			desc:  "two tenantIDs",
			orgID: "1|2",
			expectedSeries: []logproto.SeriesIdentifier{
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "2", "__tenant_id__", "1")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "3", "__tenant_id__", "1")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "4", "__tenant_id__", "1")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "5", "__tenant_id__", "1")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "2", "__tenant_id__", "2")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "3", "__tenant_id__", "2")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "4", "__tenant_id__", "2")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "5", "__tenant_id__", "2")},
			},
		},
		{
			desc:  "three tenantIDs",
			orgID: "1|2|3",
			expectedSeries: []logproto.SeriesIdentifier{
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "2", "__tenant_id__", "1")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "3", "__tenant_id__", "1")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "4", "__tenant_id__", "1")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "5", "__tenant_id__", "1")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "2", "__tenant_id__", "2")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "3", "__tenant_id__", "2")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "4", "__tenant_id__", "2")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "5", "__tenant_id__", "2")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "2", "__tenant_id__", "3")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "3", "__tenant_id__", "3")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "4", "__tenant_id__", "3")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "5", "__tenant_id__", "3")},
			},
		},
		{
			desc:  "single tenantID; behaves like a normal `Series` call",
			orgID: "2",
			expectedSeries: []logproto.SeriesIdentifier{
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "2")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "3")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "4")},
				{Labels: logproto.MustNewSeriesEntries("a", "1", "b", "5")},
			},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			querier := newQuerierMock()
			querier.On("Series", mock.Anything, mock.Anything).Return(func() *logproto.SeriesResponse { return mockSeriesResponse() }, nil)
			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
			ctx := user.InjectOrgID(context.Background(), tc.orgID)

			resp, err := multiTenantQuerier.Series(ctx, mockSeriesRequest())
			require.NoError(t, err)
			require.Equal(t, tc.expectedSeries, resp.GetSeries())
		})
	}
}

func TestVolume(t *testing.T) {
	for _, tc := range []struct {
		desc            string
		orgID           string
		expectedVolumes []logproto.Volume
	}{
		{
			desc:  "multiple tenants are aggregated",
			orgID: "1|2",
			expectedVolumes: []logproto.Volume{
				{Name: `{foo="bar"}`, Volume: 76},
			},
		},

		{
			desc:  "single tenant",
			orgID: "2",
			expectedVolumes: []logproto.Volume{
				{Name: `{foo="bar"}`, Volume: 38},
			},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			querier := newQuerierMock()
			querier.On("Volume", mock.Anything, mock.Anything).Return(mockLabelValueResponse(), nil)
			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
			ctx := user.InjectOrgID(context.Background(), tc.orgID)

			resp, err := multiTenantQuerier.Volume(ctx, mockLabelValueRequest())
			require.NoError(t, err)
			require.Equal(t, tc.expectedVolumes, resp.GetVolumes())
		})
	}
}

func mockSeriesRequest() *logproto.SeriesRequest {
	return &logproto.SeriesRequest{
		Start: time.Unix(0, 0),
		End:   time.Unix(10, 0),
	}
}

func mockSeriesResponse() *logproto.SeriesResponse {
	return &logproto.SeriesResponse{
		Series: []logproto.SeriesIdentifier{
			{
				Labels: logproto.MustNewSeriesEntries("a", "1", "b", "2"),
			},
			{
				Labels: logproto.MustNewSeriesEntries("a", "1", "b", "3"),
			},
			{
				Labels: logproto.MustNewSeriesEntries("a", "1", "b", "4"),
			},
			{
				Labels: logproto.MustNewSeriesEntries("a", "1", "b", "5"),
			},
		},
	}
}

func mockLabelValueRequest() *logproto.VolumeRequest {
	return &logproto.VolumeRequest{
		From:     0,
		Through:  1000,
		Matchers: `{foo="bar"}`,
		Limit:    10,
	}
}

func mockLabelValueResponse() *logproto.VolumeResponse {
	return &logproto.VolumeResponse{Volumes: []logproto.Volume{
		{Name: `{foo="bar"}`, Volume: 38},
	},
		Limit: 10,
	}
}

func removeWhiteSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

func TestSliceToSet(t *testing.T) {
	for _, tc := range []struct {
		desc     string
		slice    []string
		expected map[string]struct{}
	}{
		{
			desc:     "empty slice",
			slice:    []string{},
			expected: map[string]struct{}{},
		},
		{
			desc:     "single element",
			slice:    []string{"a"},
			expected: map[string]struct{}{"a": {}},
		},
		{
			desc:     "multiple elements",
			slice:    []string{"a", "b", "c"},
			expected: map[string]struct{}{"a": {}, "b": {}, "c": {}},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			actual := sliceToSet(tc.slice)
			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestMultiTenantQuerier_DetectedLabels(t *testing.T) {
	for _, tc := range []struct {
		desc      string
		orgID     string
		expected  []*logproto.DetectedLabel
		mockSetup func(*querierMock)
	}{
		{
			desc:  "single tenant",
			orgID: "1",
			expected: []*logproto.DetectedLabel{
				{Label: "app", Cardinality: 100},
				{Label: "env", Cardinality: 50},
			},
			mockSetup: func(q *querierMock) {
				// Create sketches for app and env labels
				appSketch := hyperloglog.New()
				for i := 0; i < 100; i++ {
					appSketch.Insert([]byte(fmt.Sprintf("app-value-%d", i)))
				}
				appSketchData, _ := appSketch.MarshalBinary()

				envSketch := hyperloglog.New()
				for i := 0; i < 50; i++ {
					envSketch.Insert([]byte(fmt.Sprintf("env-value-%d", i)))
				}
				envSketchData, _ := envSketch.MarshalBinary()

				q.On("DetectedLabels", mock.Anything, mock.Anything).Return(&logproto.DetectedLabelsResponse{
					DetectedLabels: []*logproto.DetectedLabel{
						{Label: "app", Cardinality: 100, Sketch: appSketchData},
						{Label: "env", Cardinality: 50, Sketch: envSketchData},
					},
				}, nil)
			},
		},
		{
			desc:  "multiple tenants with overlapping labels",
			orgID: "1|2",
			expected: []*logproto.DetectedLabel{
				{Label: "app", Cardinality: 150},    // Combined cardinality after merging sketches
				{Label: "env", Cardinality: 50},     // from tenant 1
				{Label: "service", Cardinality: 75}, // from tenant 2
			},
			mockSetup: func(q *querierMock) {
				// Create sketches for tenant 1
				appSketch1 := hyperloglog.New()
				for i := 0; i < 100; i++ {
					appSketch1.Insert([]byte(fmt.Sprintf("app-value-%d", i)))
				}
				appSketch1Data, _ := appSketch1.MarshalBinary()

				envSketch := hyperloglog.New()
				for i := 0; i < 50; i++ {
					envSketch.Insert([]byte(fmt.Sprintf("env-value-%d", i)))
				}
				envSketchData, _ := envSketch.MarshalBinary()

				// Create sketches for tenant 2
				appSketch2 := hyperloglog.New()
				for i := 50; i < 150; i++ { // 50 new values + 50 overlapping values
					appSketch2.Insert([]byte(fmt.Sprintf("app-value-%d", i)))
				}
				appSketch2Data, _ := appSketch2.MarshalBinary()

				serviceSketch := hyperloglog.New()
				for i := 0; i < 75; i++ {
					serviceSketch.Insert([]byte(fmt.Sprintf("service-value-%d", i)))
				}
				serviceSketchData, _ := serviceSketch.MarshalBinary()

				q.On("DetectedLabels", mock.MatchedBy(func(ctx context.Context) bool {
					id, err := user.ExtractOrgID(ctx)
					return err == nil && id == "1"
				}), mock.Anything).Return(&logproto.DetectedLabelsResponse{
					DetectedLabels: []*logproto.DetectedLabel{
						{Label: "app", Cardinality: 100, Sketch: appSketch1Data},
						{Label: "env", Cardinality: 50, Sketch: envSketchData},
					},
				}, nil).Once()

				q.On("DetectedLabels", mock.MatchedBy(func(ctx context.Context) bool {
					id, err := user.ExtractOrgID(ctx)
					return err == nil && id == "2"
				}), mock.Anything).Return(&logproto.DetectedLabelsResponse{
					DetectedLabels: []*logproto.DetectedLabel{
						{Label: "app", Cardinality: 100, Sketch: appSketch2Data},
						{Label: "service", Cardinality: 75, Sketch: serviceSketchData},
					},
				}, nil).Once()
			},
		},
		{
			desc:  "multiple tenants with unique labels",
			orgID: "1|2",
			expected: []*logproto.DetectedLabel{
				{Label: "app1", Cardinality: 100},
				{Label: "app2", Cardinality: 200},
				{Label: "env1", Cardinality: 50},
				{Label: "env2", Cardinality: 75},
			},
			mockSetup: func(q *querierMock) {
				// Create sketches for tenant 1
				app1Sketch := hyperloglog.New()
				for i := 0; i < 100; i++ {
					app1Sketch.Insert([]byte(fmt.Sprintf("app1-value-%d", i)))
				}
				app1SketchData, _ := app1Sketch.MarshalBinary()

				env1Sketch := hyperloglog.New()
				for i := 0; i < 50; i++ {
					env1Sketch.Insert([]byte(fmt.Sprintf("env1-value-%d", i)))
				}
				env1SketchData, _ := env1Sketch.MarshalBinary()

				// Create sketches for tenant 2
				app2Sketch := hyperloglog.New()
				for i := 0; i < 200; i++ {
					app2Sketch.Insert([]byte(fmt.Sprintf("app2-value-%d", i)))
				}
				app2SketchData, _ := app2Sketch.MarshalBinary()

				env2Sketch := hyperloglog.New()
				for i := 0; i < 75; i++ {
					env2Sketch.Insert([]byte(fmt.Sprintf("env2-value-%d", i)))
				}
				env2SketchData, _ := env2Sketch.MarshalBinary()

				q.On("DetectedLabels", mock.MatchedBy(func(ctx context.Context) bool {
					id, err := user.ExtractOrgID(ctx)
					return err == nil && id == "1"
				}), mock.Anything).Return(&logproto.DetectedLabelsResponse{
					DetectedLabels: []*logproto.DetectedLabel{
						{Label: "app1", Cardinality: 100, Sketch: app1SketchData},
						{Label: "env1", Cardinality: 50, Sketch: env1SketchData},
					},
				}, nil).Once()

				q.On("DetectedLabels", mock.MatchedBy(func(ctx context.Context) bool {
					id, err := user.ExtractOrgID(ctx)
					return err == nil && id == "2"
				}), mock.Anything).Return(&logproto.DetectedLabelsResponse{
					DetectedLabels: []*logproto.DetectedLabel{
						{Label: "app2", Cardinality: 200, Sketch: app2SketchData},
						{Label: "env2", Cardinality: 75, Sketch: env2SketchData},
					},
				}, nil).Once()
			},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			querier := newQuerierMock()
			tc.mockSetup(querier)

			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())

			ctx := user.InjectOrgID(context.Background(), tc.orgID)
			req := &logproto.DetectedLabelsRequest{
				Query: `{app="foo"}`,
				Start: time.Now().Add(-1 * time.Hour),
				End:   time.Now(),
			}

			resp, err := multiTenantQuerier.DetectedLabels(ctx, req)
			require.NoError(t, err)
			require.Equal(t, len(tc.expected), len(resp.DetectedLabels))

			// Sort both slices for comparison
			sort.Slice(tc.expected, func(i, j int) bool {
				return tc.expected[i].Label < tc.expected[j].Label
			})
			sort.Slice(resp.DetectedLabels, func(i, j int) bool {
				return resp.DetectedLabels[i].Label < resp.DetectedLabels[j].Label
			})

			for i := range tc.expected {
				require.Equal(t, tc.expected[i].Label, resp.DetectedLabels[i].Label)
				// Allow for some error in cardinality estimation due to HyperLogLog approximation
				require.InDelta(t, tc.expected[i].Cardinality, resp.DetectedLabels[i].Cardinality, float64(tc.expected[i].Cardinality)*0.02)
			}
		})
	}
}

// TestSelectLogs_TenantIDOnlySelector verifies that SelectLogs validates the
// rewritten selector after __tenant_id__ matchers are stripped. A query left
// with no equality or regexp matcher should be rejected to prevent scanning
// every stream for the matched tenant.
func TestSelectLogs_TenantIDOnlySelector(t *testing.T) {
	for _, tc := range []struct {
		desc     string
		orgID    string
		selector string
	}{
		{
			desc:     "tenant ID only selector becomes empty after stripping",
			orgID:    "1|2",
			selector: `{__tenant_id__="1"}`,
		},
		{
			desc:     "tenant ID with negation matcher leaves no equality matcher",
			orgID:    "1|2",
			selector: `{__tenant_id__="1", foo!="bar"}`,
		},
		{
			desc:     "tenant ID with regex-all matcher leaves no equality matcher",
			orgID:    "1|2",
			selector: `{__tenant_id__="1", foo=~".*"}`,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			// Validate that the original selector would pass ParseLogSelector
			// validation (has at least one equality/regexp matcher).
			_, err := syntax.ParseLogSelector(tc.selector, true)
			require.NoError(t, err, "original selector should be valid")

			querier := newQuerierMock()
			querier.On("SelectLogs", mock.Anything, mock.Anything).Return(func() iter.EntryIterator { return mockStreamIterator(1, 2) }, nil)

			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
			ctx := user.InjectOrgID(context.Background(), tc.orgID)

			params := logql.SelectLogParams{QueryRequest: &logproto.QueryRequest{
				Selector:  tc.selector,
				Direction: logproto.BACKWARD,
				Limit:     0,
				Shards:    nil,
				Start:     time.Unix(0, 1),
				End:       time.Unix(0, time.Now().UnixNano()),
				Plan:      testutil.MustPlan(tc.selector),
			}}

			// SelectLogs should fail because the rewritten selector has no
			// equality or regexp matcher after stripping __tenant_id__.
			_, err = multiTenantQuerier.SelectLogs(ctx, params)
			require.Error(t, err)
			require.Contains(t, err.Error(), "at least one regexp or equality matcher")

			// Verify the underlying querier was NOT called.
			querier.AssertNotCalled(t, "SelectLogs", mock.Anything, mock.Anything)
		})
	}
}

// TestSelectSamples_TenantIDOnlySelector verifies that SelectSamples validates
// the rewritten selector after __tenant_id__ matchers are stripped. A query
// left with no equality or regexp matcher should be rejected to prevent
// scanning every stream for the matched tenant.
func TestSelectSamples_TenantIDOnlySelector(t *testing.T) {
	for _, tc := range []struct {
		desc     string
		orgID    string
		selector string
	}{
		{
			desc:     "tenant ID only selector becomes empty after stripping",
			orgID:    "1|2",
			selector: `count_over_time({__tenant_id__="1"}[1m])`,
		},
		{
			desc:     "tenant ID with negation matcher leaves no equality matcher",
			orgID:    "1|2",
			selector: `count_over_time({__tenant_id__="1", foo!="bar"}[1m])`,
		},
		{
			desc:     "tenant ID with regex-all matcher leaves no equality matcher",
			orgID:    "1|2",
			selector: `count_over_time({__tenant_id__="1", foo=~".*"}[1m])`,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			querier := newQuerierMock()
			querier.On("SelectSamples", mock.Anything, mock.Anything).Return(func() iter.SampleIterator { return newSampleIterator() }, nil)

			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
			ctx := user.InjectOrgID(context.Background(), tc.orgID)

			params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
				Selector: tc.selector,
				Plan:     testutil.MustPlan(tc.selector),
			}}

			// SelectSamples should fail because the rewritten selector has no
			// equality or regexp matcher after stripping __tenant_id__.
			_, err := multiTenantQuerier.SelectSamples(ctx, params)
			require.Error(t, err)
			require.Contains(t, err.Error(), "at least one regexp or equality matcher")

			// Verify the underlying querier was NOT called.
			querier.AssertNotCalled(t, "SelectSamples", mock.Anything, mock.Anything)
		})
	}
}

func TestMultiTenantQuerierPatterns(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name              string
		orgID             string
		expectedCallCount int // number of times underlying Patterns should be called
		expectedPatterns  []string
	}{
		{
			name:              "single tenant",
			orgID:             "tenant1",
			expectedCallCount: 1,
			expectedPatterns:  []string{"pattern1", "pattern2"},
		},
		{
			name:              "multiple tenants",
			orgID:             "tenant1|tenant2",
			expectedCallCount: 2,
			expectedPatterns:  []string{"pattern1", "pattern2"}, // merged from both tenants
		},
		{
			name:              "three tenants",
			orgID:             "tenant1|tenant2|tenant3",
			expectedCallCount: 3,
			expectedPatterns:  []string{"pattern1", "pattern2"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			querier := newQuerierMock()

			// Mock the Patterns method to return a response
			querier.On("Patterns", mock.Anything, mock.Anything).Return(&logproto.QueryPatternsResponse{
				Series: []*logproto.PatternSeries{
					{
						Pattern: "pattern1",
						Samples: []*logproto.PatternSample{
							{Timestamp: 0, Value: 100},
						},
					},
					{
						Pattern: "pattern2",
						Samples: []*logproto.PatternSample{
							{Timestamp: 0, Value: 50},
						},
					},
				},
			}, nil)

			multiTenantQuerier := NewMultiTenantQuerier(querier, log.NewNopLogger())
			ctx := user.InjectOrgID(context.Background(), tc.orgID)

			req := &logproto.QueryPatternsRequest{
				Query: `{service_name="test"}`,
				Start: now.Add(-1 * time.Hour),
				End:   now,
				Step:  time.Minute.Milliseconds(),
			}

			resp, err := multiTenantQuerier.Patterns(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, resp)

			// Verify the underlying Patterns was called the expected number of times
			querier.AssertNumberOfCalls(t, "Patterns", tc.expectedCallCount)

			// Verify we got the expected patterns
			require.Len(t, resp.Series, len(tc.expectedPatterns))
			foundPatterns := make(map[string]bool)
			for _, series := range resp.Series {
				foundPatterns[series.Pattern] = true
			}
			for _, expectedPattern := range tc.expectedPatterns {
				require.True(t, foundPatterns[expectedPattern], "Expected pattern %s not found", expectedPattern)
			}
		})
	}
}

// tenantLimitsFake returns per-tenant limits from a map.
type tenantLimitsFake map[string]*validation.Limits

func (f tenantLimitsFake) TenantLimits(userID string) *validation.Limits { return f[userID] }
func (f tenantLimitsFake) AllByUserID() map[string]*validation.Limits    { return f }

// Regression test: the multi-tenant querier passes the same request to the
// single-tenant querier once per tenant. The single-tenant querier must not
// write to that shared request. Otherwise one tenant's max_query_lookback
// clamp or store interval leaks into the next tenant's query, which then
// reads a narrower range or skips the ingesters and loses its recent data.
func TestMultiTenantQuerier_DoesNotLeakTimeRangeBetweenTenants(t *testing.T) {
	// Tenant 1 may only look back 2h, tenant 2 has no lookback limit.
	tenant1Limits := defaultLimitsTestConfig()
	tenant1Limits.MaxQueryLookback = model.Duration(2 * time.Hour)
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), tenantLimitsFake{"1": &tenant1Limits})
	require.NoError(t, err)

	conf := mockQuerierConfig()
	conf.QueryIngestersWithin = time.Hour
	conf.IngesterQueryStoreMaxLookback = time.Hour

	end := time.Now()
	start := end.Add(-6 * time.Hour)
	ctx := user.InjectOrgID(context.Background(), "1|2")

	// The time range each tenant's store query covers.
	type timeRange struct{ start, end time.Time }

	// Ingesters and store return no data, so the mocks can be shared by all
	// tenants. The store mock records the range it gets for each tenant.
	newQuerierWithEmptyMocks := func(t *testing.T) (*querierClientMock, *MultiTenantQuerier, map[string]timeRange) {
		queryClient := newQueryClientMock()
		queryClient.On("Recv").Return(nil, io.EOF)
		querySampleClient := newQuerySampleClientMock()
		querySampleClient.On("Recv").Return(nil, io.EOF)

		ingesterClient := newQuerierClientMock()
		ingesterClient.On("Query", mock.Anything, mock.Anything, mock.Anything).Return(queryClient, nil)
		ingesterClient.On("QuerySample", mock.Anything, mock.Anything, mock.Anything).Return(querySampleClient, nil)

		var mtx sync.Mutex
		storeRanges := map[string]timeRange{}
		record := func(ctx context.Context, start, end time.Time) {
			tenantID, err := tenant.TenantID(ctx)
			require.NoError(t, err)
			mtx.Lock()
			defer mtx.Unlock()
			storeRanges[tenantID] = timeRange{start, end}
		}

		store := newStoreMock()
		store.On("SelectLogs", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			params := args.Get(1).(logql.SelectLogParams)
			record(args.Get(0).(context.Context), params.Start, params.End)
		}).Return(iter.NoopEntryIterator, nil)
		store.On("SelectSamples", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			params := args.Get(1).(logql.SelectSampleParams)
			record(args.Get(0).(context.Context), params.Start, params.End)
		}).Return(iter.NoopSampleIterator, nil)

		querier, err := newQuerier(
			conf,
			mockIngesterClientConfig(),
			newIngesterClientMockFactory(ingesterClient),
			mockReadRingWithOneActiveIngester(),
			&mockDeleteGettter{},
			store, limits)
		require.NoError(t, err)
		return ingesterClient, NewMultiTenantQuerier(querier, log.NewNopLogger()), storeRanges
	}

	// Each tenant queries the store from its own start up to the
	// ingester boundary, and the ingesters for the rest.
	assertStoreRanges := func(t *testing.T, storeRanges map[string]timeRange) {
		require.Len(t, storeRanges, 2)
		require.WithinDuration(t, end.Add(-2*time.Hour), storeRanges["1"].start, 5*time.Second)
		require.Equal(t, start, storeRanges["2"].start)
		for _, id := range []string{"1", "2"} {
			require.WithinDuration(t, end.Add(-time.Hour), storeRanges[id].end, 5*time.Second)
		}
	}

	// Tenants are queried in map order, which is random. Repeat so the leak
	// shows up whichever tenant goes first.
	const runs = 10

	t.Run("SelectLogs", func(t *testing.T) {
		for range runs {
			ingesterClient, multiTenantQuerier, storeRanges := newQuerierWithEmptyMocks(t)

			selector := `{app="foo"}`
			req := &logproto.QueryRequest{
				Selector:  selector,
				Limit:     1000,
				Start:     start,
				End:       end,
				Direction: logproto.FORWARD,
				Plan:      testutil.MustPlan(selector),
			}
			it, err := multiTenantQuerier.SelectLogs(ctx, logql.SelectLogParams{QueryRequest: req})
			require.NoError(t, err)
			require.NoError(t, it.Close())

			ingesterClient.AssertNumberOfCalls(t, "Query", 2)
			assertStoreRanges(t, storeRanges)
			require.Equal(t, start, req.Start)
			require.Equal(t, end, req.End)
		}
	})

	t.Run("SelectSamples", func(t *testing.T) {
		for range runs {
			ingesterClient, multiTenantQuerier, storeRanges := newQuerierWithEmptyMocks(t)

			selector := `count_over_time({app="foo"}[1m])`
			req := &logproto.SampleQueryRequest{
				Selector: selector,
				Start:    start,
				End:      end,
				Plan:     testutil.MustPlan(selector),
			}
			it, err := multiTenantQuerier.SelectSamples(ctx, logql.SelectSampleParams{SampleQueryRequest: req})
			require.NoError(t, err)
			require.NoError(t, it.Close())

			ingesterClient.AssertNumberOfCalls(t, "QuerySample", 2)
			assertStoreRanges(t, storeRanges)
			require.Equal(t, start, req.Start)
			require.Equal(t, end, req.End)
		}
	})
}
