//go:build !slicelabels && !dedupelabels

package log

import (
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func TestHashSortedBuffer(t *testing.T) {
	// An entry takes len(name)+len(value)+2 bytes of the buffer.
	entry := func(name string, size int) labels.Label {
		return labels.Label{Name: name, Value: strings.Repeat("v", size-len(name)-2)}
	}
	small := []labels.Label{{Name: "level", Value: "info"}}
	large := []labels.Label{entry("a", hashBufferSize/2+1), entry("b", hashBufferSize/2+1)}

	for scenario, lbs := range map[string][]labels.Label{
		"a label set below the buffer size": small,
		"a label set over the buffer size":  large,
	} {
		t.Run(scenario+" allocates nothing for one call on a new hasher", func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				h := newHasher()
				h.HashSorted(lbs)
			})

			require.Zero(t, allocs)
		})

		t.Run(scenario+" allocates nothing for hashesOnStack calls on a new hasher", func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				h := newHasher()
				for range hashesOnStack {
					h.HashSorted(lbs)
				}
			})

			require.Zero(t, allocs)
		})

		t.Run(scenario+" allocates only the buffer for hashesOnStack+1 calls on a new hasher", func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				h := newHasher()
				for range hashesOnStack + 1 {
					h.HashSorted(lbs)
				}
			})

			require.Equal(t, 1.0, allocs)
		})
	}

	t.Run("a zero value hasher hashes like StableHash on every call", func(t *testing.T) {
		var h hasher
		want := labels.StableHash(labels.New(small...))
		for range hashesOnStack + 3 {
			require.Equal(t, want, h.HashSorted(small))
		}
	})

	t.Run("a zero value hasher allocates nothing for hashesOnStack calls", func(t *testing.T) {
		allocs := testing.AllocsPerRun(100, func() {
			var h hasher
			for range hashesOnStack {
				h.HashSorted(small)
			}
		})

		require.Zero(t, allocs)
	})

	t.Run("a hasher keeps its scratch buffer at the buffer size after it hashes a huge label set", func(t *testing.T) {
		huge := []labels.Label{entry("a", 8*hashBufferSize)}
		var h hasher
		for range 2 * hashesOnStack {
			h.HashSorted(huge)
		}

		require.Equal(t, hashBufferSize, cap(h.scratch))
	})

	t.Run("hashers on different goroutines hash different label sets like StableHash", func(t *testing.T) {
		sets := [][]labels.Label{
			small,
			{{Name: "level", Value: "debug"}, {Name: "pod", Value: "pod-1"}},
			large,
			{entry("a", hashBufferSize/2+2), entry("b", hashBufferSize/2+2)},
		}
		mismatches := make([]int, len(sets))

		var wg sync.WaitGroup
		for i, lbs := range sets {
			wg.Go(func() {
				want := labels.StableHash(labels.New(lbs...))
				var h hasher
				for range 10 * hashesOnStack {
					if h.HashSorted(lbs) != want {
						mismatches[i]++
					}
				}
			})
		}
		wg.Wait()

		require.Equal(t, make([]int, len(sets)), mismatches)
	})

	boundaries := map[string][]labels.Label{
		"an entry one byte below the buffer size":                  {entry("a", hashBufferSize-1)},
		"an entry of the buffer size":                              {entry("a", hashBufferSize)},
		"an entry one byte above the buffer size":                  {entry("a", hashBufferSize+1)},
		"a second entry that takes the total over the buffer size": large,
		"a long name that takes the entry over the buffer size":    {{Name: strings.Repeat("n", hashBufferSize), Value: "v"}},
	}
	for scenario, lbs := range boundaries {
		t.Run(scenario+" hashes like StableHash on every call and allocates nothing once warm", func(t *testing.T) {
			want := labels.StableHash(labels.New(lbs...))
			h := newHasher()
			for range hashesOnStack + 3 {
				require.Equal(t, want, h.HashSorted(lbs))
			}

			require.Zero(t, testing.AllocsPerRun(100, func() { h.HashSorted(lbs) }))
		})
	}
}

func TestNewBaseLabelsBuilder(t *testing.T) {
	t.Run("starts with a hasher that has not hashed", func(t *testing.T) {
		require.Zero(t, NewBaseLabelsBuilder().hasher)
	})
}
