package index

import (
	"fmt"
	"runtime"
	"runtime/metrics"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

// BenchmarkPostingsBatch reproduces many concurrent queries against the same
// index file, each asking for a subset of the postings.
//   - The "pod" postings lists contain a single element, so those cases are
//     dominated by per-list overhead.
//   - The "a" lists are large.
//   - Some cases are bounded to a single shard, which exercises the case where
//     we don't fully read each postings list.
//
// Run with -cpu to vary contention.
func BenchmarkPostingsBatch(b *testing.B) {
	const (
		numSeries = 100_000
		labelName = "pod"
	)
	path := writeBenchmarkFixture(b, numSeries, 1)
	r, err := NewStreamFileReader(path, DefaultStreamOptions())
	require.NoError(b, err)
	b.Cleanup(func() { _ = r.Close() })

	allValues, err := r.LabelValues(labelName)
	require.NoError(b, err)
	require.Len(b, allValues, numSeries)

	// spread picks n values evenly across the label, so their postings
	// lists are far apart in the file.
	spread := func(n int) []string {
		out := make([]string, 0, n)
		for i := range n {
			out = append(out, allValues[i*(len(allValues)/n)])
		}
		return out
	}
	// consecutive picks a run of n adjacent values, as a prefix regex
	// would, so their postings lists are adjacent in the file.
	consecutive := func(n int) []string {
		start := len(allValues) / 3
		return allValues[start : start+n]
	}

	for _, tc := range []struct {
		name     string
		label    string
		values   []string
		fpFilter FingerprintFilter
	}{
		{"64-small-postings-lists-spread-through-the-index", labelName, spread(64), nil},
		{"64-small-postings-lists-consecutive-in-the-index", labelName, consecutive(64), nil},
		{"1024-small-postings-lists-consecutive-in-the-index", labelName, consecutive(1024), nil},
		{"1024-small-postings-lists-consecutive-in-the-index-sharded-to-1-16th", labelName, consecutive(1024), NewShard(0, 16)},
		{"2-big-postings-lists", "a", []string{"0", "1"}, nil},
		{"1-value-absent-from-the-index", labelName, []string{"pod-5-absent"}, nil},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					postings, err := r.Postings(tc.label, tc.fpFilter, tc.values...)
					if err != nil {
						b.Error(err)
						return
					}
					for postings.Next() {
						_ = postings.At()
					}
					if err := postings.Err(); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

// BenchmarkPostingsLargeLists reproduces concurrent regex lookups over a label
// whose few values each have a large postings list, such as {cluster=~".+"}.
// Each lookup holds every matched list open at once, and many lookups run
// against the same index file concurrently, so the memory each open list
// holds is multiplied by lists × concurrent lookups.
//
// The primary metric is peak-heap-B: the highest heap object bytes sampled
// while the benchmark runs, above the heap in use before it started.
func BenchmarkPostingsLargeLists(b *testing.B) {
	const (
		numSeries   = 1_000_000
		numClusters = 5    // 200k series, an 800 KB postings list, per value
		numApps     = 1000 // 1000 series per value
	)
	series := make([]seriesFixture, numSeries)
	chunks := []ChunkMeta{{MinTime: 0, MaxTime: 10}}
	for i := range numSeries {
		series[i] = seriesFixture{
			ls: labels.FromStrings(
				"app", fmt.Sprintf("app-%04d", i%numApps),
				"cluster", fmt.Sprintf("cluster-%d", i%numClusters),
				"id", strconv.Itoa(i),
			),
			chunks: chunks,
		}
	}
	path := writeIndexFixture(b, FormatV4, series)
	r, err := NewStreamFileReader(path, DefaultStreamOptions())
	require.NoError(b, err)
	b.Cleanup(func() { _ = r.Close() })

	clusters, err := r.LabelValues("cluster")
	require.NoError(b, err)
	require.Len(b, clusters, numClusters)

	for _, tc := range []struct {
		name string
		// lookup returns the postings for the query and the number of series it should match.
		lookup func() (Postings, error)
		want   int
	}{
		{
			name: `{cluster=~".+"}`,
			lookup: func() (Postings, error) {
				return r.Postings("cluster", nil, clusters...)
			},
			want: numSeries,
		},
		{
			name: `{app="app-0042",cluster=~".+"}`,
			lookup: func() (Postings, error) {
				app, err := r.Postings("app", nil, "app-0042")
				if err != nil {
					return nil, err
				}
				all, err := r.Postings("cluster", nil, clusters...)
				if err != nil {
					app.Close()
					return nil, err
				}
				return Intersect(app, all), nil
			},
			want: numSeries / numApps,
		},
	} {
		for _, run := range []struct {
			name        string
			concurrency int
			firstRead   bool
		}{
			{name: "concurrency=1", concurrency: 1},
			{name: "concurrency=24", concurrency: 24},
			// Each lookup reads its lists as though for the first time on
			// this reader, paying for any checks made only once per list.
			{name: "first-read", concurrency: 1, firstRead: true},
		} {
			b.Run(tc.name+"/"+run.name, func(b *testing.B) {
				runConcurrentLookups(b, run.concurrency, func() error {
					if run.firstRead {
						forgetCheckedPostings(r)
					}
					p, err := tc.lookup()
					if err != nil {
						return err
					}
					defer p.Close()
					n := 0
					for p.Next() {
						n++
					}
					if err := p.Err(); err != nil {
						return err
					}
					if n != tc.want {
						return fmt.Errorf("got %d series, want %d", n, tc.want)
					}
					return nil
				})
			})
		}
	}
}

// runConcurrentLookups runs b.N calls of lookup spread over concurrency
// goroutines, and reports the peak heap in use while they ran.
func runConcurrentLookups(b *testing.B, concurrency int, lookup func() error) {
	b.Helper()
	runtime.GC()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	baseline := sample[0].Value.Uint64()

	var peak atomic.Uint64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		ticker := time.NewTicker(100 * time.Microsecond)
		defer ticker.Stop()
		for {
			metrics.Read(s)
			if v := s[0].Value.Uint64(); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	var (
		next atomic.Int64
		wg   sync.WaitGroup
	)
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(b.N) {
				if err := lookup(); err != nil {
					b.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
	close(stop)
	<-sampled

	if p := peak.Load(); p > baseline {
		b.ReportMetric(float64(p-baseline), "peak-heap-B")
	} else {
		b.ReportMetric(0, "peak-heap-B")
	}
}
