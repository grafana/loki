package log

import (
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func TestMACLineFilter(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		ty      LineMatchType
		line    string
		match   bool
	}{
		// Colon-separated query matching all 3 formats (case-insensitive)
		{
			name:    "colon query matches isc-dhcpd colon log",
			pattern: "d0:94:62:f8:eb:33",
			ty:      LineMatchEqual,
			line:    "DHCPACK to 10.10.11.165 (d0:94:62:f8:eb:33) via eth0",
			match:   true,
		},
		{
			name:    "colon query matches cisco dot log",
			pattern: "d0:94:62:f8:eb:33",
			ty:      LineMatchEqual,
			line:    "Invalid ARPs (Req) on Gi5/0/3, vlan 4.([d094.62f8.eb33/169.254.229.171/0000.0000.0000/169.254.229.171/09:14:16 BST Mon May 23 2022])",
			match:   true,
		},
		{
			name:    "colon query matches windows hyphen uppercase log",
			pattern: "d0:94:62:f8:eb:33",
			ty:      LineMatchEqual,
			line:    "Physical Address. . . . . . . . . : D0-94-62-F8-EB-33",
			match:   true,
		},
		// Cisco dot query matching colon & hyphen logs
		{
			name:    "cisco dot query matches colon log",
			pattern: "D094.62F8.EB33",
			ty:      LineMatchEqual,
			line:    "client=d0:94:62:f8:eb:33 connected",
			match:   true,
		},
		// Hyphen query matching colon & cisco dot logs
		{
			name:    "hyphen query matches cisco dot log",
			pattern: "D0-94-62-F8-EB-33",
			ty:      LineMatchEqual,
			line:    "mac=d094.62f8.eb33",
			match:   true,
		},
		// Boundary checks: should not partially match longer hex/IPv6/EUI-64 sequences
		{
			name:    "does not match partial ipv6 or longer colon sequence",
			pattern: "d0:94:62:f8:eb:33",
			ty:      LineMatchEqual,
			line:    "addr=ab:d0:94:62:f8:eb:33:01",
			match:   false,
		},
		{
			name:    "does not match longer hex token",
			pattern: "d0:94:62:f8:eb:33",
			ty:      LineMatchEqual,
			line:    "addr=ffd0:94:62:f8:eb:33",
			match:   false,
		},
		{
			name:    "does not match different mac",
			pattern: "d0:94:62:f8:eb:33",
			ty:      LineMatchEqual,
			line:    "DHCPACK to 10.10.11.165 (d0:94:62:f8:eb:34) via eth0",
			match:   false,
		},
		// LineMatchNotEqual
		{
			name:    "not equal when mac absent",
			pattern: "d0:94:62:f8:eb:33",
			ty:      LineMatchNotEqual,
			line:    "DHCPACK to 10.10.11.165 (aa:bb:cc:dd:ee:ff) via eth0",
			match:   true,
		},
		{
			name:    "not equal when mac present in another format",
			pattern: "d0:94:62:f8:eb:33",
			ty:      LineMatchNotEqual,
			line:    "Physical Address: D0-94-62-F8-EB-33",
			match:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, err := NewMACLineFilter(tc.pattern, tc.ty)
			require.NoError(t, err)
			require.Equal(t, tc.match, f.Filter([]byte(tc.line)))

			_, ok := f.Process(0, UnsafeBytes{UnsafeData: []byte(tc.line)}, nil)
			require.Equal(t, tc.match, ok)
		})
	}
}

func TestMACLineFilterErrors(t *testing.T) {
	_, err := NewMACLineFilter("not-a-mac", LineMatchEqual)
	require.ErrorIs(t, err, ErrMACFilterInvalidPattern)

	_, err = NewMACLineFilter("00:00:5e:00:53:01:02:03", LineMatchEqual)
	require.ErrorIs(t, err, ErrMACFilterInvalidPattern)

	_, err = NewMACLineFilter("d0:94:62:f8:eb:33", LineMatchRegexp)
	require.ErrorIs(t, err, ErrMACFilterInvalidOperation)
}

func TestMACLabelFilter(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		label   string
		ty      LabelFilterType
		labels  labels.Labels
		match   bool
	}{
		{
			name:    "equal matches across formats",
			pattern: "d0:94:62:f8:eb:33",
			label:   "mac",
			ty:      LabelFilterEqual,
			labels:  labels.FromStrings("mac", "D0-94-62-F8-EB-33"),
			match:   true,
		},
		{
			name:    "equal mismatch",
			pattern: "d0:94:62:f8:eb:33",
			label:   "mac",
			ty:      LabelFilterEqual,
			labels:  labels.FromStrings("mac", "00:11:22:33:44:55"),
			match:   false,
		},
		{
			name:    "not equal matches different mac",
			pattern: "d0:94:62:f8:eb:33",
			label:   "mac",
			ty:      LabelFilterNotEqual,
			labels:  labels.FromStrings("mac", "0011.2233.4455"),
			match:   true,
		},
		{
			name:    "missing label returns false",
			pattern: "d0:94:62:f8:eb:33",
			label:   "mac",
			ty:      LabelFilterNotEqual,
			labels:  labels.FromStrings("other", "val"),
			match:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := NewMACLabelFilter(tc.pattern, tc.label, tc.ty)
			require.NoError(t, f.PatternError())

			lbs := NewBaseLabelsBuilder().ForLabels(tc.labels, labels.StableHash(tc.labels))
			_, ok := f.Process(0, UnsafeBytes{}, lbs)
			require.Equal(t, tc.match, ok)
		})
	}
}

func TestMACLabelFilterStringAndError(t *testing.T) {
	f := NewMACLabelFilter("d0:94:62:f8:eb:33", "hwaddr", LabelFilterEqual)
	require.NoError(t, f.PatternError())
	require.Equal(t, `hwaddr=mac("d0:94:62:f8:eb:33")`, f.String())
	require.Equal(t, []string{"hwaddr"}, f.RequiredLabelNames())

	fNeq := NewMACLabelFilter("d0:94:62:f8:eb:33", "hwaddr", LabelFilterNotEqual)
	require.Equal(t, `hwaddr!=mac("d0:94:62:f8:eb:33")`, fNeq.String())

	fBad := NewMACLabelFilter("invalid", "hwaddr", LabelFilterEqual)
	require.ErrorIs(t, fBad.PatternError(), ErrMACFilterInvalidPattern)
}
