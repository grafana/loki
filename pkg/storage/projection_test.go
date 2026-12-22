package storage

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

func TestSampleProjection(t *testing.T) {
	for _, tc := range []struct {
		query        string
		body, length bool
	}{
		{`sum by (job) (count_over_time({job="test"}[1m]))`, false, false},
		{`rate({job="test"}[1m])`, false, false},
		{`absent_over_time({job="test"}[1m])`, false, false},
		{`bytes_over_time({job="test"}[1m])`, false, true},
		{`bytes_rate({job="test"}[1m])`, false, true},
		{`count_over_time({job="test"} | status="500" [1m])`, false, false},
		{`sum_over_time({job="test"} | unwrap latency | __error__="" [1m])`, false, false},
		{`count_over_time({job="test"} | label_format renamed=status [1m])`, false, false},
		{`count_over_time({job="test"} | label_format original="{{ __line__ }}" [1m])`, true, false},
		{`count_over_time({job="test"} |= "error" [1m])`, true, false},
		{`count_over_time({job="test"} | logfmt [1m])`, true, false},
		{`count_over_time({job="test"} | json [1m])`, true, false},
		{`bytes_over_time({job="test"} | line_format "{{.status}}" [1m])`, true, true},
		{`vector(1)`, true, false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			expr, err := syntax.ParseSampleExpr(tc.query)
			require.NoError(t, err)
			p, err := sampleProjection(expr, false)
			require.NoError(t, err)
			require.True(t, p.NeedMetadata)
			require.Equal(t, tc.body, p.NeedBody)
			require.Equal(t, tc.length, p.NeedLength)
			p, err = sampleProjection(expr, true)
			require.NoError(t, err)
			require.True(t, p.NeedBody, "opaque wrappers/deletes/filters must retain original lines")
		})
	}
}

type unknownProjectionStage struct{ syntax.StageExpr }

func TestSampleProjectionUnknownStage(t *testing.T) {
	expr, err := syntax.ParseSampleExpr(`count_over_time({job="test"} | status="500" [1m])`)
	require.NoError(t, err)
	expr.Walk(func(e syntax.Expr) bool {
		if p, ok := e.(*syntax.PipelineExpr); ok {
			p.MultiStages[0] = unknownProjectionStage{p.MultiStages[0]}
		}
		return true
	})
	p, err := sampleProjection(expr, false)
	require.NoError(t, err)
	require.True(t, p.NeedBody)
}
