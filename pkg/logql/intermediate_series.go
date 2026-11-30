package logql

import (
	"context"
	"errors"

	"go.uber.org/atomic"
)

// errIntermediateSeriesLimit is returned by Reserve when a reservation would take the counter
// over its limit.
var errIntermediateSeriesLimit = errors.New("intermediate series limit exceeded")

// intermediateSeriesCounter counts the series the range iterators of one query hold while
// they evaluate. Every iterator in the query's evaluator tree shares the same counter, so both
// legs of a binary operation add up. A nil counter counts nothing and never fails.
type intermediateSeriesCounter struct {
	// limit is zero when the counter is only measuring.
	limit   int64
	current atomic.Int64
	peak    atomic.Int64
}

// newIntermediateSeriesCounter returns a counter that fails a reservation taking it over limit.
// A limit of zero means no limit.
func newIntermediateSeriesCounter(limit int) *intermediateSeriesCounter {
	return &intermediateSeriesCounter{limit: int64(limit)}
}

// Reserve adds n to the current count and returns nil when the new count would fit
// within the limit, or leaves the count unchanged and returns errIntermediateSeriesLimit.
// A limit of zero or a nil counter never fails.
// Updates peak if necessary.
// Safe to call concurrently from multiple goroutines.
func (c *intermediateSeriesCounter) Reserve(n int) error {
	if c == nil {
		return nil
	}
	var cur int64
	for {
		prev := c.current.Load()
		cur = prev + int64(n)
		if c.limit > 0 && cur > c.limit {
			return errIntermediateSeriesLimit
		}
		if c.current.CompareAndSwap(prev, cur) {
			break
		}
	}
	for {
		peak := c.peak.Load()
		if cur <= peak || c.peak.CompareAndSwap(peak, cur) {
			return nil
		}
	}
}

// Release removes n series from the count, because the iterator that held them discarded them.
func (c *intermediateSeriesCounter) Release(n int) {
	if c == nil {
		return
	}
	c.current.Add(-int64(n))
}

// Current returns the number of series held now.
func (c *intermediateSeriesCounter) Current() int64 {
	if c == nil {
		return 0
	}
	return c.current.Load()
}

// Peak returns the largest count Current has had.
func (c *intermediateSeriesCounter) Peak() int64 {
	if c == nil {
		return 0
	}
	return c.peak.Load()
}

type intermediateSeriesCounterKey struct{}

// withIntermediateSeriesCounter returns a context that carries c, so every iterator built for
// the query finds the same counter.
func withIntermediateSeriesCounter(ctx context.Context, c *intermediateSeriesCounter) context.Context {
	return context.WithValue(ctx, intermediateSeriesCounterKey{}, c)
}

// intermediateSeriesCounterFromContext returns the counter of the query ctx belongs to, or nil
// when it has none.
func intermediateSeriesCounterFromContext(ctx context.Context) *intermediateSeriesCounter {
	c, _ := ctx.Value(intermediateSeriesCounterKey{}).(*intermediateSeriesCounter)
	return c
}
