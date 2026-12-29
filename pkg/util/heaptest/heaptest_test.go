package heaptest

import (
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	bufSize = 64 << 20

	// minGrowth leaves room for objects from before the measurement that the
	// runtime frees during it.
	minGrowth = uint64(bufSize - 1<<20)
)

// sink keeps the compiler from removing or stack-allocating test buffers.
var sink []byte

func TestStopTakesALastSample(t *testing.T) {
	s := Start(Options{Interval: time.Hour})
	buf := make([]byte, bufSize)
	got := s.Stop()
	runtime.KeepAlive(buf)

	require.GreaterOrEqual(t, got.Growth().Objects, minGrowth)
	require.GreaterOrEqual(t, got.Growth().InUse, minGrowth)
}

func TestIntervalDecidesWhetherFreedMemoryIsSeen(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		seen     bool
	}{
		{name: "default interval", seen: true},
		{name: "interval longer than the code under test", interval: time.Hour, seen: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Start(Options{Interval: tc.interval})
			sink = make([]byte, bufSize)
			time.Sleep(100 * time.Millisecond)
			sink = nil
			runtime.GC()
			got := s.Stop()

			if tc.seen {
				require.GreaterOrEqual(t, got.Growth().Objects, minGrowth)
			} else {
				require.Less(t, got.Growth().Objects, minGrowth)
			}
		})
	}
}

func TestLiveGrowsOnlyAfterAGC(t *testing.T) {
	// Without automatic GCs, only the sampler can run one.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	for _, tc := range []struct {
		name    string
		forceGC bool
	}{
		{name: "no GC", forceGC: false},
		{name: "forced GC", forceGC: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Start(Options{ForceGC: tc.forceGC})
			buf := make([]byte, bufSize)
			time.Sleep(100 * time.Millisecond)
			got := s.Stop()
			runtime.KeepAlive(buf)

			if tc.forceGC {
				require.GreaterOrEqual(t, got.Growth().Live, minGrowth)
			} else {
				require.Zero(t, got.Growth().Live)
			}
		})
	}
}

func TestInUseMatchesHeapInuse(t *testing.T) {
	// Keep one object in 16, so that the spans in use are mostly empty.
	var kept [][]byte
	for i := range 1 << 18 {
		sink = make([]byte, 512)
		if i%16 == 0 {
			kept = append(kept, sink)
		}
	}

	got := Start(Options{Interval: time.Hour}).Stop().Base
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	runtime.KeepAlive(kept)

	require.Greater(t, got.InUse, 2*got.Objects)
	require.InDelta(t, stats.HeapInuse, got.InUse, 4<<20)
}

func TestGrowthIsZeroWhenHeapShrinks(t *testing.T) {
	r := Result{
		Base: Sizes{Objects: 2, Live: 2, InUse: 2},
		Peak: Sizes{Objects: 1, Live: 1, InUse: 1},
	}
	require.Equal(t, Sizes{}, r.Growth())
}
