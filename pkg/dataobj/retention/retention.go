// Package retention finds and deletes the ToCs of a tenant that hold no data
// that the tenant retains.
//
// A deleted ToC no longer reaches its index objects, or the log objects that
// they reference. The deletion sweep later deletes each object that no ToC
// reaches. So this package deletes only ToCs, and never index or log objects.
package retention

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grafana/dskit/tenant"
	"github.com/thanos-io/objstore"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

// maxConcurrentRequests caps the deletes that one Delete call runs at the
// same time.
const maxConcurrentRequests = 16

// Expired holds the ToCs of one tenant whose windows end at or before a
// cutoff. Only [FindExpired] builds it, so [Expired.Delete] deletes only
// expired ToCs of one tenant.
type Expired struct {
	tenant string
	// windows is sorted, oldest first.
	windows []time.Time
}

// FindExpired returns the ToCs of tenantID whose windows end at or before
// cutoff. indexBucket is the index storage, as [metastore.NewIndexBucket]
// returns it. The caller must keep cutoff far enough in the past that no
// writer still adds entries to the expired windows.
//
// A window ends at its start plus [metastore.MetastoreWindowSize]. Every entry
// of a ToC lies in its window, so an expired ToC points to no data at or after
// cutoff.
//
// FindExpired lists every path under [metastore.TocPrefix] in one recursive
// listing, for all tenants and windows. It returns each window whose ToC path
// of tenantID is in the listing. It reads no ToC. The listing costs one
// request for each page of keys, not one request for each window.
//
// It returns an error for a ToC directory that is not the name of a window,
// because the ToCs under such a directory would never expire.
func FindExpired(ctx context.Context, indexBucket objstore.BucketReader, tenantID string, cutoff time.Time) (Expired, error) {
	if err := validateTenant(tenantID); err != nil {
		return Expired{}, err
	}

	expired := Expired{tenant: tenantID}
	err := indexBucket.Iter(ctx, metastore.TocPrefix, func(name string) error {
		windowDir, _, ok := strings.Cut(strings.TrimPrefix(name, metastore.TocPrefix), objstore.DirDelim)
		if !ok {
			return nil
		}
		window, err := metastore.ParseTableOfContentsWindowPrefix(metastore.TocPrefix + windowDir + objstore.DirDelim)
		if err != nil {
			return err
		}
		if !window.Add(metastore.MetastoreWindowSize).After(cutoff) && name == metastore.TableOfContentsPath(tenantID, window) {
			expired.windows = append(expired.windows, window)
		}
		return nil
	}, objstore.WithRecursiveIter())
	if err != nil {
		return Expired{}, fmt.Errorf("listing ToCs: %w", err)
	}
	slices.SortFunc(expired.windows, time.Time.Compare)
	return expired, nil
}

// Windows returns a copy of the windows of the expired ToCs, oldest first.
func (e Expired) Windows() []time.Time {
	return slices.Clone(e.windows)
}

// Delete deletes the expired ToCs from indexBucket. It returns the paths of
// the ToCs that it deleted, relative to the index storage, oldest first. A
// ToC that is already gone counts as deleted.
//
// A failed delete does not stop the other deletes. Delete returns the errors
// of the deletes that failed for a reason other than the end of ctx. Delete
// checks ctx before it starts each delete. If ctx ends, Delete starts no more
// deletes and also returns the context error.
func (e Expired) Delete(ctx context.Context, indexBucket objstore.Bucket) ([]string, error) {
	var (
		resultsMu sync.Mutex
		deleted   []time.Time
		errs      []error
	)
	var g errgroup.Group
	g.SetLimit(maxConcurrentRequests)
	for _, window := range e.windows {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			// g.Go can wait for a free slot after the check above.
			if ctx.Err() != nil {
				return nil
			}
			path := metastore.TableOfContentsPath(e.tenant, window)
			err := indexBucket.Delete(ctx, path)
			if indexBucket.IsObjNotFoundErr(err) {
				err = nil
			}
			resultsMu.Lock()
			defer resultsMu.Unlock()
			switch {
			case err == nil:
				deleted = append(deleted, window)
			// A delete that fails because ctx ended says nothing about the
			// ToC. The context error below reports it once.
			case ctx.Err() != nil && errors.Is(err, ctx.Err()):
			default:
				errs = append(errs, fmt.Errorf("deleting ToC %s: %w", path, err))
			}
			return nil
		})
	}
	// The deletes return no error. They collect their results under resultsMu.
	_ = g.Wait()

	if err := ctx.Err(); err != nil {
		errs = append(errs, err)
	}
	slices.SortFunc(deleted, time.Time.Compare)
	paths := make([]string, 0, len(deleted))
	for _, window := range deleted {
		paths = append(paths, metastore.TableOfContentsPath(e.tenant, window))
	}
	return paths, errors.Join(errs...)
}

// validateTenant returns an error if tenantID is empty or not valid. A ToC
// path holds the tenant ID, so a tenant ID with a slash could select the ToC
// of another tenant.
func validateTenant(tenantID string) error {
	if tenantID == "" {
		return errors.New("tenant must not be empty")
	}
	if err := tenant.ValidTenantID(tenantID); err != nil {
		return fmt.Errorf("invalid tenant %q: %w", tenantID, err)
	}
	return nil
}
