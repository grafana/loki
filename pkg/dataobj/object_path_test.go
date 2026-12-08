package dataobj

import (
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTenantObjectKey(t *testing.T) {
	const content = "hello"
	// digest is the SHA-224 of content.
	const digest = "ea09ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193"

	t.Run("splits the digest after the prefix below the tenant directory of objects", func(t *testing.T) {
		key, err := TenantObjectKey(ObjectsDirectory, "acme", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.Equal(t, "objects/tenants/acme/ea/09ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193", key)
	})

	t.Run("splits the digest after the prefix below the tenant directory of indexes", func(t *testing.T) {
		key, err := TenantObjectKey(IndexDirectory, "acme", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.Equal(t, "indexes/tenants/acme/ea/09ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193", key)
	})

	t.Run("uses the prefix size to split the digest", func(t *testing.T) {
		key, err := TenantObjectKey(ObjectsDirectory, "acme", strings.NewReader(content), 4)
		require.NoError(t, err)
		require.Equal(t, "objects/tenants/acme/ea09/ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193", key)
	})

	t.Run("gives different keys to two tenants with the same digest", func(t *testing.T) {
		a, err := TenantObjectKey(ObjectsDirectory, "tenant-a", strings.NewReader(content), 2)
		require.NoError(t, err)
		b, err := TenantObjectKey(ObjectsDirectory, "tenant-b", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.NotEqual(t, a, b)
	})

	t.Run("accepts every character that a tenant ID allows and returns a clean relative path", func(t *testing.T) {
		key, err := TenantObjectKey(ObjectsDirectory, "a!-_.*'()0Z", strings.NewReader(content), 2)
		require.NoError(t, err)
		require.Equal(t, "objects/tenants/a!-_.*'()0Z/ea/09ae9cc6768c50fcee903ed054556e5bfc8347907f12598aa24193", key)
		require.Equal(t, path.Clean(key), key)
		require.False(t, strings.HasPrefix(key, "/"))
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
			key, err := TenantObjectKey(ObjectsDirectory, tc.tenant, strings.NewReader(content), tc.prefixSize)
			require.ErrorContains(t, err, tc.wantErr)
			require.Empty(t, key)
		})
	}
}
