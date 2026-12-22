package downloads

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/concurrency"
	"go.uber.org/atomic"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/storage/chunk/client/util"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/storage"
	"github.com/grafana/loki/v3/pkg/util/spanlogger"
)

const (
	gzipExtension  = ".gz"
	maxSyncRetries = 1
)

var errIndexListCacheTooStale = fmt.Errorf("index list cache too stale")

// errIndexSetEvicted is returned to queries that reach an index set after it
// was evicted because this instance no longer owns it, so that the client
// retries another index gateway instead of getting no results.
var errIndexSetEvicted = errors.New("index set was evicted because this index gateway no longer owns it, retry another index gateway")

type IndexSet interface {
	Init(forQuerying bool, logger log.Logger) error
	Close()
	ForEach(ctx context.Context, callback index.ForEachIndexCallback) error
	ForEachConcurrent(ctx context.Context, callback index.ForEachIndexCallback) error
	DropAllDBs() error
	Err() error
	LastUsedAt() time.Time
	UpdateLastUsedAt()
	Sync(ctx context.Context) (err error)
	syncWithFiles(ctx context.Context, files []storage.IndexFile) error
	AwaitReady(ctx context.Context, reason string) error
	// QueryReady reports whether the index set is kept ready for queries, as
	// opposed to downloaded on demand or found on local disk at startup.
	QueryReady() bool
	// MarkQueryReady marks the set as kept ready for queries.
	MarkQueryReady()
	// Evict drops the index set like DropAllDBs, and makes queries that still
	// hold a reference to it fail rather than find it empty.
	Evict() error
}

type indexSetFileFilter func(files []storage.IndexFile) ([]storage.IndexFile, error)

// indexSet is a collection of multiple files created for a same table by various ingesters.
// All the public methods are concurrency safe and take care of mutexes to avoid any data race.
type indexSet struct {
	openIndexFileFunc index.OpenIndexFileFunc
	baseIndexSet      storage.IndexSet
	tableName, userID string
	cacheLocation     string
	logger            log.Logger
	maxConcurrent     int
	downloadTimeout   time.Duration
	fileFilter        indexSetFileFilter

	lastUsedAt time.Time
	index      map[string]index.Index
	indexMtx   *mtxWithReadiness
	err        error

	// A failed refresh can leave a ready index set missing files. Keep the
	// cached files for the next refresh, but surface the failure to readers.
	syncErr atomic.Error

	// queryReady records whether this set is kept ready for queries.
	queryReady atomic.Bool
	// evicted is set by Evict, under the write lock.
	evicted atomic.Bool

	// Set at construction so Close can cancel initialization before it starts.
	initCtx    context.Context
	cancelInit context.CancelFunc
}

func NewIndexSet(tableName, userID, cacheLocation string, baseIndexSet storage.IndexSet, openIndexFileFunc index.OpenIndexFileFunc, logger log.Logger, downloadTimeout time.Duration) (IndexSet, error) {
	return newIndexSet(tableName, userID, cacheLocation, baseIndexSet, openIndexFileFunc, logger, downloadTimeout, false)
}

// newIndexSet is NewIndexSet for an index set that is kept ready for queries
// from the start when queryReady is set.
func newIndexSet(tableName, userID, cacheLocation string, baseIndexSet storage.IndexSet, openIndexFileFunc index.OpenIndexFileFunc, logger log.Logger, downloadTimeout time.Duration, queryReady bool) (*indexSet, error) {
	if baseIndexSet.IsUserBasedIndexSet() && userID == "" {
		return nil, fmt.Errorf("userID must not be empty")
	} else if !baseIndexSet.IsUserBasedIndexSet() && userID != "" {
		return nil, fmt.Errorf("userID must be empty")
	}

	err := util.EnsureDirectory(cacheLocation)
	if err != nil {
		return nil, err
	}

	maxConcurrent := max(runtime.GOMAXPROCS(0)/2, 1)

	initCtx, cancelInit := context.WithCancel(context.Background())
	is := indexSet{
		openIndexFileFunc: openIndexFileFunc,
		baseIndexSet:      baseIndexSet,
		tableName:         tableName,
		userID:            userID,
		cacheLocation:     cacheLocation,
		logger:            logger,
		maxConcurrent:     maxConcurrent,
		downloadTimeout:   downloadTimeout,
		lastUsedAt:        time.Now(),
		index:             map[string]index.Index{},
		indexMtx:          newMtxWithReadiness(),
		initCtx:           initCtx,
		cancelInit:        cancelInit,
	}
	is.queryReady.Store(queryReady)

	return &is, nil
}

// Init downloads all the db files for the table from object storage.
func (t *indexSet) Init(forQuerying bool, logger log.Logger) error {
	return t.initWithFiles(forQuerying, logger, nil)
}

func (t *indexSet) initWithFiles(forQuerying bool, logger log.Logger, files []storage.IndexFile) (err error) {
	// Using background context to avoid cancellation of download when request times out.
	// We would anyways need the files for serving next requests.
	ctx, cancel := context.WithTimeout(t.initCtx, t.downloadTimeout)

	defer func() {
		if err != nil {
			level.Error(logger).Log("msg", "failed to initialize table, cleaning it up", "table", t.tableName, "err", err)
			t.err = err

			// cleaning up files due to error to avoid returning invalid results.
			for fileName := range t.index {
				if err := t.cleanupDB(fileName); err != nil {
					level.Error(logger).Log("msg", "failed to cleanup partially downloaded file", "filename", fileName, "err", err)
				}
			}
		}
		t.indexMtx.markReady()
		t.cancelInit()
		cancel()
	}()

	dirEntries, err := os.ReadDir(t.cacheLocation)
	if err != nil {
		return err
	}

	// open all the locally present files first to avoid downloading them again during sync operation below.
	for _, entry := range dirEntries {
		if entry.IsDir() {
			continue
		}

		fullPath := filepath.Join(t.cacheLocation, entry.Name())
		// if we fail to open an index file, lets skip it and let sync operation re-download the file from storage.
		idx, err := t.openIndexFileFunc(fullPath)
		if err != nil {
			level.Error(logger).Log("msg", "failed to open existing index file, removing and continuing to let the sync operation catch up", "path", fullPath, "err", err)
			// Sometimes files get corrupted when the process gets killed in the middle of a download operation which can cause problems in reading the file.
			// Implementation of openIndexFileFunc should take care of gracefully handling corrupted files.
			// Let us just remove the file and let the sync operation re-download it.
			if err := os.Remove(fullPath); err != nil {
				level.Error(logger).Log("msg", "failed to remove index file which failed to open", "path", fullPath)
			}
			continue
		}

		t.index[entry.Name()] = idx
	}

	level.Debug(logger).Log("msg", "opened local files, now starting sync operation", "count", len(t.index))

	// sync the table to get new files and remove the deleted ones from storage.
	err = t.syncWithRetry(ctx, false, forQuerying, files)
	if err != nil {
		return
	}

	level.Debug(logger).Log("msg", "finished syncing files")

	return
}

// Close Closes references to all the index.
func (t *indexSet) Close() {
	// stop the initialization if it is still ongoing.
	t.cancelInit()

	err := t.indexMtx.lock(context.Background())
	if err != nil {
		level.Error(t.logger).Log("msg", "failed to acquire lock for closing index", "err", err)
		return
	}
	defer t.indexMtx.unlock()

	for name, db := range t.index {
		if err := db.Close(); err != nil {
			level.Error(t.logger).Log("msg", fmt.Sprintf("failed to close file %s", name), "err", err)
		}
	}

	t.index = map[string]index.Index{}
}

func (t *indexSet) ForEach(ctx context.Context, callback index.ForEachIndexCallback) error {
	if err := t.indexMtx.rLock(ctx); err != nil {
		return err
	}
	defer t.indexMtx.rUnlock()

	if t.err != nil {
		return t.err
	}
	if t.evicted.Load() {
		return errIndexSetEvicted
	}
	if err := t.syncErr.Load(); err != nil {
		return err
	}

	logger := spanlogger.FromContext(ctx, t.logger)
	level.Debug(logger).Log("index-files-count", len(t.index))

	for _, idx := range t.index {
		if err := callback(t.userID == "", idx); err != nil {
			return err
		}
	}

	return nil
}

func (t *indexSet) ForEachConcurrent(ctx context.Context, callback index.ForEachIndexCallback) error {

	if err := t.indexMtx.rLock(ctx); err != nil {
		return err
	}
	defer t.indexMtx.rUnlock()

	if t.err != nil {
		return t.err
	}
	if t.evicted.Load() {
		return errIndexSetEvicted
	}
	if err := t.syncErr.Load(); err != nil {
		return err
	}

	logger := spanlogger.FromContext(ctx, t.logger)
	level.Debug(logger).Log("index-files-count", len(t.index))

	if len(t.index) == 0 {
		return nil
	}

	// shortcut; if there's only one index, there's no need for bounded concurrency
	if len(t.index) == 1 {
		for i := range t.index {
			idx := t.index[i]
			return callback(t.userID == "", idx)
		}
	}

	//nolint:ineffassign,staticcheck
	g, ctx := errgroup.WithContext(ctx)
	if t.maxConcurrent == 0 {
		panic("maxConcurrent cannot be 0, indexSet is being initialized without setting maxConcurrent")
	}
	g.SetLimit(t.maxConcurrent)

	for i := range t.index {
		idx := t.index[i]
		g.Go(func() error {
			return callback(t.userID == "", idx)
		})
	}
	return g.Wait()
}

// DropAllDBs closes reference to all the open index and removes the local files.
// The common index set lives in the table directory, which also holds the directories of the
// user index sets. For it, only its own files are removed, and the directory itself only once
// it is empty, so that dropping a broken common index set does not delete the files of healthy
// user index sets.
func (t *indexSet) DropAllDBs() error {
	err := t.indexMtx.lock(context.Background())
	if err != nil {
		return err
	}
	defer t.indexMtx.unlock()

	for fileName := range t.index {
		if err := t.cleanupDB(fileName); err != nil {
			return err
		}
	}

	if t.userID != "" {
		return os.RemoveAll(t.cacheLocation)
	}
	return removeFilesAndEmptyDir(t.cacheLocation)
}

// removeFilesAndEmptyDir removes the files in dir, then dir itself if no subdirectory is left.
// Subdirectories belong to user index sets and are kept.
func removeFilesAndEmptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	hasSubDirs := false
	for _, entry := range entries {
		if entry.IsDir() {
			hasSubDirs = true
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}

	if hasSubDirs {
		return nil
	}
	return os.Remove(dir)
}

// Evict implements IndexSet.
func (t *indexSet) Evict() error {
	err := t.indexMtx.lock(context.Background())
	if err != nil {
		return err
	}
	defer t.indexMtx.unlock()

	// Keep going on errors: the table forgets the set even if Evict fails.
	t.evicted.Store(true)
	var errs []error
	for fileName := range t.index {
		errs = append(errs, t.cleanupDB(fileName))
	}
	errs = append(errs, os.RemoveAll(t.cacheLocation))
	return errors.Join(errs...)
}

// QueryReady implements IndexSet.
func (t *indexSet) QueryReady() bool { return t.queryReady.Load() }

// MarkQueryReady implements IndexSet.
func (t *indexSet) MarkQueryReady() { t.queryReady.Store(true) }

// Err returns the err which is usually set when there was any issue in Init.
func (t *indexSet) Err() error {
	return t.err
}

// LastUsedAt returns the time at which table was last used for querying.
func (t *indexSet) LastUsedAt() time.Time {
	return t.lastUsedAt
}

func (t *indexSet) UpdateLastUsedAt() {
	t.lastUsedAt = time.Now()
}

// cleanupDB closes and removes the local file.
func (t *indexSet) cleanupDB(fileName string) error {
	df, ok := t.index[fileName]
	if !ok {
		return fmt.Errorf("file %s not found in files collection for cleaning up", fileName)
	}

	filePath := df.Path()

	if err := df.Close(); err != nil {
		return err
	}

	delete(t.index, fileName)

	return os.Remove(filePath)
}

func (t *indexSet) Sync(ctx context.Context) error {
	return t.syncWithFiles(ctx, nil)
}

// syncWithFiles uses the preload selection when present.
func (t *indexSet) syncWithFiles(ctx context.Context, files []storage.IndexFile) error {
	if !t.indexMtx.isReady() {
		level.Info(t.logger).Log("msg", "skip sync since the index set is not ready")
		return nil
	}
	if t.evicted.Load() {
		return nil
	}

	if err := t.syncWithRetry(ctx, true, false, files); err != nil {
		t.syncErr.Store(fmt.Errorf("index set %q for table %q failed to sync: %w", t.userID, t.tableName, err))
		return err
	}
	t.syncErr.Store(nil)
	return nil
}

// syncWithRetry runs a sync with upto maxSyncRetries on failure
func (t *indexSet) syncWithRetry(ctx context.Context, lock, bypassListCache bool, files []storage.IndexFile) error {
	var err error
	for i := 0; i <= maxSyncRetries; i++ {
		err = t.sync(ctx, lock, bypassListCache, files)
		// An eviction during the sync removes the files it works on, so its
		// failure is expected and the set is gone anyway.
		if err == nil || t.evicted.Load() {
			return nil
		}

		if errors.Is(err, errIndexListCacheTooStale) && i < maxSyncRetries {
			level.Info(t.logger).Log("msg", "we have hit stale list cache, refreshing it before retrying")
			t.baseIndexSet.RefreshIndexTableCache(ctx, t.tableName)
			files = nil
		}

		level.Error(t.logger).Log("msg", "sync failed, retrying it", "err", err)
	}

	return err
}

// sync downloads updated and new files from the storage relevant for the table and removes the deleted ones
func (t *indexSet) sync(ctx context.Context, lock, bypassListCache bool, files []storage.IndexFile) (err error) {
	level.Debug(t.logger).Log("msg", "syncing files for table", "table", t.tableName)

	if files == nil {
		files, err = t.listFiles(ctx, bypassListCache)
		if err != nil {
			return err
		}
	}
	toDownload, toDelete, err := t.checkStorageForUpdates(ctx, lock, files)
	if err != nil {
		return err
	}

	level.Debug(t.logger).Log("msg", "computed storage updates for table", "table", t.tableName, "to_download", toDownload, "to_delete", toDelete)

	if len(toDownload) == 0 && len(toDelete) == 0 {
		// nothing to be done, return early without acquiring a lock
		return nil
	}

	downloadedFiles, err := t.doConcurrentDownload(ctx, toDownload)
	if err != nil {
		return err
	}

	// if we did not bypass list cache and skipped downloading all the new files due to them being removed by compaction,
	// it means the cache is not valid anymore since compaction would have happened after last index list cache refresh.
	// Let us return error to ask the caller to re-run the sync after the list cache refresh.
	if !bypassListCache && len(downloadedFiles) == 0 && len(toDownload) > 0 {
		level.Error(t.logger).Log("msg", "we skipped downloading all the new files, possibly removed by compaction", "files", fmt.Sprint(toDownload))
		return errIndexListCacheTooStale
	}

	// Index files are immutable, so opening them does not require the write lock.
	// Keep ownership here until all opens and lock acquisition have succeeded.
	openedIndexes := make(map[string]index.Index, len(downloadedFiles))
	defer func() {
		for fileName, idx := range openedIndexes {
			if closeErr := idx.Close(); closeErr != nil {
				level.Error(t.logger).Log("msg", "failed to close uncommitted index", "file", fileName, "err", closeErr)
			}
		}
	}()

	for _, fileName := range downloadedFiles {
		filePath := filepath.Join(t.cacheLocation, fileName)
		idx, err := t.openIndexFileFunc(filePath)
		if err != nil {
			return err
		}
		openedIndexes[fileName] = idx
	}

	if lock {
		err = t.indexMtx.lock(ctx)
		if err != nil {
			return err
		}
		defer t.indexMtx.unlock()

		// Evicted while downloading: the deferred cleanup closes what was
		// opened instead of adding it to a set nothing will close.
		if t.evicted.Load() {
			return nil
		}
	}

	for fileName, idx := range openedIndexes {
		t.index[fileName] = idx
	}
	// remove ownership so files aren't closed prematurely
	openedIndexes = nil

	for _, db := range toDelete {
		err := t.cleanupDB(db)
		if err != nil {
			return err
		}
	}

	return nil
}

func (t *indexSet) listFiles(ctx context.Context, bypassListCache bool) ([]storage.IndexFile, error) {
	files, err := t.baseIndexSet.ListFiles(ctx, t.tableName, t.userID, bypassListCache)
	if err != nil {
		return nil, err
	}

	// On-demand queries can need any file.
	if t.fileFilter != nil && t.queryReady.Load() {
		files, err = t.fileFilter(files)
		if err != nil {
			return nil, fmt.Errorf("filter index files of table %s for user %s: %w", t.tableName, t.userID, err)
		}
	}
	return files, nil
}

// checkStorageForUpdates compares selected storage files with local indexes.
func (t *indexSet) checkStorageForUpdates(ctx context.Context, lock bool, files []storage.IndexFile) (toDownload []storage.IndexFile, toDelete []string, err error) {
	listedDBs := make(map[string]struct{}, len(files))

	if lock {
		err = t.indexMtx.rLock(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer t.indexMtx.rUnlock()
	}

	for _, file := range files {
		normalized := strings.TrimSuffix(file.Name, gzipExtension)
		listedDBs[normalized] = struct{}{}

		// Checking whether file was already downloaded, if not, download it.
		// We do not ever upload files in the object store with the same name but different contents so we do not consider downloading modified files again.
		_, ok := t.index[normalized]
		if !ok {
			toDownload = append(toDownload, file)
		}
	}

	for db := range t.index {
		if _, isOK := listedDBs[db]; !isOK {
			toDelete = append(toDelete, db)
		}
	}

	return
}

func (t *indexSet) AwaitReady(ctx context.Context, reason string) error {
	start := time.Now()
	err := t.indexMtx.awaitReady(ctx)
	level.Info(t.logger).Log(
		"msg", "waited for index set to become ready",
		"reason", reason,
		"table", t.tableName,
		"user", t.userID,
		"wait_time", time.Since(start),
		"err", err,
	)
	return err
}

func (t *indexSet) downloadFileFromStorage(ctx context.Context, fileName, folderPathForTable string) (string, error) {
	decompress := storage.IsCompressedFile(fileName)
	dst := filepath.Join(folderPathForTable, fileName)
	if decompress {
		dst = strings.TrimSuffix(dst, gzipExtension)
	}
	return filepath.Base(dst), storage.DownloadFileFromStorage(
		dst,
		decompress,
		true,
		storage.LoggerWithFilename(t.logger, fileName),
		func() (io.ReadCloser, error) {
			return t.baseIndexSet.GetFile(ctx, t.tableName, t.userID, fileName)
		},
	)
}

// doConcurrentDownload downloads objects(files) concurrently. It ignores only missing file errors caused by removal of file by compaction.
// It returns the names of the files downloaded successfully and leaves it upto the caller to open those files.
func (t *indexSet) doConcurrentDownload(ctx context.Context, files []storage.IndexFile) ([]string, error) {
	downloadedFiles := make([]string, 0, len(files))
	downloadedFilesMtx := sync.Mutex{}

	err := concurrency.ForEachJob(ctx, len(files), maxDownloadConcurrency, func(ctx context.Context, idx int) error {
		fileName, err := t.downloadFileFromStorage(ctx, files[idx].Name, t.cacheLocation)
		if err != nil {
			if t.baseIndexSet.IsFileNotFoundErr(err) {
				level.Info(t.logger).Log("msg", "ignoring missing file, possibly removed during compaction", "file", fileName)
				return nil
			}
			return err
		}

		downloadedFilesMtx.Lock()
		downloadedFiles = append(downloadedFiles, fileName)
		downloadedFilesMtx.Unlock()

		return nil
	})
	if err != nil {
		return nil, err
	}

	return downloadedFiles, nil
}
