package uploader_test

import (
	"io"
	"regexp"
	"testing"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/fixtures"
	"github.com/grafana/loki/v3/pkg/dataobj/uploader"
)

func TestUploader_Upload(t *testing.T) {
	newObject := func(t *testing.T, tenant, line string) *dataobj.Object {
		t.Helper()
		b := fixtures.NewLogsFixtureBuilder(t)
		b.ForStream(`{app="foo"}`).Entry(1, "", line)
		obj, closer := fixtures.DataObject(t,
			fixtures.StreamsSection(t, tenant, b.Streams()),
			fixtures.LogsSection(t, tenant, b.Logs()),
		)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		return obj
	}
	newUploader := func(t *testing.T, prefixSize int) (*uploader.Uploader, objstore.Bucket) {
		t.Helper()
		bucket := objstore.NewInMemBucket()
		return uploader.New(uploader.Config{SHAPrefixSize: prefixSize}, bucket, log.NewNopLogger()), bucket
	}
	listKeys := func(t *testing.T, bucket objstore.Bucket) []string {
		t.Helper()
		var keys []string
		require.NoError(t, bucket.Iter(t.Context(), "", func(name string) error {
			keys = append(keys, name)
			return nil
		}, objstore.WithRecursiveIter()))
		return keys
	}
	tenantKey := regexp.MustCompile(`^objects/tenants/([^/]+)/[0-9a-f]{2}/[0-9a-f]{54}$`)

	t.Run("uploads the object to the directory of its tenant under the hash of its content", func(t *testing.T) {
		u, bucket := newUploader(t, 2)
		obj := newObject(t, "tenant-a", "line")

		key, err := u.Upload(t.Context(), obj)
		require.NoError(t, err)

		match := tenantKey.FindStringSubmatch(key)
		require.NotNil(t, match, key)
		require.Equal(t, "tenant-a", match[1])
		require.Equal(t, []string{key}, listKeys(t, bucket))

		reader, err := bucket.Get(t.Context(), key)
		require.NoError(t, err)
		defer reader.Close()
		stored, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Equal(t, obj.Size(), int64(len(stored)))
	})

	t.Run("returns the same key when the same object is uploaded twice", func(t *testing.T) {
		u, bucket := newUploader(t, 2)
		obj := newObject(t, "tenant-a", "line")

		first, err := u.Upload(t.Context(), obj)
		require.NoError(t, err)
		second, err := u.Upload(t.Context(), obj)
		require.NoError(t, err)

		require.Equal(t, first, second)
		require.Equal(t, []string{first}, listKeys(t, bucket))
	})

	t.Run("returns keys in the own directory of each tenant when two tenants upload the same line", func(t *testing.T) {
		u, bucket := newUploader(t, 2)

		a, err := u.Upload(t.Context(), newObject(t, "tenant-a", "line"))
		require.NoError(t, err)
		b, err := u.Upload(t.Context(), newObject(t, "tenant-b", "line"))
		require.NoError(t, err)

		require.NotEqual(t, a, b)
		require.Equal(t, "tenant-a", tenantKey.FindStringSubmatch(a)[1])
		require.Equal(t, "tenant-b", tenantKey.FindStringSubmatch(b)[1])
		require.Len(t, listKeys(t, bucket), 2)
	})

	t.Run("returns different keys when a tenant uploads different objects", func(t *testing.T) {
		u, _ := newUploader(t, 2)

		first, err := u.Upload(t.Context(), newObject(t, "tenant-a", "one"))
		require.NoError(t, err)
		second, err := u.Upload(t.Context(), newObject(t, "tenant-a", "two"))
		require.NoError(t, err)

		require.NotEqual(t, first, second)
	})

	t.Run("splits the hash after the configured prefix size", func(t *testing.T) {
		u, _ := newUploader(t, 3)

		key, err := u.Upload(t.Context(), newObject(t, "tenant-a", "line"))
		require.NoError(t, err)

		require.Regexp(t, `^objects/tenants/tenant-a/[0-9a-f]{3}/[0-9a-f]{53}$`, key)
	})

	for name, tenant := range map[string]string{
		"uploads nothing and returns an error when the tenant is empty":         "",
		"uploads nothing and returns an error when the tenant holds a slash":    "tenant/../other",
		"uploads nothing and returns an error when the tenant is two dots":      "..",
		"uploads nothing and returns an error when the tenant holds a new line": "tenant\na",
	} {
		t.Run(name, func(t *testing.T) {
			u, bucket := newUploader(t, 2)

			key, err := u.Upload(t.Context(), newObject(t, tenant, "line"))

			require.Error(t, err)
			require.Empty(t, key)
			require.Empty(t, listKeys(t, bucket))
		})
	}

	t.Run("uploads nothing and returns an error when the object holds two tenants", func(t *testing.T) {
		u, bucket := newUploader(t, 2)
		b := fixtures.NewLogsFixtureBuilder(t)
		b.ForStream(`{app="foo"}`).Entry(1, "", "line")
		obj, closer := fixtures.DataObject(t,
			fixtures.StreamsSection(t, "tenant-a", b.Streams()),
			fixtures.LogsSection(t, "tenant-a", b.Logs()),
			fixtures.StreamsSection(t, "tenant-b", b.Streams()),
			fixtures.LogsSection(t, "tenant-b", b.Logs()),
		)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		key, err := u.Upload(t.Context(), obj)

		require.ErrorIs(t, err, dataobj.ErrNotSingleTenant)
		require.Empty(t, key)
		require.Empty(t, listKeys(t, bucket))
	})
}

func TestConfig_Validate(t *testing.T) {
	for name, tc := range map[string]struct {
		prefixSize int
		wantErr    string
	}{
		"accepts the default prefix size":                           {prefixSize: uploader.DefaultSHAPrefixSize},
		"accepts the longest prefix size that leaves a rest":        {prefixSize: 55},
		"returns an error when the prefix size is zero":             {prefixSize: 0, wantErr: "SHAPrefixSize: prefix size 0 is not in [1, 56)"},
		"returns an error when the prefix size covers the digest":   {prefixSize: 56, wantErr: "SHAPrefixSize: prefix size 56 is not in [1, 56)"},
		"returns an error when the prefix size is above the digest": {prefixSize: 100, wantErr: "prefix size 100"},
	} {
		t.Run(name, func(t *testing.T) {
			err := (&uploader.Config{SHAPrefixSize: tc.prefixSize}).Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
