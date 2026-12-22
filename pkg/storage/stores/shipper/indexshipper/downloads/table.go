package downloads

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/concurrency"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/storage/chunk/client/util"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/storage"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/spanlogger"
)

const (
	maxDownloadConcurrency = 50
)

type Table interface {
	Close()
	ForEach(ctx context.Context, userID string, callback index.ForEachIndexCallback) error
	ForEachConcurrent(ctx context.Context, userID string, callback index.ForEachIndexCallback) error
	DropUnusedIndex(ttl time.Duration, now time.Time) (bool, error)
	Sync(ctx context.Context) error
	EnsureQueryReadiness(ctx context.Context, users []tenantPreload) error
	// DropNotOwned evicts the user index sets that dropFilter says this instance
	// no longer owns.
	DropNotOwned(ctx context.Context, dropFilter DropFilter) error
}

type tableOptions struct {
	fileFilter FileFilter
}

func (t *table) userFileFilter(userID string) indexSetFileFilter {
	if t.opts.fileFilter == nil || userID == "" {
		return nil
	}
	return func(files []storage.IndexFile) ([]storage.IndexFile, error) {
		return t.opts.fileFilter(t.name, userID, files)
	}
}

// table is a collection of multiple files created for a same table by various ingesters.
// All the public methods are concurrency safe and take care of mutexes to avoid any data race.
type table struct {
	name              string
	cacheLocation     string
	storageClient     storage.Client
	openIndexFileFunc index.OpenIndexFileFunc
	metrics           *metrics
	maxConcurrent     int
	downloadTimeout   time.Duration
	opts              tableOptions

	baseUserIndexSet, baseCommonIndexSet storage.IndexSet

	logger       log.Logger
	indexSets    map[string]IndexSet
	indexSetsMtx sync.RWMutex
}

// newTable defers loading files until they are needed.
func newTable(name, cacheLocation string, storageClient storage.Client, openIndexFileFunc index.OpenIndexFileFunc, metrics *metrics, downloadTimeout time.Duration, opts tableOptions) Table {
	maxConcurrent := max(runtime.GOMAXPROCS(0)/2, 1)
	return &table{
		name:               name,
		cacheLocation:      cacheLocation,
		storageClient:      storageClient,
		baseUserIndexSet:   storage.NewIndexSet(storageClient, true),
		baseCommonIndexSet: storage.NewIndexSet(storageClient, false),
		logger:             log.With(util_log.Logger, "table-name", name),
		openIndexFileFunc:  openIndexFileFunc,
		metrics:            metrics,
		maxConcurrent:      maxConcurrent,
		downloadTimeout:    downloadTimeout,
		opts:               opts,
		indexSets:          map[string]IndexSet{},
	}
}

// loadTable restores cached indexes at startup and leaves readiness to the next preload.
func loadTable(name, cacheLocation string, storageClient storage.Client, openIndexFileFunc index.OpenIndexFileFunc, metrics *metrics, downloadTimeout time.Duration, opts tableOptions) (Table, error) {
	err := util.EnsureDirectory(cacheLocation)
	if err != nil {
		return nil, err
	}

	dirEntries, err := os.ReadDir(cacheLocation)
	if err != nil {
		return nil, err
	}

	maxConcurrent := max(runtime.GOMAXPROCS(0)/2, 1)

	table := table{
		name:               name,
		cacheLocation:      cacheLocation,
		storageClient:      storageClient,
		baseUserIndexSet:   storage.NewIndexSet(storageClient, true),
		baseCommonIndexSet: storage.NewIndexSet(storageClient, false),
		logger:             log.With(util_log.Logger, "table-name", name),
		indexSets:          map[string]IndexSet{},
		openIndexFileFunc:  openIndexFileFunc,
		metrics:            metrics,
		maxConcurrent:      maxConcurrent,
		downloadTimeout:    downloadTimeout,
		opts:               opts,
	}

	level.Debug(table.logger).Log("msg", "opening locally present files for table", "table", name, "files", fmt.Sprint(dirEntries))

	// common index files are outside the directories and user index files are in the directories
	for _, entry := range dirEntries {
		if !entry.IsDir() {
			continue
		}

		userID := entry.Name()
		logger := loggerWithUserID(table.logger, userID)
		userIndexSet, err := newIndexSet(name, userID, filepath.Join(cacheLocation, userID),
			table.baseUserIndexSet, openIndexFileFunc, logger, table.downloadTimeout, false)
		if err != nil {
			return nil, err
		}
		userIndexSet.fileFilter = table.userFileFilter(userID)

		err = userIndexSet.Init(false, logger)
		if err != nil {
			return nil, err
		}

		table.indexSets[userID] = userIndexSet
	}

	commonIndexSet, err := NewIndexSet(name, "", cacheLocation, table.baseCommonIndexSet,
		openIndexFileFunc, table.logger, table.downloadTimeout)
	if err != nil {
		return nil, err
	}

	err = commonIndexSet.Init(false, table.logger)
	if err != nil {
		return nil, err
	}

	table.indexSets[""] = commonIndexSet

	return &table, nil
}

// Close Closes references to all the index.
func (t *table) Close() {
	t.indexSetsMtx.Lock()
	defer t.indexSetsMtx.Unlock()

	for _, userIndexSet := range t.indexSets {
		userIndexSet.Close()
	}

	t.indexSets = map[string]IndexSet{}
}

func (t *table) ForEachConcurrent(ctx context.Context, userID string, callback index.ForEachIndexCallback) error {
	g, ctx := errgroup.WithContext(ctx)
	if t.maxConcurrent == 0 {
		panic("maxConcurrent cannot be 0, downloads.table is being initialized without setting maxConcurrent")
	}
	g.SetLimit(t.maxConcurrent)

	// iterate through both user and common index
	users := []string{userID, ""}

	for i := range users {
		// bind locally within iteration before
		// sending to goroutine
		uid := users[i]

		g.Go(func() error {
			indexSet, _, err := t.getOrCreateIndexSet(ctx, uid, true, nil)
			if err != nil {
				return err
			}

			if indexSet.Err() != nil {
				t.cleanupBrokenIndexSet(ctx, uid)
				return indexSet.Err()
			}

			err = indexSet.ForEachConcurrent(ctx, callback)

			// The pre-check above races with Init's defer: if Init was still in
			// flight when we checked Err(), we entered ForEachConcurrent with
			// Err() == nil, parked on the readiness gate, and only saw the
			// error once Init's defer marked it ready. In that case cleanup
			// hasn't run yet — do it now so the next caller creates a fresh
			// indexSet instead of hitting the same broken one.
			if err != nil && indexSet.Err() != nil {
				t.cleanupBrokenIndexSet(ctx, uid)
			}
			return err
		})
	}
	return g.Wait()
}

func (t *table) ForEach(ctx context.Context, userID string, callback index.ForEachIndexCallback) error {
	// iterate through both user and common index
	for _, uid := range []string{userID, ""} {
		indexSet, _, err := t.getOrCreateIndexSet(ctx, uid, true, nil)
		if err != nil {
			return err
		}

		if indexSet.Err() != nil {
			t.cleanupBrokenIndexSet(ctx, uid)
			return indexSet.Err()
		}

		err = indexSet.ForEach(ctx, callback)
		if err != nil {
			// See the comment in ForEachConcurrent above: the pre-check races
			// with Init's defer, so an error surfaced here may reflect a broken
			// indexSet that hasn't been cleaned up yet.
			if indexSet.Err() != nil {
				t.cleanupBrokenIndexSet(ctx, uid)
			}
			return err
		}
	}

	return nil
}

func (t *table) findExpiredIndexSets(ttl time.Duration, now time.Time) []string {
	t.indexSetsMtx.RLock()
	defer t.indexSetsMtx.RUnlock()

	var expiredIndexSets []string
	commonIndexSetExpired := false

	for userID, userIndexSet := range t.indexSets {
		lastUsedAt := userIndexSet.LastUsedAt()
		if lastUsedAt.Add(ttl).Before(now) {
			if userID == "" {
				// add the userID for common index set at the end of the list to make sure it is the last one cleaned up
				// because we remove directories containing the index sets which in case of common index is
				// the parent directory of all the user index sets.
				commonIndexSetExpired = true
			} else {
				expiredIndexSets = append(expiredIndexSets, userID)
			}
		}
	}

	// common index set should expire only after all the user index sets have expired.
	if commonIndexSetExpired && len(expiredIndexSets) == len(t.indexSets)-1 {
		expiredIndexSets = append(expiredIndexSets, "")
	}

	return expiredIndexSets
}

// DropUnusedIndex drops the index set if it has not been queried for at least ttl duration.
// It returns true if the whole table gets dropped.
func (t *table) DropUnusedIndex(ttl time.Duration, now time.Time) (bool, error) {
	indexSetsToCleanup := t.findExpiredIndexSets(ttl, now)

	if len(indexSetsToCleanup) > 0 {
		t.indexSetsMtx.Lock()
		defer t.indexSetsMtx.Unlock()
		for _, userID := range indexSetsToCleanup {
			// additional check for cleaning up the common index set when it is the only one left.
			// This is just for safety because the index sets could change between findExpiredIndexSets and the actual cleanup.
			if userID == "" && len(t.indexSets) != 1 {
				level.Info(t.logger).Log("msg", "skipping cleanup of common index set because we possibly have unexpired user index sets left")
				continue
			}

			// DropNotOwned may have evicted it since findExpiredIndexSets.
			indexSet, ok := t.indexSets[userID]
			if !ok {
				continue
			}

			level.Info(t.logger).Log("msg", "cleaning up expired index set", "user_id", userID)
			if err := indexSet.DropAllDBs(); err != nil {
				return false, err
			}

			delete(t.indexSets, userID)
		}

		return len(t.indexSets) == 0, nil
	}

	return false, nil
}

// DropNotOwned implements Table. Only user index sets kept ready for queries
// are considered: ones created on demand by a query are left to the TTL, and
// so is the common index set, which every index gateway needs.
func (t *table) DropNotOwned(ctx context.Context, dropFilter DropFilter) error {
	t.indexSetsMtx.RLock()
	candidates := make([]string, 0, len(t.indexSets))
	for userID, indexSet := range t.indexSets {
		// Skip index sets still initialising: evicting one would wait for it
		// while holding indexSetsMtx, which blocks every query of the table.
		if userID != "" && indexSet.QueryReady() && isIndexSetReady(indexSet) {
			candidates = append(candidates, userID)
		}
	}
	t.indexSetsMtx.RUnlock()

	if len(candidates) == 0 {
		return nil
	}

	toDrop, err := dropFilter(t.name, candidates)
	if err != nil {
		return err
	}
	if len(toDrop) == 0 {
		return nil
	}

	t.indexSetsMtx.Lock()
	defer t.indexSetsMtx.Unlock()
	for _, userID := range toDrop {
		if err := ctx.Err(); err != nil {
			return err
		}
		indexSet, ok := t.indexSets[userID]
		if !ok || !indexSet.QueryReady() || !isIndexSetReady(indexSet) {
			continue
		}
		level.Info(t.logger).Log("msg", "evicting index set no longer owned by this instance", "user_id", userID)
		// Remove it even if Evict fails: an evicted set fails every query, so
		// keeping it would break the tenant if this instance owns it again.
		err := indexSet.Evict()
		delete(t.indexSets, userID)
		if err != nil {
			return errors.Wrapf(err, "failed to evict index set %s for table %s", userID, t.name)
		}
	}
	return nil
}

// isIndexSetReady reports whether set has finished initialising. Index
// sets other than *indexSet are assumed ready.
func isIndexSetReady(set IndexSet) bool {
	if is, ok := set.(*indexSet); ok {
		return is.indexMtx.isReady()
	}
	return true
}

// Sync downloads updated and new files from the storage relevant for the table and removes the deleted ones
func (t *table) Sync(ctx context.Context) error {
	level.Debug(t.logger).Log("msg", "syncing files for table", "table", t.name)

	t.indexSetsMtx.RLock()
	users := slices.Collect(maps.Keys(t.indexSets))
	t.indexSetsMtx.RUnlock()

	var firstErr error
	for _, userID := range users {
		if err := ctx.Err(); err != nil {
			return err
		}

		t.indexSetsMtx.RLock()
		indexSet, ok := t.indexSets[userID]
		t.indexSetsMtx.RUnlock()

		if !ok {
			continue
		}

		// record the error but don't stop the loop so healthy sets still advance
		if err := indexSet.Sync(ctx); err != nil && firstErr == nil {
			firstErr = errors.Wrapf(err, "failed to sync index set %s for table %s", userID, t.name)
		}
	}

	return firstErr
}

// getOrCreateIndexSet reports whether it created a set and started initializing it.
// forQuerying enables query-time download metrics and bypasses the listing cache.
func (t *table) getOrCreateIndexSet(ctx context.Context, id string, forQuerying bool, files []storage.IndexFile) (IndexSet, bool, error) {
	logger := spanlogger.FromContext(ctx, loggerWithUserID(t.logger, id))

	t.indexSetsMtx.RLock()
	indexSet, ok := t.indexSets[id]
	t.indexSetsMtx.RUnlock()
	if ok {
		return indexSet, false, nil
	}

	t.indexSetsMtx.Lock()
	defer t.indexSetsMtx.Unlock()

	indexSet, ok = t.indexSets[id]
	if ok {
		return indexSet, false, nil
	}

	baseIndexSet := t.baseUserIndexSet
	if id == "" {
		baseIndexSet = t.baseCommonIndexSet
	}

	// instantiate the index set, add it to the map. Index sets created other
	// than for a query are created for query readiness.
	newSet, err := newIndexSet(t.name, id, filepath.Join(t.cacheLocation, id), baseIndexSet, t.openIndexFileFunc, loggerWithUserID(t.logger, id), t.downloadTimeout, !forQuerying)
	if err != nil {
		return nil, false, err
	}
	newSet.fileFilter = t.userFileFilter(id)
	indexSet = newSet
	t.indexSets[id] = indexSet

	// initialize the index set in async mode
	// it is up to the caller to wait for its readiness using IndexSet.AwaitReady()
	go func() {
		start := time.Now()
		err := newSet.initWithFiles(forQuerying, logger, files)
		duration := time.Since(start)

		level.Info(logger).Log("msg", "init index set", "duration", duration, "success", err == nil)

		if forQuerying {
			t.metrics.queryTimeTableDownloadDurationSeconds.WithLabelValues(t.name).Add(duration.Seconds())
			t.metrics.queryWaitTime.WithLabelValues(t.name).Observe(duration.Seconds())
			level.Info(logger).Log("msg", "downloaded index set at query time", "duration", duration)
		}

		if err != nil {
			level.Error(logger).Log("msg", "failed to init user index set", "err", err)
			t.cleanupBrokenIndexSet(ctx, id)
		}
	}()

	return indexSet, true, nil
}

// cleanupBrokenIndexSet if an indexSet with given id exists and is really broken i.e Err() returns a non-nil error
func (t *table) cleanupBrokenIndexSet(ctx context.Context, id string) {
	t.indexSetsMtx.Lock()
	defer t.indexSetsMtx.Unlock()

	indexSet, ok := t.indexSets[id]
	if !ok || indexSet.Err() == nil {
		return
	}

	level.Error(util_log.WithContext(ctx, t.logger)).Log("msg", "index set has a problem, cleaning it up", "index_set", id, "err", indexSet.Err())
	if err := indexSet.DropAllDBs(); err != nil {
		level.Error(t.logger).Log("msg", "failed to cleanup broken index set", "index_set", id, "err", err)
	}

	delete(t.indexSets, id)
}

// EnsureQueryReadiness downloads the selected user indexes and the common index,
// which can also hold data for the selected users.
func (t *table) EnsureQueryReadiness(ctx context.Context, users []tenantPreload) error {
	commonIndexSet, _, err := t.getOrCreateIndexSet(ctx, "", false, nil)
	if err != nil {
		return err
	}
	if err := commonIndexSet.AwaitReady(ctx, "ensure query readiness"); err != nil {
		return err
	}
	if err := commonIndexSet.Err(); err != nil {
		return err
	}

	commonIndexSet.MarkQueryReady()

	var loaded, missing []tenantPreload
	t.indexSetsMtx.Lock()
	commonIndexSet.UpdateLastUsedAt()
	for _, user := range users {
		if indexSet, ok := t.indexSets[user.tenantID]; ok {
			indexSet.UpdateLastUsedAt()
			loaded = append(loaded, user)
		} else {
			missing = append(missing, user)
		}
	}
	t.indexSetsMtx.Unlock()

	// Preload can add shards to an already loaded tenant.
	for _, user := range loaded {
		if err := t.ensureUserQueryReadiness(ctx, user); err != nil {
			return err
		}
	}

	return concurrency.ForEachJob(ctx, len(missing), maxDownloadConcurrency, func(ctx context.Context, idx int) error {
		return t.ensureUserQueryReadiness(ctx, missing[idx])
	})
}

func (t *table) ensureUserQueryReadiness(ctx context.Context, user tenantPreload) error {
	indexSet, created, err := t.getOrCreateIndexSet(ctx, user.tenantID, false, user.selectedFiles)
	if err != nil {
		return err
	}

	// A previous attempt can leave an existing set that is still initializing.
	if created || user.selectedFiles != nil || !isIndexSetReady(indexSet) {
		if err := indexSet.AwaitReady(ctx, "ensure user index readiness"); err != nil {
			return err
		}
	}
	if err := indexSet.Err(); err != nil {
		return err
	}

	indexSet.MarkQueryReady()
	if !created && user.selectedFiles != nil {
		return indexSet.syncWithFiles(ctx, user.selectedFiles)
	}
	return nil
}

func loggerWithUserID(logger log.Logger, userID string) log.Logger {
	if userID == "" {
		return logger
	}

	return log.With(logger, "user-id", userID)
}
