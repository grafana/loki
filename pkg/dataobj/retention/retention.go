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
	"sync"
	"time"

	"github.com/grafana/dskit/tenant"
	"github.com/thanos-io/objstore"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

// maxConcurrentRequests caps the object storage requests that one call runs
// at the same time.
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
// FindExpired lists the window directories under [metastore.TocPrefix]. It
// then lists the directory of tenantID in each expired window, and returns
// the window if the listing holds the ToC of tenantID. It reads no ToC.
//
// It returns an error for a ToC directory that is not the name of a window,
// because the ToCs under such a directory would never expire.
func FindExpired(ctx context.Context, indexBucket objstore.BucketReader, tenantID string, cutoff time.Time) (Expired, error) {
	if err := validateTenant(tenantID); err != nil {
		return Expired{}, err
	}
	windows, err := metastore.ListTableOfContentsWindows(ctx, indexBucket)
	if err != nil {
		return Expired{}, err
	}

	var candidates []time.Time
	for _, window := range windows {
		if window.Add(metastore.MetastoreWindowSize).After(cutoff) {
			// The windows are sorted, so every later window ends after cutoff.
			break
		}
		candidates = append(candidates, window)
	}

	found := make([]bool, len(candidates))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentRequests)
	for i, window := range candidates {
		g.Go(func() error {
			path := metastore.TableOfContentsPath(tenantID, window)
			dir := metastore.TableOfContentsWindowPrefix(window) + tenantID + objstore.DirDelim
			err := indexBucket.Iter(gctx, dir, func(name string) error {
				if name == path {
					found[i] = true
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("listing %s: %w", dir, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return Expired{}, err
	}

	expired := Expired{tenant: tenantID}
	for i, window := range candidates {
		if found[i] {
			expired.windows = append(expired.windows, window)
		}
	}
	return expired, nil
}

// Windows returns a copy of the windows of the expired ToCs, oldest first.
func (e Expired) Windows() []time.Time {
	return slices.Clone(e.windows)
}

// Path returns the path of the ToC of the tenant for window, relative to the
// index storage.
func (e Expired) Path(window time.Time) string {
	return metastore.TableOfContentsPath(e.tenant, window)
}

// Delete deletes the expired ToCs from indexBucket. It returns the windows
// whose ToCs it deleted, oldest first. A ToC that is already gone counts as
// deleted.
//
// A failed delete does not stop the other deletes. Delete returns the errors
// of the deletes that failed for a reason other than the end of ctx. Delete
// checks ctx before it starts each delete. If ctx ends, Delete starts no more
// deletes and also returns the context error.
func (e Expired) Delete(ctx context.Context, indexBucket objstore.Bucket) ([]time.Time, error) {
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
			path := e.Path(window)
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
	return deleted, errors.Join(errs...)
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
