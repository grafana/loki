// SPDX-License-Identifier: AGPL-3.0-only
// Provenance-includes-location: https://github.com/grafana/mimir/blob/main/pkg/storage/indexheader/encoding/factory_test.go
// Provenance-includes-license: AGPL-3.0-only
// Provenance-includes-copyright: The Grafana Mimir Authors.

package streamenc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path"
	"testing"

	promencoding "github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

const testContentSize = 4096

var table = crc32.MakeTable(crc32.Castagnoli)

func BenchmarkDecbufFactory_NewDecbufAtUnchecked(b *testing.B) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))

	diskFactory := createDecbufFactoryWithBytes(b, testContentSize, enc)
	factories := map[string]DecbufFactory{
		"disk": diskFactory,
	}
	b.ResetTimer()

	for factoryName, factory := range factories {
		b.Run(fmt.Sprintf("DecbufFactory=%s", factoryName), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				d := factory.NewDecbufAtUnchecked(context.Background(), 0)

				if err := d.Err(); err != nil {
					require.NoError(b, err)
				}

				if err := d.Close(); err != nil {
					require.NoError(b, err)
				}
			}
		})
	}
}

func TestDecbufFactory_NewDecbufAtChecked_InvalidCRC(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutBytes([]byte{0, 0, 0, 0})

	testDecbufFactory(t, testContentSize, enc, func(t *testing.T, factory DecbufFactory) {
		d := factory.NewDecbufAtChecked(context.Background(), 0, table)
		t.Cleanup(func() {
			require.NoError(t, d.Close())
		})

		require.ErrorIs(t, d.Err(), ErrInvalidChecksum)
	})
}

func TestDecbufFactory_NewDecbufAtChecked_InvalidLength(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))

	testDecbufFactory(t, testContentSize+1000, enc, func(t *testing.T, factory DecbufFactory) {
		d := factory.NewDecbufAtChecked(context.Background(), 0, table)
		t.Cleanup(func() {
			require.NoError(t, d.Close())
		})

		require.ErrorIs(t, d.Err(), ErrInvalidSize)
	})
}

func TestDecbufFactory_NewDecbufAtChecked_HappyPath(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))

	testDecbufFactory(t, testContentSize, enc, func(t *testing.T, factory DecbufFactory) {
		d := factory.NewDecbufAtChecked(context.Background(), 0, table)
		t.Cleanup(func() {
			require.NoError(t, d.Close())
		})

		require.NoError(t, d.Err())
		require.Equal(t, testContentSize+crc32.Size, d.Len())
	})
}

func TestFileDecbufFactory_ConcurrentReadsAtDifferentOffsets(t *testing.T) {
	const (
		contentSize = 64 * 1024
		readSize    = 64
		concurrency = 16
		runs        = 200
	)

	enc := promencoding.Encbuf{}
	for i := 0; i < contentSize; i++ {
		enc.PutByte(byte(i % 251))
	}
	enc.PutHash(crc32.New(table))
	factory := createDecbufFactoryWithBytes(t, contentSize, enc)

	g, ctx := errgroup.WithContext(t.Context())
	for w := 0; w < concurrency; w++ {
		g.Go(func() error {
			for run := 0; run < runs; run++ {
				d := factory.NewDecbufAtUnchecked(ctx, 0)
				off := ((w*runs + run) * 4099) % (contentSize - readSize)
				d.ResetAt(numLenBytes + off)
				for i := 0; i < readSize; i++ {
					b := d.Byte()
					if err := d.Err(); err != nil {
						_ = d.Close()
						return err
					}
					if want := byte((off + i) % 251); b != want {
						_ = d.Close()
						return fmt.Errorf("offset %d: got byte %d, want %d", off+i, b, want)
					}
				}
				if err := d.Close(); err != nil {
					return err
				}
			}
			return nil
		})
	}
	require.NoError(t, g.Wait())
}

func TestFileDecbufFactory_CloseWithDecbufsInFlight(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))
	factory := createDecbufFactoryWithBytes(t, testContentSize, enc)

	d1 := factory.NewDecbufAtChecked(t.Context(), 0, table)
	require.NoError(t, d1.Err())
	d2 := factory.NewRawDecbuf(t.Context())
	require.NoError(t, d2.Err())

	require.NoError(t, factory.Close())

	d3 := factory.NewDecbufAtUnchecked(t.Context(), 0)
	require.ErrorIs(t, d3.Err(), ErrFileDecbufFactoryClosed)
	require.NoError(t, d3.Close())

	// Decbufs created before Close keep reading from the still-open file.
	d1.Skip(testContentSize)
	require.NoError(t, d1.Err())
	require.Equal(t, crc32.Size, d1.Len())
	require.NoError(t, d1.Close())
	// Closing the same Decbuf twice must not release the file early.
	require.NoError(t, d1.Close())
	_, err := factory.file.Stat()
	require.NoError(t, err, "file should stay open while a Decbuf is in flight")

	d2.ResetAt(numLenBytes)
	require.Equal(t, byte(0x01), d2.Byte())
	require.NoError(t, d2.Err())
	require.NoError(t, d2.Close())

	_, err = factory.file.Stat()
	require.ErrorIs(t, err, os.ErrClosed, "file should be closed once the last Decbuf is closed")
	require.NoError(t, factory.Close())
}

func TestFileDecbufFactory_CloseDuringConcurrentReads(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))
	factory := createDecbufFactoryWithBytes(t, testContentSize, enc)

	const concurrency = 16
	started := make(chan struct{}, concurrency)
	g, ctx := errgroup.WithContext(t.Context())
	for w := 0; w < concurrency; w++ {
		g.Go(func() error {
			signalled := false
			for {
				d := factory.NewDecbufAtChecked(ctx, 0, table)
				if errors.Is(d.Err(), ErrFileDecbufFactoryClosed) {
					return d.Close()
				}
				if !signalled {
					started <- struct{}{}
					signalled = true
				}
				if err := d.Err(); err != nil {
					_ = d.Close()
					return err
				}
				if b := d.Byte(); b != 0x01 {
					_ = d.Close()
					return fmt.Errorf("got byte %d, want 1", b)
				}
				if err := d.Close(); err != nil {
					return err
				}
			}
		})
	}

	for w := 0; w < concurrency; w++ {
		<-started
	}
	require.NoError(t, factory.Close())
	require.NoError(t, g.Wait())

	_, err := factory.file.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestFileDecbufFactory_MissingFile(t *testing.T) {
	_, err := NewFileDecbufFactory(path.Join(t.TempDir(), "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestDecbufFactory_NewDecbufAtChecked_Concurrent(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))

	const (
		runs        = 100
		concurrency = 10
	)

	testDecbufFactory(t, testContentSize, enc, func(t *testing.T, factory DecbufFactory) {
		g, ctx := errgroup.WithContext(context.Background())

		for i := 0; i < concurrency; i++ {
			g.Go(func() error {
				for run := 0; run < runs; run++ {
					d := factory.NewDecbufAtChecked(ctx, 0, table)

					if err := d.Err(); err != nil {
						_ = d.Close()
						return err
					}

					if err := d.Close(); err != nil {
						return err
					}
				}

				return nil
			})
		}

		require.NoError(t, g.Wait())
	})
}

func TestDecbufFactory_NewDecbufAtUnchecked_HappyPath(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))

	testDecbufFactory(t, testContentSize, enc, func(t *testing.T, factory DecbufFactory) {
		d := factory.NewDecbufAtUnchecked(context.Background(), 0)
		t.Cleanup(func() {
			require.NoError(t, d.Close())
		})

		require.NoError(t, d.Err())
		require.Equal(t, testContentSize+crc32.Size, d.Len())
	})
}

func TestDecbufFactory_NewDecbufRaw_HappyPath(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))

	testDecbufFactory(t, testContentSize, enc, func(t *testing.T, factory DecbufFactory) {
		d := factory.NewRawDecbuf(context.Background())
		t.Cleanup(func() {
			require.NoError(t, d.Close())
		})

		require.NoError(t, d.Err())
		require.Equal(t, 4+testContentSize+crc32.Size, d.Len())
	})
}

func TestDecbufFactory_Stop(t *testing.T) {
	enc := createTestEncoder(testContentSize)
	enc.PutHash(crc32.New(table))

	testDecbufFactory(t, testContentSize, enc, func(t *testing.T, factory DecbufFactory) {
		require.NoError(t, factory.Close())

		d := factory.NewRawDecbuf(context.Background())
		t.Cleanup(func() {
			require.NoError(t, d.Close())
		})

		require.ErrorIs(t, d.Err(), ErrFileDecbufFactoryClosed)
	})
}

func testDecbufFactory(
	t *testing.T,
	length int,
	enc promencoding.Encbuf,
	test func(t *testing.T, factory DecbufFactory),
) {
	t.Run("DecbufFactory=Disk", func(t *testing.T) {
		diskFactory := createDecbufFactoryWithBytes(t, length, enc)
		test(t, diskFactory)
	})
}

func createTestEncoder(numBytes int) promencoding.Encbuf {
	enc := promencoding.Encbuf{}

	for i := 0; i < numBytes; i++ {
		enc.PutByte(0x01)
	}

	return enc
}

func createDecbufFactoryWithBytes(t testing.TB, length int, enc promencoding.Encbuf) *FileDecbufFactory {
	// Prepend the contents of the buffer with the length of the content portion
	// which does not include the trailing 4 bytes for a CRC 32.
	lenBytes := make([]byte, 4)
	binary.BigEndian.PutUint32(lenBytes, uint32(length))
	bytes := append(lenBytes, enc.Get()...)

	dir := t.TempDir()
	fileName := "test-file"
	filePath := path.Join(dir, fileName)
	require.NoError(t, os.WriteFile(filePath, bytes, 0700))

	diskFactory, err := NewFileDecbufFactory(filePath)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = diskFactory.Close()
	})

	return diskFactory
}
