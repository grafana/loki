package log

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLeadingLineFilter(t *testing.T) {
	stage := func(match string, ty LineMatchType) Stage {
		f, err := NewFilter(match, ty)
		require.NoError(t, err)
		return f.ToStage()
	}
	ip, err := NewIPLineFilter("10.0.0.1", LineMatchEqual)
	require.NoError(t, err)
	format, err := NewFormatter("keep")
	require.NoError(t, err)
	keep := stage("keep", LineMatchEqual)

	for _, tc := range []struct {
		name           string
		stages         Stages
		accept, reject string // both empty: no leading filter
	}{
		{name: "no stages"},
		{name: "parser first", stages: Stages{NewLogfmtParser(false, false), keep}},
		{name: "line_format first", stages: Stages{format, keep}},
		{name: "contains", stages: Stages{keep}, accept: "keep", reject: "drop"},
		{name: "not contains", stages: Stages{stage("drop", LineMatchNotEqual)}, accept: "keep", reject: "drop"},
		{name: "regexp", stages: Stages{stage("k.+p$", LineMatchRegexp)}, accept: "keep", reject: "drop"},
		{name: "not regexp", stages: Stages{stage("d.+p$", LineMatchNotRegexp)}, accept: "keep", reject: "drop"},
		{name: "pattern", stages: Stages{stage("keep <_>", LineMatchPattern)}, accept: "keep me", reject: "drop me"},
		{name: "ip", stages: Stages{ip}, accept: "from 10.0.0.1", reject: "from 10.0.0.2"},
		{name: "no-op before a filter", stages: Stages{NoopStage, keep}, accept: "keep", reject: "drop"},
		{name: "two filters", stages: Stages{keep, stage("me", LineMatchEqual)}, accept: "keep me", reject: "keep"},
		{name: "stops at the parser", stages: Stages{keep, NewLogfmtParser(false, false), stage("me", LineMatchEqual)}, accept: "keep", reject: "drop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := leadingLineFilter(tc.stages)
			if tc.accept == "" {
				require.Nil(t, filter)
				return
			}
			require.True(t, filter([]byte(tc.accept)))
			require.False(t, filter([]byte(tc.reject)))
		})
	}
}
