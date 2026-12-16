package rangeio

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOptimizeRanges(t *testing.T) {
	t.Run("puts each buffer in the pool once when the release function runs twice", func(t *testing.T) {
		pool := &BufferPool{maxIdleBytes: DefaultBufferPoolSize}
		cfg := DefaultConfig()
		cfg.BufferPool = pool
		ranges, release := optimizeRanges(&cfg, []Range{{Offset: 0, Data: make([]byte, 1<<20)}})
		require.Len(t, ranges, 1)

		release()
		release()

		require.Equal(t, int64(1<<20), pool.idleBytes)
		require.Len(t, pool.free, 1)
	})

	t.Run("keeps a buffer of the minimum capacity when the limit is the minimum buffer size", func(t *testing.T) {
		pool := &BufferPool{maxIdleBytes: MinBufferSize}
		cfg := DefaultConfig()
		cfg.BufferPool = pool
		ranges, release := optimizeRanges(&cfg, []Range{{Offset: 0, Data: make([]byte, 10)}})

		release()

		require.Len(t, ranges, 1)
		require.Equal(t, MinBufferSize, cap(ranges[0].Data))
		require.Equal(t, int64(MinBufferSize), pool.idleBytes)
		require.Len(t, pool.free, 1)
	})

	t.Run("allocates the exact size when the config has no pool", func(t *testing.T) {
		cfg := DefaultConfig()
		ranges, release := optimizeRanges(&cfg, []Range{{Offset: 0, Data: make([]byte, 10)}})

		release()

		require.Len(t, ranges, 1)
		require.Equal(t, 10, cap(ranges[0].Data))
	})

	t.Run("allocates the exact size when the config is nil", func(t *testing.T) {
		ranges, release := optimizeRanges(nil, []Range{{Offset: 0, Data: make([]byte, 10)}})

		release()

		require.Len(t, ranges, 1)
		require.Equal(t, 10, cap(ranges[0].Data))
	})
}
