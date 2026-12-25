package base

import (
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func TestParseLabels(t *testing.T) {
	for name, tc := range map[string]struct {
		input    string
		expected []labels.Label
		err      bool
	}{
		"empty": {input: ""},
		"single": {
			input:    "team:infra",
			expected: []labels.Label{{Name: "team", Value: "infra"}},
		},
		"multiple": {
			input:    "namespace:delta,foo:bar",
			expected: []labels.Label{{Name: "namespace", Value: "delta"}, {Name: "foo", Value: "bar"}},
		},
		"value containing a colon": {
			input:    "url:http://example.com:8080",
			expected: []labels.Label{{Name: "url", Value: "http://example.com:8080"}},
		},
		"missing separator":           {input: "foo", err: true},
		"one entry missing separator": {input: "foo:bar,baz", err: true},
		"empty name":                  {input: ":bar", err: true},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				got []labels.Label
				err error
			)
			require.NotPanics(t, func() { got, err = parseLabels(tc.input) })
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expected, got)
		})
	}
}
