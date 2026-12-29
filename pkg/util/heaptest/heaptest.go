// Package heaptest measures the peak heap of code under test.
//
// The Go heap profile only shows the heap at the last GC, so it misses a peak
// between two GCs. A [Sampler] polls the runtime metrics to find it.
package heaptest

import (
	"runtime"
	"runtime/metrics"
	"time"
)

const (
	metricObjects = "/memory/classes/heap/objects:bytes"
	metricUnused  = "/memory/classes/heap/unused:bytes"
	metricLive    = "/gc/heap/live:bytes"
)

// Options configures a [Sampler].
type Options struct {
	// Interval is the time between two samples. Zero means one millisecond.
	Interval time.Duration

	// ForceGC runs a GC before each periodic sample, which keeps [Sizes.Live]
	// current. It slows down the code under test.
	ForceGC bool
}

// Sizes holds heap sizes in bytes.
type Sizes struct {
	// Objects is the size of all heap objects, live or not yet freed.
	Objects uint64

	// Live is the heap size that the last GC marked live. It only changes when a
	// GC ends, so no growth can also mean that no GC ran. See [Options.ForceGC].
	Live uint64

	// InUse is the size of the spans that hold heap objects. It equals
	// [runtime.MemStats.HeapInuse].
	InUse uint64
}

// Result holds what a [Sampler] measured.
type Result struct {
	// Base is the heap when the sampler started.
	Base Sizes

	// Peak holds the largest value of each size. The values can come from
	// different samples.
	Peak Sizes
}

// Growth returns how far each peak rose above the base. A size that never rose
// above the base has zero growth.
func (r Result) Growth() Sizes {
	return Sizes{
		Objects: r.Peak.Objects - min(r.Peak.Objects, r.Base.Objects),
		Live:    r.Peak.Live - min(r.Peak.Live, r.Base.Live),
		InUse:   r.Peak.InUse - min(r.Peak.InUse, r.Base.InUse),
	}
}

// Sampler records the peak heap between [Start] and [Sampler.Stop].
type Sampler struct {
	base Sizes
	stop chan struct{}
	peak chan Sizes
}

// Start runs a GC, records the heap, and samples it until [Sampler.Stop].
func Start(opts Options) *Sampler {
	interval := opts.Interval
	if interval == 0 {
		interval = time.Millisecond
	}

	runtime.GC()
	read := newReader()
	s := &Sampler{
		base: read(),
		stop: make(chan struct{}),
		peak: make(chan Sizes),
	}

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		var peak Sizes
		for {
			select {
			case <-s.stop:
				s.peak <- maxSizes(peak, read())
				return
			case <-ticker.C:
				if opts.ForceGC {
					runtime.GC()
				}
				peak = maxSizes(peak, read())
			}
		}
	}()
	return s
}

// Stop takes a last sample, without a GC, and returns the result. Call it once.
func (s *Sampler) Stop() Result {
	close(s.stop)
	return Result{Base: s.base, Peak: <-s.peak}
}

// newReader returns a function that reads the current heap sizes. The function
// reuses its buffer, so it is not safe for concurrent use.
func newReader() func() Sizes {
	samples := []metrics.Sample{{Name: metricObjects}, {Name: metricUnused}, {Name: metricLive}}
	return func() Sizes {
		metrics.Read(samples)
		objects := samples[0].Value.Uint64()
		return Sizes{
			Objects: objects,
			InUse:   objects + samples[1].Value.Uint64(),
			Live:    samples[2].Value.Uint64(),
		}
	}
}

func maxSizes(a, b Sizes) Sizes {
	return Sizes{
		Objects: max(a.Objects, b.Objects),
		Live:    max(a.Live, b.Live),
		InUse:   max(a.InUse, b.InUse),
	}
}
