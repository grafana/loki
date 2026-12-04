package compression

import (
	"bytes"
	"io"
	"math/rand"
	"os"
	"runtime"
	"runtime/pprof"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPool(t *testing.T) {
	for _, enc := range supportedCodecs {
		t.Run(enc.String(), func(t *testing.T) {
			var wg sync.WaitGroup

			for i := 0; i < 200; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var (
						buf   = bytes.NewBuffer(nil)
						res   = make([]byte, 1024)
						wpool = GetWriterPool(enc)
						rpool = GetReaderPool(enc)
					)

					w := wpool.GetWriter(buf)
					defer wpool.PutWriter(w)
					_, err := w.Write([]byte("test"))
					require.NoError(t, err)
					require.NoError(t, w.Close())

					require.True(t, buf.Len() != 0, enc)
					r, err := rpool.GetReader(bytes.NewBuffer(buf.Bytes()))
					require.NoError(t, err)
					defer rpool.PutReader(r)
					n, err := r.Read(res)
					if err != nil {
						require.Error(t, err, io.EOF)
					}
					require.Equal(t, 4, n, enc.String())
					require.Equal(t, []byte("test"), res[:n], enc)
				}()
			}

			wg.Wait()

			if !assert.Eventually(t, func() bool {
				runtime.GC()
				return runtime.NumGoroutine() <= 50
			}, 5*time.Second, 10*time.Millisecond) {
				_ = pprof.Lookup("goroutine").WriteTo(os.Stdout, 1)
			}

		})
	}
}

// TestZstdReaderMemory checks that a pooled zstd reader decoding a block
// held in a *bytes.Buffer does not allocate a history buffer the size of the
// frame window (8 MiB for frames written by ZstdPool).
func TestZstdReaderMemory(t *testing.T) {
	// Incompressible data, so the compressed block is larger than the
	// decoder's default in-memory decode threshold (128 KiB).
	data := make([]byte, 1<<20)
	_, _ = rand.New(rand.NewSource(1)).Read(data)

	var pool ZstdPool
	compressed := bytes.NewBuffer(nil)
	w := pool.GetWriter(compressed)
	for b := data; len(b) > 0; b = b[min(len(b), 1024):] {
		_, err := w.Write(b[:min(len(b), 1024)])
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.Greater(t, compressed.Len(), 128<<10)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r, err := (&ZstdPool{}).GetReader(bytes.NewBuffer(compressed.Bytes()))
	require.NoError(t, err)
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	runtime.ReadMemStats(&after)
	require.Equal(t, data, out)

	// io.ReadAll's buffer and the decoder's output buffer each grow to about
	// the size of the data; the streaming history buffer alone was 8.6 MiB.
	allocated := after.TotalAlloc - before.TotalAlloc
	require.Less(t, allocated, uint64(6<<20), "allocated %d bytes to decode %d bytes", allocated, len(data))
}
