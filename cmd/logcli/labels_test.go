package main

import (
	"testing"
	"time"

	"github.com/alecthomas/kingpin/v2"
	"github.com/stretchr/testify/require"
)

func TestNewLabelQueryFlags(t *testing.T) {
	tests := []struct {
		name              string
		args              []string
		expectedLabelName string
		expectedQuery     string
		expectedWindow    time.Duration
	}{
		{
			name:              "label name only",
			args:              []string{"labels", "job"},
			expectedLabelName: "job",
			expectedQuery:     "",
			expectedWindow:    time.Hour,
		},
		{
			name:              "query without label name",
			args:              []string{"labels", `--query={source="test"}`},
			expectedLabelName: "",
			expectedQuery:     `{source="test"}`,
			expectedWindow:    time.Hour,
		},
		{
			name:              "label name with query and since",
			args:              []string{"labels", "--since=78h", `--query={source="test"}`, "job"},
			expectedLabelName: "job",
			expectedQuery:     `{source="test"}`,
			expectedWindow:    78 * time.Hour,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testApp := kingpin.New("logcli-test", "")
			cmd := testApp.Command("labels", "Find values for a given label.")
			q := newLabelQuery(cmd)

			_, err := testApp.Parse(tc.args)
			require.NoError(t, err)
			require.Equal(t, tc.expectedLabelName, q.LabelName)
			require.Equal(t, tc.expectedQuery, q.Query)
			require.Equal(t, tc.expectedWindow, q.End.Sub(q.Start))
		})
	}
}
