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

// tenantsSegment is the path segment below a [Directory] that holds one subdirectory per tenant.
//
// Older versions wrote keys without it, such as objects/<prefix>/<rest>. Those keys continue with
// a hexadecimal prefix, and "tenants" is not hexadecimal, so the two layouts never collide.
const tenantsSegment = "tenants/"

// digestLength is the length of the hexadecimal SHA-224 digest that names an object.
const digestLength = sha256.Size224 * 2

// ObjectKeyPrefixSize is the number of hash characters in the directory name below the tenant
// directory of the keys that the index writers and the compactor build.
//
// The uploader of the builder reads its prefix size from a flag instead.
const ObjectKeyPrefixSize = 2

// Directory is a top-level directory of the object storage. Each directory holds the objects of one
// kind.
type Directory int

const (
	// ObjectsDirectory holds the log objects. It is in the data object storage.
	ObjectsDirectory Directory = iota + 1

	// IndexDirectory holds the index objects. It is in the index storage, which is the part of the
	// bucket below metastore.IndexStoragePrefix.
	IndexDirectory
)

// Prefix returns the path of d, with a trailing slash. It returns an empty string if d is not one
// of the constants of this package.
func (d Directory) Prefix() string {
	switch d {
	case ObjectsDirectory:
		return "objects/"
	case IndexDirectory:
		return "indexes/"
	default:
		return ""
	}
}

// TenantsPrefix returns the path of the directory that holds the directories of all tenants of d,
// with a trailing slash. It returns an empty string if d is not one of the constants of this
// package.
func (d Directory) TenantsPrefix() string {
	if d.Prefix() == "" {
		return ""
	}
	return d.Prefix() + tenantsSegment
}

// ValidateTenantID returns an error if id cannot name a tenant directory. The directory name must
// be a clean relative path, and it must not name another tenant directory.
func ValidateTenantID(id string) error {
	if id == "" {
		return errors.New("tenant must not be empty")
	}
	if err := tenant.ValidTenantID(id); err != nil {
		return fmt.Errorf("invalid tenant %q: %w", id, err)
	}
	return nil
}

// ValidatePrefixSize returns an error if prefixSize is not in [1, len(digest)). A key splits the
// digest of an object into a prefix and a rest, and both must be longer than zero.
func ValidatePrefixSize(prefixSize int) error {
	if prefixSize < 1 || prefixSize >= digestLength {
		return fmt.Errorf("prefix size %d is not in [1, %d)", prefixSize, digestLength)
	}
	return nil
}

// ContentDigest reads r to the end and returns the hexadecimal SHA-224 of its bytes. The key of an
// object names the object by this digest.
func ContentDigest(r io.Reader) (string, error) {
	h := sha256.New224()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ObjectKey returns the object storage key of an object of tenantID:
// <directory>tenants/<tenantID>/<prefix>/<rest>.
//
// ObjectKey reads r to the end and names the object by the SHA-224 digest of the bytes. prefix is
// the first prefixSize characters of the digest, and rest is the remainder.
//
// ObjectKey returns an error, and reads nothing, if directory is not one of the constants of this
// package, if tenantID fails [ValidateTenantID], or if prefixSize fails [ValidatePrefixSize]. It
// returns an error if reading r fails.
func ObjectKey(directory Directory, tenantID string, r io.Reader, prefixSize int) (string, error) {
	if directory.Prefix() == "" {
		return "", fmt.Errorf("unknown directory %d", directory)
	}
	if err := ValidateTenantID(tenantID); err != nil {
		return "", err
	}
	if err := ValidatePrefixSize(prefixSize); err != nil {
		return "", err
	}
	digest, err := ContentDigest(r)
	if err != nil {
		return "", err
	}
	return directory.TenantsPrefix() + tenantID + "/" + digest[:prefixSize] + "/" + digest[prefixSize:], nil
}

// Key returns the object storage key of o, as [ObjectKey] does for the bytes of o and the tenant of
// o.
//
// Key hashes every byte of o, so its cost grows with the size of o.
//
// Key returns an error, and no key, if o does not hold exactly one tenant, if the reader of o fails
// to open or to close, or for any reason that [ObjectKey] returns an error.
func (o *Object) Key(ctx context.Context, directory Directory, prefixSize int) (key string, err error) {
	tenantID, err := o.Tenant()
	if err != nil {
		return "", err
	}
	reader, err := o.Reader(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil {
			key, err = "", errors.Join(err, closeErr)
		}
	}()

	return ObjectKey(directory, tenantID, reader, prefixSize)
}
