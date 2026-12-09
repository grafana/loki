package dataobj

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/grafana/dskit/tenant"
)

// tenantsDirectory is the path segment below objects/ or indexes/ that holds one subdirectory per
// tenant. A key of the shared layout, objects/<prefix>/<rest>, continues with a hexadecimal hash
// prefix, and "tenants" is not hexadecimal. So the two layouts never collide.
const tenantsDirectory = "tenants/"

// ObjectKeyPrefixSize is the number of hash characters in the directory name below the tenant
// directory of an index object or a compacted log object.
const ObjectKeyPrefixSize = 2

// ObjectsDirectory is the directory of the data object storage that holds the log objects.
const ObjectsDirectory = "objects/"

// IndexDirectory is the directory of the index storage that holds the index objects. The index
// storage is the part of the bucket below metastore.IndexStoragePrefix.
const IndexDirectory = "indexes/"

// ContentDigest reads r to the end and returns the hexadecimal SHA-224 of its bytes. The key of an
// object names the object by this digest.
func ContentDigest(r io.Reader) (string, error) {
	h := sha256.New224()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// TenantObjectKey returns the object storage key of an object of tenantID:
// <directory>tenants/<tenantID>/<prefix>/<rest>.
//
// directory is [ObjectsDirectory] or [IndexDirectory], and it ends with a slash. TenantObjectKey
// reads r to the end and names the object by the SHA-224 digest of the bytes. prefix is the first
// prefixSize characters of the digest, and rest is the remainder.
//
// TenantObjectKey returns an error if tenantID is not a valid tenant ID, because the key would then
// not be a clean relative path or would name another tenant directory. It also returns an error
// if prefixSize is not in [1, len(digest)).
func TenantObjectKey(directory, tenantID string, r io.Reader, prefixSize int) (string, error) {
	if tenantID == "" {
		return "", errors.New("tenant must not be empty")
	}
	if err := tenant.ValidTenantID(tenantID); err != nil {
		return "", fmt.Errorf("invalid tenant %q: %w", tenantID, err)
	}
	digest, err := ContentDigest(r)
	if err != nil {
		return "", err
	}
	if prefixSize < 1 || prefixSize >= len(digest) {
		return "", fmt.Errorf("prefix size %d is not in [1, %d)", prefixSize, len(digest))
	}
	return directory + tenantsDirectory + tenantID + "/" + digest[:prefixSize] + "/" + digest[prefixSize:], nil
}

// TenantKey returns the object storage key of o for tenantID, as [TenantObjectKey] does for the
// bytes of o.
//
// TenantKey hashes every byte of o, so its cost grows with the size of o. The caller reads o a
// second time to upload it.
func (o *Object) TenantKey(ctx context.Context, directory, tenantID string, prefixSize int) (key string, err error) {
	reader, err := o.Reader(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil {
			key, err = "", errors.Join(err, closeErr)
		}
	}()

	return TenantObjectKey(directory, tenantID, reader, prefixSize)
}
