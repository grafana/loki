package symbolizer

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func TestSymbolizer_GetString(t *testing.T) {
	t.Run("returns one string for equal strings", func(t *testing.T) {
		var s Symbolizer

		first := s.GetString(strings.Clone("loki"))
		second := s.GetString(strings.Clone("loki"))

		requireSameData(t, first, second)
	})

	t.Run("stores a clone of the string", func(t *testing.T) {
		var s Symbolizer
		name := strings.Clone("loki")

		got := s.GetString(name)

		require.Equal(t, name, got)
		require.NotSame(t, unsafe.StringData(name), unsafe.StringData(got))
	})

	t.Run("returns the string that GetBytes stored", func(t *testing.T) {
		var s Symbolizer

		fromBytes := s.GetBytes([]byte("loki"))

		requireSameData(t, fromBytes, s.GetString("loki"))
	})

	t.Run("returns an empty string for an empty string", func(t *testing.T) {
		var s Symbolizer

		require.Empty(t, s.GetString(""))
	})

	t.Run("keeps every string when the symbolizer is the zero value", func(t *testing.T) {
		var s Symbolizer
		const n = 1000

		first := make([]string, n)
		for i := range first {
			first[i] = s.GetString(fmt.Sprint(i))
		}

		for i := range first {
			requireSameData(t, first[i], s.GetString(fmt.Sprint(i)))
		}
	})

	t.Run("discards entries when the cache exceeds the maximum size", func(t *testing.T) {
		const maxSize = 100
		s := New(0, maxSize)

		for i := range 10 * maxSize {
			require.Equal(t, fmt.Sprint(i), s.GetString(fmt.Sprint(i)))
		}

		require.LessOrEqual(t, len(s.symbols), maxSize+1)
	})
}

func TestSymbolizer_GetStringUnsafe(t *testing.T) {
	t.Run("stores the string without a copy", func(t *testing.T) {
		var s Symbolizer
		name := strings.Clone("loki")

		got := s.GetStringUnsafe(name)

		requireSameData(t, name, got)
	})

	t.Run("returns the first string for equal strings", func(t *testing.T) {
		var s Symbolizer
		first := strings.Clone("loki")

		s.GetStringUnsafe(first)
		got := s.GetStringUnsafe(strings.Clone("loki"))

		requireSameData(t, first, got)
	})

	t.Run("returns the string that GetString stored", func(t *testing.T) {
		var s Symbolizer

		stored := s.GetString("loki")

		requireSameData(t, stored, s.GetStringUnsafe(strings.Clone("loki")))
	})

	t.Run("returns the string that GetBytes stored", func(t *testing.T) {
		var s Symbolizer

		stored := s.GetBytes([]byte("loki"))

		requireSameData(t, stored, s.GetStringUnsafe(strings.Clone("loki")))
	})

	t.Run("returns an empty string for an empty string", func(t *testing.T) {
		var s Symbolizer

		require.Empty(t, s.GetStringUnsafe(""))
	})

	t.Run("discards entries when the cache exceeds the maximum size", func(t *testing.T) {
		const maxSize = 100
		s := New(0, maxSize)

		for i := range 10 * maxSize {
			require.Equal(t, fmt.Sprint(i), s.GetStringUnsafe(fmt.Sprint(i)))
		}

		require.LessOrEqual(t, len(s.symbols), maxSize+1)
	})
}

func TestSymbolizer_GetBytes(t *testing.T) {
	t.Run("returns one string for equal bytes", func(t *testing.T) {
		var s Symbolizer

		first := s.GetBytes([]byte("loki"))
		second := s.GetBytes([]byte("loki"))

		requireSameData(t, first, second)
	})

	t.Run("does not keep the bytes", func(t *testing.T) {
		var s Symbolizer
		buf := []byte("loki")

		got := s.GetBytes(buf)
		copy(buf, "tail")

		require.Equal(t, "loki", got)
		require.Equal(t, "loki", s.GetBytes([]byte("loki")))
	})

	t.Run("returns the string that GetString stored", func(t *testing.T) {
		var s Symbolizer

		fromString := s.GetString("loki")

		requireSameData(t, fromString, s.GetBytes([]byte("loki")))
	})

	t.Run("returns an empty string for empty bytes", func(t *testing.T) {
		var s Symbolizer

		require.Empty(t, s.GetBytes(nil))
	})

	t.Run("keeps every string when the symbolizer is the zero value", func(t *testing.T) {
		var s Symbolizer
		const n = 1000

		first := make([]string, n)
		for i := range first {
			first[i] = s.GetBytes([]byte(fmt.Sprint(i)))
		}

		for i := range first {
			requireSameData(t, first[i], s.GetBytes([]byte(fmt.Sprint(i))))
		}
	})
}

func TestSymbolizer_Reset(t *testing.T) {
	t.Run("drops the cached strings", func(t *testing.T) {
		var s Symbolizer
		before := s.GetString("loki")

		s.Reset()
		after := s.GetString(strings.Clone("loki"))

		require.Equal(t, before, after)
		require.NotSame(t, unsafe.StringData(before), unsafe.StringData(after))
	})
}

func TestLastString_GetBytes(t *testing.T) {
	t.Run("returns the previous string while the bytes stay equal", func(t *testing.T) {
		var l LastString

		first := l.GetBytes([]byte("loki"))
		second := l.GetBytes([]byte("loki"))

		requireSameData(t, first, second)
	})

	t.Run("returns a new string when the bytes change", func(t *testing.T) {
		var l LastString

		first := l.GetBytes([]byte("loki"))
		second := l.GetBytes([]byte("mimir"))

		require.Equal(t, "loki", first)
		require.Equal(t, "mimir", second)
		requireSameData(t, second, l.GetBytes([]byte("mimir")))
	})

	t.Run("does not keep the bytes", func(t *testing.T) {
		var l LastString
		buf := []byte("loki")

		got := l.GetBytes(buf)
		copy(buf, "tail")

		require.Equal(t, "loki", got)
		require.Equal(t, "tail", l.GetBytes(buf))
	})

	t.Run("returns an empty string for empty bytes", func(t *testing.T) {
		var l LastString

		require.Empty(t, l.GetBytes(nil))
		require.Empty(t, l.GetBytes([]byte{}))
	})
}

func requireSameData(t *testing.T, a, b string) {
	t.Helper()
	require.Equal(t, a, b)
	require.Same(t, unsafe.StringData(a), unsafe.StringData(b))
}
