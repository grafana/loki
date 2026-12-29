package flagext

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepeatableStringSlice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   []string
	}{
		{"absent", nil, []string{"default0", "default1"}},
		{"single", []string{"a"}, []string{"a"}},
		{"CSV", []string{"a,b"}, []string{"a", "b"}},
		{"repeated", []string{"a", "b,c", "a"}, []string{"a", "b", "c", "a"}},
		{"trim and skip empty items", []string{" a , ,b, ", " c "}, []string{"a", "b", "c"}},
		{"clear", []string{""}, nil},
		{"only empty items", []string{" , , "}, nil},
		{"clear earlier values", []string{"a", ""}, nil},
		{"append after clear", []string{"", "b"}, []string{"b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := []string{"default0", "default1"}
			v := NewRepeatableStringSlice(&names)
			require.Equal(t, "default0,default1", v.String())
			for range 2 {
				v.ResetParse()
				for _, value := range tc.values {
					require.NoError(t, v.Set(value))
				}
				require.Equal(t, tc.want, names)
			}
		})
	}
}
