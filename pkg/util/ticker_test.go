package util //nolint:revive

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func TestJitter(t *testing.T) {
	j := NewJitter(time.Second, 100*time.Millisecond)
	for i := 0; i < 1000; i++ {
		d := j.Duration()
		require.Greater(t, d, 900*time.Millisecond)
		require.Less(t, d, 1100*time.Millisecond)
	}
}

func TestTickerWithJitter(t *testing.T) {
	ticker := NewTickerWithJitter(100*time.Millisecond, 10*time.Millisecond)
	defer ticker.Stop()
	ts := <-ticker.C
	require.NotNil(t, ts)
}

func TestTickerWithJitter_StopReleasesGoroutineWhenTickIsNotConsumed(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	ticker := NewTickerWithJitter(time.Millisecond, 100*time.Microsecond)
	// Let the ticker fire and block on delivering the tick that nobody reads.
	time.Sleep(50 * time.Millisecond)
	ticker.Stop()
}
