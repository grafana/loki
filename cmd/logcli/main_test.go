package main

import (
	"testing"

	"github.com/alecthomas/kingpin/v2"
	"github.com/stretchr/testify/require"
)

func TestContinueOnErrorsValidation(t *testing.T) {
	for _, mode := range []string{"stdin", "tail", "follow"} {
		t.Run(mode, func(t *testing.T) {
			app := kingpin.New("logcli", "")
			cmd := app.Command("query", "")
			q := newQuery(false, cmd)
			_, err := app.Parse([]string{"query", "--continue-on-errors", `{job="api"}`})
			require.NoError(t, err)
			require.NoError(t, validateRangeQuery(q, false, false, false))
			require.ErrorContains(t, validateRangeQuery(q, mode == "stdin", mode == "tail", mode == "follow"), "--"+mode)
		})
	}
}
