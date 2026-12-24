package queryrange

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/grafana/dskit/httpgrpc"
	"github.com/stretchr/testify/require"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

// intermediateSeriesLimitBody returns the body of the error a querier sends to the query-frontend
// when a job hits the intermediate series limit.
func intermediateSeriesLimitBody() string {
	return logqlerr.NewIntermediateSeriesLimitError(100).Error()
}

// runIntermediateSeriesSuggestion runs query through the middleware over a handler that fails with err,
// and returns the error the middleware returns.
func runIntermediateSeriesSuggestion(t *testing.T, query string, err error) error {
	t.Helper()
	next := queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
		return nil, err
	})
	_, got := IntermediateSeriesSuggestionMiddleware().Wrap(next).Do(context.Background(), &LokiRequest{Query: query})
	return got
}

func TestIntermediateSeriesSuggestionMiddleware_ShouldSuggestAnAlternativeFromTheOriginalQuery(t *testing.T) {
	tests := map[string]struct {
		query    string
		expected []string
	}{
		"topk without grouping suggests approx_topk": {
			query:    `topk(10, rate({app="a"} | json [5m]))`,
			expected: []string{"`approx_topk(10, rate({app=\"a\"} | json[5m]))`"},
		},
		"topk by suggests reducing labels first": {
			query:    `topk by (job) (3, rate({app="a"} | json [5m]))`,
			expected: []string{"`topk(3, sum by (job) (rate({app=\"a\"} | json[5m])))`"},
		},
		"bottomk suggests reducing labels first": {
			query:    `bottomk(5, rate({app="a"} | json [5m]))`,
			expected: []string{"`bottomk(5, sum by (<labels>) (rate({app=\"a\"} | json[5m])))`"},
		},
		"bare range aggregation suggests sum by": {
			query:    `rate({app="a"} | json [5m])`,
			expected: []string{"`sum by (<labels>) (rate({app=\"a\"} | json[5m]))`"},
		},
		"bare non-additive range aggregation suggests by on the range aggregation": {
			query:    `max_over_time({app="a"} | json | unwrap latency [5m])`,
			expected: []string{"`max_over_time({app=\"a\"} | json | unwrap latency[5m]) by (<labels>)`"},
		},
		"avg over a range aggregation suggests aggregating away labels": {
			query:    `avg(rate({app="a"} | json [5m]))`,
			expected: []string{"`sum by (<labels>) (rate({app=\"a\"} | json[5m]))`"},
		},
		"count over a parsed field suggests approx_count_distinct": {
			query:    `count(rate({app="a"} | logfmt [5m]))`,
			expected: []string{"`approx_count_distinct(<field>, {app=\"a\"} | logfmt[5m]) by (<labels>)`"},
		},
		"json with no parameters suggests naming the fields": {
			query:    `max(rate({app="a"} | json [5m]))`,
			expected: []string{"`| json <field1>, <field2>`", "`| keep <label1>, <label2>`"},
		},
		"logfmt with no parameters suggests naming the fields": {
			query:    `stddev(rate({app="a"} | logfmt [5m]))`,
			expected: []string{"`| logfmt <field1>, <field2>`", "`| keep <label1>, <label2>`"},
		},
		"no parser suggests drop or keep": {
			query:    `rate({app="a"} [5m])`,
			expected: []string{"`| drop <label1>, <label2>`", "`| keep <label1>, <label2>`"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			body := intermediateSeriesLimitBody()
			err := runIntermediateSeriesSuggestion(t, tc.query, httpgrpc.Errorf(http.StatusBadRequest, "%s", body))

			resp, ok := httpgrpc.HTTPResponseFromError(err)
			require.True(t, ok)
			require.Equal(t, int32(http.StatusBadRequest), resp.Code)
			require.Contains(t, string(resp.Body), body+". You could instead ")
			for _, expected := range tc.expected {
				require.Contains(t, string(resp.Body), expected)
			}
		})
	}
}

func TestIntermediateSeriesSuggestionMiddleware_ShouldPassTheErrorThroughWhenThereIsNoSuggestion(t *testing.T) {
	tests := map[string]string{
		"sum over a range aggregation":      `sum by (status) (rate({app="a"} | json [5m]))`,
		"sort over a sum":                   `sort(sum by (status) (rate({app="a"} | json [5m])))`,
		"a query that does not parse":       `rate({app="a"`,
		"a query that is not a sample expr": `{app="a"} | json`,
	}

	for name, query := range tests {
		t.Run(name, func(t *testing.T) {
			original := httpgrpc.Errorf(http.StatusBadRequest, "%s", intermediateSeriesLimitBody())
			require.Equal(t, original, runIntermediateSeriesSuggestion(t, query, original))
		})
	}
}

func TestIntermediateSeriesSuggestionMiddleware_ShouldOnlySuggestWhatTheQueryLacks(t *testing.T) {
	tests := map[string]struct {
		query      string
		notContain []string
	}{
		"parser with parameters": {
			query:      `max(rate({app="a"} | json status, path [5m]))`,
			notContain: []string{"name the fields", "`| drop <label1>, <label2>`"},
		},
		"parser followed by keep": {
			query:      `max(rate({app="a"} | json | keep status [5m]))`,
			notContain: []string{"name the fields", "`| drop <label1>, <label2>`"},
		},
		"no parser with drop": {
			query:      `rate({app="a"} | drop pod [5m])`,
			notContain: []string{"`| drop <label1>, <label2>`"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			original := httpgrpc.Errorf(http.StatusBadRequest, "%s", intermediateSeriesLimitBody())
			resp, ok := httpgrpc.HTTPResponseFromError(runIntermediateSeriesSuggestion(t, tc.query, original))
			require.True(t, ok)
			require.Contains(t, string(resp.Body), "You could instead")
			for _, s := range tc.notContain {
				require.NotContains(t, string(resp.Body), s)
			}
		})
	}
}

func TestIntermediateSeriesSuggestionMiddleware_ShouldPassOtherErrorsThroughUnchanged(t *testing.T) {
	tests := map[string]error{
		"a series limit error":                           httpgrpc.Errorf(http.StatusBadRequest, "%s", logqlerr.NewSeriesLimitError(10).Error()),
		"an intermediate series error that is not a 400": httpgrpc.Errorf(http.StatusInternalServerError, "%s", intermediateSeriesLimitBody()),
		"a plain error":                                  errors.New("boom"),
	}

	for name, original := range tests {
		t.Run(name, func(t *testing.T) {
			got := runIntermediateSeriesSuggestion(t, `rate({app="a"} | json [5m])`, original)
			require.Equal(t, original, got)
		})
	}
}

func TestIntermediateSeriesSuggestionMiddleware_ShouldPassASuccessThrough(t *testing.T) {
	next := queryrangebase.HandlerFunc(func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
		return &LokiResponse{Status: "success"}, nil
	})
	resp, err := IntermediateSeriesSuggestionMiddleware().Wrap(next).Do(context.Background(), &LokiRequest{Query: `rate({app="a"} [5m])`})
	require.NoError(t, err)
	require.Equal(t, &LokiResponse{Status: "success"}, resp)
}
