package labelquery

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logcli/client"
	"github.com/grafana/loki/v3/pkg/loghttp"
)

type testLabelClient struct {
	client.Client
	response *loghttp.LabelResponse
	err      error
}

func (c *testLabelClient) ListLabelNames(_ bool, _, _ time.Time) (*loghttp.LabelResponse, error) {
	return c.response, c.err
}

func (c *testLabelClient) ListLabelValues(_ string, _ bool, _, _ time.Time) (*loghttp.LabelResponse, error) {
	return c.response, c.err
}

func TestLabelQueryListLabels(t *testing.T) {
	expected := []string{"app", "cluster"}
	q := &LabelQuery{}

	labels, err := q.ListLabels(&testLabelClient{response: &loghttp.LabelResponse{Data: expected}})
	require.NoError(t, err)
	require.Equal(t, expected, labels)

	expectedErr := errors.New("list labels failed")
	_, err = q.ListLabels(&testLabelClient{err: expectedErr})
	require.ErrorIs(t, err, expectedErr)
}

func TestLabelQueryDoLabels(t *testing.T) {
	q := &LabelQuery{LabelName: "app"}

	require.NoError(t, q.DoLabels(&testLabelClient{response: &loghttp.LabelResponse{Data: []string{"loki"}}}))

	expectedErr := errors.New("list label values failed")
	require.ErrorIs(t, q.DoLabels(&testLabelClient{err: expectedErr}), expectedErr)
}

type testQueryLabelClient struct {
	testLabelClient
	gotName  string
	gotQuery string
	gotQuiet bool
	gotStart time.Time
	gotEnd   time.Time
}

func (c *testQueryLabelClient) ListLabelNamesWithQuery(queryStr string, quiet bool, start, end time.Time) (*loghttp.LabelResponse, error) {
	c.gotQuery = queryStr
	c.gotQuiet = quiet
	c.gotStart = start
	c.gotEnd = end
	return c.response, c.err
}

func (c *testQueryLabelClient) ListLabelValuesWithQuery(name, queryStr string, quiet bool, start, end time.Time) (*loghttp.LabelResponse, error) {
	c.gotName = name
	c.gotQuery = queryStr
	c.gotQuiet = quiet
	c.gotStart = start
	c.gotEnd = end
	return c.response, c.err
}

func TestLabelQueryListLabelsWithQuery(t *testing.T) {
	start := time.Unix(1700000000, 0)
	end := time.Unix(1700003600, 0)

	t.Run("label names with query", func(t *testing.T) {
		tc := &testQueryLabelClient{
			testLabelClient: testLabelClient{
				response: &loghttp.LabelResponse{Data: []string{"job", "source"}},
			},
		}
		q := &LabelQuery{
			Query: `{source="test"}`,
			Quiet: true,
			Start: start,
			End:   end,
		}

		got, err := q.ListLabels(tc)
		require.NoError(t, err)
		require.Equal(t, []string{"job", "source"}, got)
		require.Empty(t, tc.gotName)
		require.Equal(t, `{source="test"}`, tc.gotQuery)
		require.True(t, tc.gotQuiet)
		require.Equal(t, start, tc.gotStart)
		require.Equal(t, end, tc.gotEnd)
	})

	t.Run("label values with query", func(t *testing.T) {
		tc := &testQueryLabelClient{
			testLabelClient: testLabelClient{
				response: &loghttp.LabelResponse{Data: []string{"api", "worker"}},
			},
		}
		q := &LabelQuery{
			LabelName: "job",
			Query:     `{source="test"}`,
			Quiet:     true,
			Start:     start,
			End:       end,
		}

		got, err := q.ListLabels(tc)
		require.NoError(t, err)
		require.Equal(t, []string{"api", "worker"}, got)
		require.Equal(t, "job", tc.gotName)
		require.Equal(t, `{source="test"}`, tc.gotQuery)
		require.True(t, tc.gotQuiet)
		require.Equal(t, start, tc.gotStart)
		require.Equal(t, end, tc.gotEnd)
	})

	t.Run("client without query support returns error when query is set", func(t *testing.T) {
		q := &LabelQuery{
			LabelName: "job",
			Query:     `{source="test"}`,
		}

		_, err := q.ListLabels(&testLabelClient{})
		require.ErrorContains(t, err, "does not support filtering labels with a query selector")
	})
}
