package chunkenc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

// A deterministic pool detects ownership violations even when sync.Pool would
// happen not to recycle a returned buffer. Returned memory is immediately
// poisoned, and Get never hands out an outstanding lease.
type ownershipPool struct {
	mu                      sync.Mutex
	live                    map[*byte][]byte
	free                    [][]byte
	gets, puts, allocations int
}

func newOwnershipPool() *ownershipPool { return &ownershipPool{live: map[*byte][]byte{}} }
func bufferAddress(b []byte) *byte {
	if cap(b) == 0 {
		return nil
	}
	return &b[:cap(b)][0]
}
func (p *ownershipPool) Get(n int) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n <= 0 {
		panic("zero sized pool request")
	}
	var b []byte
	for i, v := range p.free {
		if cap(v) >= n {
			b = v
			p.free = append(p.free[:i], p.free[i+1:]...)
			break
		}
	}
	if b == nil {
		capacity := 512
		for capacity < n {
			capacity *= 2
		}
		b = make([]byte, 0, capacity)
		p.allocations++
	}
	key := bufferAddress(b)
	if _, ok := p.live[key]; ok {
		panic("borrowed a live buffer")
	}
	p.live[key] = b
	p.gets++
	return b
}
func (p *ownershipPool) Put(b []byte) {
	if b == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := bufferAddress(b)
	if _, ok := p.live[key]; !ok {
		panic("return without ownership (double return or alias)")
	}
	delete(p.live, key)
	for i := range b[:cap(b)] {
		b[:cap(b)][i] = 0xdd
	}
	p.free = append(p.free, b[:0])
	p.puts++
}
func (p *ownershipPool) state() (live, gets, puts, allocations int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.live), p.gets, p.puts, p.allocations
}

func poolingChunk(t *testing.T, c compression.Codec, n int, bodyCounts []int) (*PagedChunk, []logproto.Entry, *ownershipPool) {
	t.Helper()
	entries := pagedSyntheticEntries("short", n, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), 0)
	chunk, err := BuildPagedChunk(entries, bodyCounts, c)
	if err != nil {
		t.Fatal(err)
	}
	p := newOwnershipPool()
	chunk.buffers = p
	return chunk, entries, p
}
func poolingRaw(c *PagedChunk, page int, plan ProjectionPlan) *pcRawIterator {
	return pcNewRaw(context.Background(), pcBlock{c: c, page: page}, plan)
}
func assertNoLeases(t *testing.T, p *ownershipPool) {
	t.Helper()
	live, gets, puts, _ := p.state()
	if live != 0 || gets != puts {
		t.Fatalf("buffer ownership imbalance: live=%d gets=%d puts=%d", live, gets, puts)
	}
}
func assertRawReleased(t *testing.T, r *pcRawIterator) {
	t.Helper()
	if !r.closed || r.corePage != nil || r.identityPage != nil || r.metadataPage != nil || r.body != nil || r.zeros != nil || r.line != nil || r.identities != nil || r.core.b != nil || r.metadata.b != nil {
		t.Fatal("iterator retains a released buffer or decoder alias")
	}
}

func TestPooledEarlyAndDoubleClose(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			c, _, p := poolingChunk(t, codec, 16, []int{16})
			plan := ProjectionPlan{NeedBody: true, NeedMetadata: true}
			unopened := poolingRaw(c, 0, plan)
			if err := unopened.Close(); err != nil {
				t.Fatal(err)
			}
			_ = unopened.Close()
			if unopened.Next() {
				t.Fatal("closed iterator advanced")
			}
			assertNoLeases(t, p)
			r := poolingRaw(c, 0, plan)
			if !r.Next() {
				t.Fatal(r.err)
			}
			if live, _, _, _ := p.state(); live != 4 {
				t.Fatalf("expected core/identity/metadata/body leases, got %d", live)
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			assertRawReleased(t, r)
			assertNoLeases(t, p)
			_, _, puts, _ := p.state()
			_ = r.Close()
			if r.Next() {
				t.Fatal("closed iterator advanced")
			}
			_, _, after, _ := p.state()
			if puts != after {
				t.Fatal("second close returned buffers again")
			}
		})
	}
}

func TestPooledEOFAndBodyBufferReuse(t *testing.T) {
	c, entries, p := poolingChunk(t, compression.Snappy, 256, []int{64, 64, 64, 64})
	var bodyAddress *byte
	count := 0
	for page := range c.pages {
		r := poolingRaw(c, page, ProjectionPlan{NeedBody: true, NeedMetadata: true})
		for r.Next() {
			if r.ts != entries[count].Timestamp.UnixNano() || string(r.line) != entries[count].Line {
				t.Fatalf("row %d differs", count)
			}
			if count == 0 {
				bodyAddress = bufferAddress(r.body)
			} else if bodyAddress != bufferAddress(r.body) {
				t.Fatal("equal-sized body frames did not reuse pooled buffer")
			}
			count++
		}
		require.NoError(t, r.err)
		assertRawReleased(t, r)
		assertNoLeases(t, p)
	}
	require.Equal(t, len(entries), count)
	stats := c.DecodeStats()
	var expected int64
	for _, s := range c.sections {
		if s.Kind == pcBody {
			expected += int64(s.RawLength)
		}
	}
	if stats.BodyBytes != expected {
		t.Fatalf("body decode bytes=%d expected=%d", stats.BodyBytes, expected)
	}
}

func TestPooledDictionaryCopiesBeforeReturningTemporary(t *testing.T) {
	c, entries, p := poolingChunk(t, compression.Snappy, 16, []int{16})
	dict, err := c.dictionary()
	if err != nil {
		t.Fatal(err)
	}
	assertNoLeases(t, p)
	// Put poisoned the temporary dictionary bytes before dictionary() returned.
	got := map[string]bool{}
	for _, s := range dict {
		got[s] = true
	}
	for _, m := range entries[0].StructuredMetadata {
		if !got[m.Name] || !got[m.Value] {
			t.Fatalf("dictionary string aliases returned buffer: %+v", m)
		}
	}
	r := poolingRaw(c, 0, ProjectionPlan{NeedBody: true, NeedMetadata: true})
	if !r.Next() {
		t.Fatal(r.err)
	}
	for _, m := range entries[0].StructuredMetadata {
		if r.labels.Get(m.Name) != m.Value {
			t.Fatalf("metadata mismatch for %s", m.Name)
		}
	}
	_ = r.Close()
	assertNoLeases(t, p)
}

func TestPooledPartialInitializationAndReadErrors(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		for _, failure := range []string{"identity_crc", "core_truncated", "dictionary_truncated", "body_truncated", "unit_error"} {
			t.Run(codec.String()+"/"+failure, func(t *testing.T) {
				c, _, p := poolingChunk(t, codec, 32, []int{16, 16})
				first := c.units[0]
				switch failure {
				case "identity_crc":
					s := c.sections[first.Refs[pcIdentity].ID]
					c.data[s.Offset] ^= 0xff
				case "core_truncated":
					c.sections[first.Refs[pcCore].ID].RawLength++
				case "dictionary_truncated":
					c.sections[c.dictionaryID].RawLength++
				case "body_truncated":
					c.sections[first.Body].RawLength++
				case "unit_error":
					c.units[0].BodyLen++
				}
				r := poolingRaw(c, 0, ProjectionPlan{NeedBody: true, NeedMetadata: true})
				for r.Next() {
				}
				if r.err == nil {
					t.Fatal("expected decoding error")
				}
				assertRawReleased(t, r)
				assertNoLeases(t, p)
				_ = r.Close()
				assertNoLeases(t, p)
			})
		}
	}
}

func TestPooledCancellationCleanup(t *testing.T) {
	for _, early := range []bool{true, false} {
		t.Run(fmt.Sprint(early), func(t *testing.T) {
			c, _, p := poolingChunk(t, compression.Snappy, 32, []int{16, 16})
			ctx, cancel := context.WithCancel(context.Background())
			r := pcNewRaw(ctx, pcBlock{c: c, page: 0}, ProjectionPlan{NeedBody: true, NeedMetadata: true})
			if !early && !r.Next() {
				t.Fatal(r.err)
			}
			cancel()
			for r.Next() {
			}
			if !errors.Is(r.err, context.Canceled) {
				t.Fatalf("expected cancellation, got %v", r.err)
			}
			assertRawReleased(t, r)
			assertNoLeases(t, p)
		})
	}
}

func TestPooledZeroLengthEmulationClearsRecycledMemory(t *testing.T) {
	c, entries, p := poolingChunk(t, compression.Snappy, 256, []int{256})
	r := poolingRaw(c, 0, ProjectionPlan{NeedLength: true, NeedMetadata: true})
	count := 0
	for r.Next() {
		if len(r.line) != len(entries[count].Line) {
			t.Fatal("length differs")
		}
		for _, b := range r.line {
			if b != 0 {
				t.Fatal("length-only buffer contains previous owner data")
			}
		}
		count++
	}
	if r.err != nil || count != len(entries) {
		t.Fatalf("rows=%d error=%v", count, r.err)
	}
	if c.DecodeStats().BodyBytes != 0 {
		t.Fatal("length-only path decoded body")
	}
	_ = r.Close()
	assertNoLeases(t, p)
}

func TestPooledOverlappingIteratorsHaveIndependentOwnership(t *testing.T) {
	c, entries, p := poolingChunk(t, compression.Snappy, 64, []int{64})
	plan := ProjectionPlan{NeedBody: true, NeedMetadata: true}
	a, b := poolingRaw(c, 0, plan), poolingRaw(c, 0, plan)
	if !a.Next() || !b.Next() {
		t.Fatalf("open: %v %v", a.err, b.err)
	}
	if bufferAddress(a.body) == bufferAddress(b.body) || bufferAddress(a.corePage) == bufferAddress(b.corePage) {
		t.Fatal("overlapping iterators share pooled buffer")
	}
	heldB := b.line
	_ = a.Close()
	// Reborrow and overwrite the closed iterator's buffers while B still owns its row.
	again := poolingRaw(c, 0, plan)
	if !again.Next() {
		t.Fatal(again.err)
	}
	_ = again.Close()
	if string(heldB) != entries[0].Line {
		t.Fatal("closing another iterator invalidated B's current row")
	}
	count := 1
	for b.Next() {
		if string(b.line) != entries[count].Line {
			t.Fatalf("B row %d changed", count)
		}
		count++
	}
	if b.err != nil {
		t.Fatal(b.err)
	}
	if count != len(entries) {
		t.Fatal("B rows differ")
	}
	assertNoLeases(t, p)
}

func TestPooledBodyAlignedPageDecodesBodyOnce(t *testing.T) {
	c, entries, p := poolingChunk(t, compression.Snappy, 2048, []int{2048})
	plan := ProjectionPlan{NeedBody: true, NeedMetadata: true}
	for page := range c.pages {
		r := poolingRaw(c, page, plan)
		count := c.units[c.pages[page].First].Start
		for r.Next() {
			if string(r.line) != entries[count].Line {
				t.Fatalf("page %d row %d differs", page, count)
			}
			count++
		}
		if r.err != nil {
			t.Fatal(r.err)
		}
		assertNoLeases(t, p)
	}
	bodyRaw := c.sections[c.units[0].Body].RawLength
	if got := c.DecodeStats().BodyBytes; got != int64(bodyRaw) {
		t.Fatalf("expected one body decode: got=%d want=%d", got, bodyRaw)
	}
}

func TestPooledConcurrentChunkReaders(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			c, entries, p := poolingChunk(t, codec, 1280, []int{320, 320, 320, 320})
			const readers = 6
			errCh := make(chan error, readers)
			var wg sync.WaitGroup
			for k := 0; k < readers; k++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					index := 0
					for page := range c.pages {
						r := poolingRaw(c, page, ProjectionPlan{NeedBody: true, NeedMetadata: true})
						for r.Next() {
							e := entries[index]
							if r.ts != e.Timestamp.UnixNano() || string(r.line) != e.Line {
								_ = r.Close()
								errCh <- fmt.Errorf("row %d differs", index)
								return
							}
							for _, m := range e.StructuredMetadata {
								if r.labels.Get(m.Name) != m.Value {
									_ = r.Close()
									errCh <- fmt.Errorf("metadata %s differs at row %d", m.Name, index)
									return
								}
							}
							index++
						}
						if r.err != nil {
							errCh <- r.err
							return
						}
					}
					if index != len(entries) {
						errCh <- fmt.Errorf("read %d rows", index)
					}
				}()
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Error(err)
			}
			assertNoLeases(t, p)
		})
	}
}

func TestPooledEntryResultSurvivesCloseAndReuse(t *testing.T) {
	c, entries, p := poolingChunk(t, compression.Snappy, 16, []int{16})
	pipeline := log.NewNoopPipeline().ForStream(labels.FromStrings("job", "bench"))
	it := pcBlock{c: c, page: 0}.Iterator(context.Background(), pipeline)
	if !it.Next() {
		t.Fatal(it.Err())
	}
	entry := it.At()
	_ = it.Close()
	assertNoLeases(t, p)
	r := poolingRaw(c, 0, ProjectionPlan{NeedBody: true, NeedMetadata: true})
	for r.Next() {
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	if entry.Line != entries[0].Line {
		t.Fatal("entry line aliases returned buffer")
	}
	for _, m := range entry.StructuredMetadata {
		found := false
		for _, want := range entries[0].StructuredMetadata {
			if m.Name == want.Name && m.Value == want.Value {
				found = true
			}
		}
		if !found {
			t.Fatal("entry metadata changed after buffer reuse")
		}
	}
	assertNoLeases(t, p)
}
