package chunkenc

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/util"
)

var v4IdentitySink uint64

func v4IdentityCPU(b *testing.B) int64 {
	b.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		b.Fatal(err)
	}
	return int64(usage.Utime.Sec+usage.Stime.Sec)*1e9 + int64(usage.Utime.Usec+usage.Stime.Usec)*1e3
}

func v4IdentityVersions() []struct {
	name    string
	version uint8
} {
	v := []struct {
		name    string
		version uint8
	}{{"legacy", util.SampleHashLegacy}, {"new", util.SampleHashV2}}
	if os.Getenv("V4_IDENTITY_REVERSE") == "1" {
		v[0], v[1] = v[1], v[0]
	}
	return v
}

func BenchmarkV4IdentityHash(b *testing.B) {
	for _, labelBytes := range []int{64, 256, 1024} {
		lbl := strings.Repeat("l", labelBytes)
		for _, bodyBytes := range []int{64, 512, 4096} {
			lines := make([][]byte, 256)
			for j := range lines {
				lines[j] = []byte(fmt.Sprintf("%08d", j) + strings.Repeat("x", bodyBytes-8))
			}
			for _, v := range v4IdentityVersions() {
				b.Run(fmt.Sprintf("labels=%d/body=%d/identity=%s", labelBytes, bodyBytes, v.name), func(b *testing.B) {
					h := util.NewSampleHasher(util.WithSampleHashVersion(context.Background(), v.version))
					b.ReportAllocs()
					b.SetBytes(int64(bodyBytes))
					b.ResetTimer()
					cpuStart := v4IdentityCPU(b)
					var sum uint64
					for j := 0; j < b.N; j++ {
						sum += h.Hash(lbl, lines[j&255])
					}
					v4IdentitySink = sum
					b.StopTimer()
					b.ReportMetric(float64(v4IdentityCPU(b)-cpuStart)/float64(b.N), "cpu-ns/op")
				})
			}
		}
	}
}

type v4IdentityFixture struct{ body, metadata int }

var v4IdentityFixtures = []v4IdentityFixture{{64, 0}, {64, 4}, {512, 4}, {4096, 4}}
var v4IdentityLabels = labels.FromStrings("cluster", "dev-us-central-0", "namespace", "loki-dev-010", "job", "loki-dev-010/querier", "pod", "querier-7688d9f8c6-abcde", "container", "querier", "service_name", "loki")

func v4IdentityChunk(tb testing.TB, f v4IdentityFixture) (*MemChunk, time.Time, time.Time, int, int) {
	tb.Helper()
	n := min(16384, (8<<20)/f.body)
	base := time.Unix(1700000000, 0)
	c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 0)
	rng := rand.New(rand.NewSource(42))
	words := strings.Fields("request response gateway scheduler query storage buffer processing connection elapsed duration stream chunk tenant index namespace worker latency completed retry payload tracing cache offset partition server client bytes records selected status region")
	for j := 0; j < n; j++ {
		level := "info "
		if j%4 == 0 {
			level = "error"
		}
		var body strings.Builder
		fmt.Fprintf(&body, "level=%s request=%08d ", level, j)
		for body.Len() < f.body {
			body.WriteString(words[rng.Intn(len(words))])
			body.WriteByte(' ')
		}
		e := logproto.Entry{Timestamp: base.Add(time.Duration(j) * time.Millisecond), Line: body.String()[:f.body]}
		if f.metadata != 0 {
			status := "200"
			if j%3 == 0 {
				status = "500"
			}
			e.StructuredMetadata = []logproto.LabelAdapter{{Name: "status", Value: status}, {Name: "region", Value: "us-central1"}, {Name: "route", Value: fmt.Sprintf("/api/%d", j%16)}, {Name: "trace_id", Value: fmt.Sprintf("%032x", j)}}
		}
		_, err := c.Append(&e)
		require.NoError(tb, err)
	}
	require.NoError(tb, c.Close())
	encoded, err := c.Bytes()
	require.NoError(tb, err)
	decoded, err := NewByteChunk(encoded, 256<<10, 0)
	require.NoError(tb, err)
	return decoded, base, base.Add(time.Duration(n) * time.Millisecond), n, len(encoded)
}

func v4IdentityQueries(sm bool) []struct{ name, expr string } {
	q := []struct{ name, expr string }{{"count", `count_over_time({job="loki-dev-010/querier"}[1h])`}, {"body", `count_over_time({job="loki-dev-010/querier"} |= "level=error" [1h])`}}
	if sm {
		q = append(q, struct{ name, expr string }{"sm", `count_over_time({job="loki-dev-010/querier"} | status="500" [1h])`}, struct{ name, expr string }{"body_sm", `count_over_time({job="loki-dev-010/querier"} |= "level=error" | status="500" [1h])`})
	}
	return q
}

// BenchmarkV4IdentityScan isolates the identity change on the same encoded v4
// object. It includes pooled Snappy decompression, filtering and sample hashing;
// it excludes object fetching, chunk-header loading, planning and RPCs.
func BenchmarkV4IdentityScan(b *testing.B) {
	for _, f := range v4IdentityFixtures {
		c, from, through, rows, _ := v4IdentityChunk(b, f)
		for _, q := range v4IdentityQueries(f.metadata != 0) {
			for _, v := range v4IdentityVersions() {
				b.Run(fmt.Sprintf("body=%d/sm=%d/query=%s/identity=%s", f.body, f.metadata, q.name, v.name), func(b *testing.B) {
					ex, err := getStreamExtractor(q.expr, v4IdentityLabels)
					require.NoError(b, err)
					ctx := util.WithSampleHashVersion(context.Background(), v.version)
					// Populate the extractor's label-result cache and decompression
					// pools before timing; otherwise adaptive b.N changes the
					// amortized first-scan allocation cost between identities.
					warm := c.SampleIterator(ctx, from, through, ex)
					for warm.Next() {
						v4IdentitySink += warm.At().Hash
					}
					require.NoError(b, warm.Err())
					require.NoError(b, warm.Close())
					b.ReportAllocs()
					b.SetBytes(int64(rows * f.body))
					b.ResetTimer()
					cpuStart := v4IdentityCPU(b)
					var sum uint64
					for j := 0; j < b.N; j++ {
						it := c.SampleIterator(ctx, from, through, ex)
						for it.Next() {
							sum += it.At().Hash
						}
						if err := it.Err(); err != nil {
							b.Fatal(err)
						}
						if err := it.Close(); err != nil {
							b.Fatal(err)
						}
					}
					v4IdentitySink = sum
					b.StopTimer()
					b.ReportMetric(float64(v4IdentityCPU(b)-cpuStart)/float64(b.N), "cpu-ns/op")
				})
			}
		}
	}
}

func TestV4IdentityBenchmarkSamples(t *testing.T) {
	type sample struct {
		timestamp int64
		value     float64
		labels    string
	}
	for _, f := range v4IdentityFixtures {
		c, from, through, rows, encoded := v4IdentityChunk(t, f)
		t.Logf("body=%d sm=%d rows=%d encoded=%d", f.body, f.metadata, rows, encoded)
		for _, q := range v4IdentityQueries(f.metadata != 0) {
			var baseline []sample
			for _, version := range []uint8{util.SampleHashLegacy, util.SampleHashV2} {
				ex, err := getStreamExtractor(q.expr, v4IdentityLabels)
				require.NoError(t, err)
				it := c.SampleIterator(util.WithSampleHashVersion(context.Background(), version), from, through, ex)
				var got []sample
				for it.Next() {
					s := it.At()
					got = append(got, sample{s.Timestamp, s.Value, it.Labels()})
				}
				require.NoError(t, it.Err())
				require.NoError(t, it.Close())
				want := rows
				switch q.name {
				case "body":
					want = (rows + 3) / 4
				case "sm":
					want = (rows + 2) / 3
				case "body_sm":
					want = (rows + 11) / 12
				}
				require.Len(t, got, want)
				if baseline == nil {
					baseline = got
				} else {
					require.Equal(t, baseline, got)
				}
			}
		}
	}
}
