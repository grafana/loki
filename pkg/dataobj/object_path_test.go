package dataobj

import (
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestObjectKey(t *testing.T) {
	const content = "hello"
	// digest is the SHA-224 of content.
	const digest = "ea09ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193"

	t.Run("splits the digest after the prefix below the tenant directory of objects", func(t *testing.T) {
		key, err := ObjectKey(ObjectsDirectory, "acme", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.Equal(t, "objects/tenants/acme/ea/09ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193", key)
	})

	t.Run("splits the digest after the prefix below the tenant directory of indexes", func(t *testing.T) {
		key, err := ObjectKey(IndexDirectory, "acme", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.Equal(t, "indexes/tenants/acme/ea/09ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193", key)
	})

	t.Run("uses the prefix size to split the digest", func(t *testing.T) {
		key, err := ObjectKey(ObjectsDirectory, "acme", strings.NewReader(content), 4)
		require.NoError(t, err)
		require.Equal(t, "objects/tenants/acme/ea09/ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193", key)
	})

	t.Run("gives different keys to two tenants with the same digest", func(t *testing.T) {
		a, err := ObjectKey(ObjectsDirectory, "tenant-a", strings.NewReader(content), 2)
		require.NoError(t, err)
		b, err := ObjectKey(ObjectsDirectory, "tenant-b", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.NotEqual(t, a, b)
	})

	t.Run("accepts every character that a tenant ID allows and returns a clean relative path", func(t *testing.T) {
		key, err := ObjectKey(ObjectsDirectory, "a!-_.*'()0Z", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.Equal(t, "objects/tenants/a!-_.*'()0Z/ea/09ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193", key)
		require.Equal(t, path.Clean(key), key)
		require.False(t, strings.HasPrefix(key, "/"))
	})

	t.Run("returns an error when the directory is not one of the constants", func(t *testing.T) {
		for _, directory := range []Directory{0, -1, 3} {
			key, err := ObjectKey(directory, "acme", strings.NewReader(content), 2)
			require.ErrorContains(t, err, "unknown directory")
			require.Empty(t, key)
		}
	})

	t.Run("returns an error before it reads the object when the prefix size is invalid", func(t *testing.T) {
		r := &countingReader{Reader: strings.NewReader(content)}

		_, err := ObjectKey(ObjectsDirectory, "acme", r, 0)
		require.Error(t, err)
		require.Zero(t, r.reads)
	})

	for name, tc := range map[string]struct {
		tenant     string
		prefixSize int
		wantErr    string
	}{
		"returns an error when the tenant is empty":                     {tenant: "", prefixSize: 2, wantErr: "tenant must not be empty"},
		"returns an error when the tenant holds a slash":                {tenant: "a/b", prefixSize: 2, wantErr: "invalid tenant"},
		"returns an error when the tenant is a dot":                     {tenant: ".", prefixSize: 2, wantErr: "invalid tenant"},
		"returns an error when the tenant is two dots":                  {tenant: "..", prefixSize: 2, wantErr: "invalid tenant"},
		"returns an error when the tenant is longer than 150 bytes":     {tenant: strings.Repeat("a", 151), prefixSize: 2, wantErr: "invalid tenant"},
		"returns an error when the tenant holds a space":                {tenant: "a b", prefixSize: 2, wantErr: "invalid tenant"},
		"returns an error when the prefix size is zero":                 {tenant: "acme", prefixSize: 0, wantErr: "prefix size 0"},
		"returns an error when the prefix size covers the whole digest": {tenant: "acme", prefixSize: len(digest), wantErr: "prefix size"},
	} {
		t.Run(name, func(t *testing.T) {
			key, err := ObjectKey(ObjectsDirectory, tc.tenant, strings.NewReader(content), tc.prefixSize)
			require.ErrorContains(t, err, tc.wantErr)
			require.Empty(t, key)
		})
	}
}

type countingReader struct {
	io.Reader
	reads int
}

func (r *countingReader) Read(p []byte) (int, error) {
	r.reads++
	return r.Reader.Read(p)
}

type closeErrReader struct {
	io.Reader
	closeErr error
}

func (r closeErrReader) Close() error { return r.closeErr }

type fakeReadRangeReader struct {
	rangeReader
	read func() (io.ReadCloser, error)
}

func (r fakeReadRangeReader) Read(context.Context) (io.ReadCloser, error) { return r.read() }

func TestObject_Key(t *testing.T) {
	const content = "hello"
	objectOf := func(tenants []string, read func() (io.ReadCloser, error)) *Object {
		return &Object{rr: fakeReadRangeReader{read: read}, tenants: tenants}
	}
	readContent := func() (io.ReadCloser, error) {
		return closeErrReader{Reader: strings.NewReader(content)}, nil
	}

	t.Run("returns the key of the bytes and the tenant of the object", func(t *testing.T) {
		obj := objectOf([]string{"acme"}, readContent)

		key, err := obj.Key(t.Context(), ObjectsDirectory, 2)
		require.NoError(t, err)
		want, err := ObjectKey(ObjectsDirectory, "acme", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.Equal(t, want, key)
	})

	t.Run("returns ErrNotSingleTenant without reading the object when it holds several tenants", func(t *testing.T) {
		obj := objectOf([]string{"acme", "other"}, func() (io.ReadCloser, error) {
			t.Fatal("the reader must not open")
			return nil, nil
		})

		key, err := obj.Key(t.Context(), ObjectsDirectory, 2)
		require.ErrorIs(t, err, ErrNotSingleTenant)
		require.Empty(t, key)
	})

	t.Run("returns ErrNotSingleTenant when the object holds no tenant", func(t *testing.T) {
		obj := objectOf(nil, readContent)

		_, err := obj.Key(t.Context(), ObjectsDirectory, 2)
		require.ErrorIs(t, err, ErrNotSingleTenant)
	})

	t.Run("returns an error when closing the reader fails", func(t *testing.T) {
		closeErr := errors.New("close failed")
		obj := objectOf([]string{"acme"}, func() (io.ReadCloser, error) {
			return closeErrReader{Reader: strings.NewReader(content), closeErr: closeErr}, nil
		})

		key, err := obj.Key(t.Context(), ObjectsDirectory, 2)
		require.ErrorIs(t, err, closeErr)
		require.Empty(t, key)
	})

	t.Run("returns both errors when the key and closing the reader fail", func(t *testing.T) {
		closeErr := errors.New("close failed")
		obj := objectOf([]string{"a/b"}, func() (io.ReadCloser, error) {
			return closeErrReader{Reader: strings.NewReader(content), closeErr: closeErr}, nil
		})

		_, err := obj.Key(t.Context(), ObjectsDirectory, 2)
		require.ErrorIs(t, err, closeErr)
		require.ErrorContains(t, err, "invalid tenant")
	})

	t.Run("returns an error when opening the reader fails", func(t *testing.T) {
		openErr := errors.New("open failed")
		obj := objectOf([]string{"acme"}, func() (io.ReadCloser, error) { return nil, openErr })

		_, err := obj.Key(t.Context(), ObjectsDirectory, 2)
		require.ErrorIs(t, err, openErr)
	})
}
