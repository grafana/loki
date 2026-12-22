package downloads

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/compactor/deletion"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/util"
	"github.com/grafana/loki/v3/pkg/storage/config"
	indexstore "github.com/grafana/loki/v3/pkg/storage/stores/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/storage"
	"github.com/grafana/loki/v3/pkg/validation"
)

const (
	cacheCleanupInterval = time.Hour
	daySeconds           = int64(24 * time.Hour / time.Second)

	// sync trigger values, used as the "trigger" metric/log label.
	syncTriggerPeriodic = "periodic"
	syncTriggerManual   = "manual"
)

type Limits interface {
	AllByUserID() map[string]*validation.Limits
	DefaultLimits() *validation.Limits
	VolumeMaxSeries(userID string) int
}

// DropFilter selects tenant index sets to evict.
type DropFilter func(table string, tenants []string) ([]string, error)

// FileFilter selects the files to keep in a query-ready tenant index set.
type FileFilter func(table, tenant string, files []storage.IndexFile) ([]storage.IndexFile, error)

type tenantPreload struct {
	tenantID      string
	selectedFiles []storage.IndexFile // nil when no file filter is configured
}

type TableManager interface {
	Stop()
	ForEach(ctx context.Context, tableName, userID string, callback index.ForEachIndexCallback) error
	ForEachConcurrent(ctx context.Context, tableName, userID string, callback index.ForEachIndexCallback) error
	// TriggerSync starts a background sync (refreshing the list cache first) if
	// none is already in progress. It returns true if a new sync was started.
	TriggerSync() bool
	// SyncStatus reports the current/last sync status.
	SyncStatus() indexstore.SyncStatus
	EnsureQueryReadiness(ctx context.Context) error
}

type Config struct {
	CacheDir          string
	SyncInterval      time.Duration
	CacheTTL          time.Duration
	QueryReadyNumDays int
	// DownloadTimeout bounds how long an indexSet's Init may take to download
	// its files from object storage.
	DownloadTimeout time.Duration
	Limits          Limits
	// SkipInitialQueryReadiness skips preload during table manager construction.
	SkipInitialQueryReadiness bool
	// DropFilter selects preloaded tenant index sets to evict after readiness runs.
	DropFilter DropFilter
	// FileFilter is optional and applies during preload and sync.
	FileFilter FileFilter
}

type tableManager struct {
	cfg                Config
	openIndexFileFunc  index.OpenIndexFileFunc
	indexStorageClient storage.Client
	tableRangeToHandle config.TableRange

	tables    map[string]Table
	tablesMtx sync.RWMutex
	metrics   *metrics
	logger    log.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	queryReadinessMtx sync.Mutex

	// syncManager serializes periodic and on-demand index syncs and tracks their
	// status (see TriggerSync/SyncStatus).
	syncManager *syncManager
}

func NewTableManager(cfg Config, openIndexFileFunc index.OpenIndexFileFunc, indexStorageClient storage.Client,
	tableRangeToHandle config.TableRange, reg prometheus.Registerer, logger log.Logger) (TableManager, error) {
	if err := util.EnsureDirectory(cfg.CacheDir); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	tm := &tableManager{
		cfg:                cfg,
		openIndexFileFunc:  openIndexFileFunc,
		indexStorageClient: indexStorageClient,
		tableRangeToHandle: tableRangeToHandle,
		tables:             make(map[string]Table),
		metrics:            newMetrics(reg),
		logger:             logger,
		ctx:                ctx,
		cancel:             cancel,
	}

	// The sync work (refresh-on-manual + syncTables) stays on the table manager
	// since it touches the tables map, storage client, and metrics; the
	// syncManager owns the serialization, status tracking, and async triggering.
	tm.syncManager = newSyncManager(logger, func(ctx context.Context, trigger string) error {
		if tm.cfg.FileFilter != nil {
			// Preload applies a cached file selection. Serialize it with sync so
			// an older selection cannot overwrite a newer one.
			tm.queryReadinessMtx.Lock()
			defer tm.queryReadinessMtx.Unlock()
		}
		if trigger == syncTriggerManual {
			tm.refreshListCache(ctx)
		}
		return tm.syncTables(ctx, trigger)
	})

	// load the existing tables first.
	err := tm.loadLocalTables()
	if err != nil {
		// call Stop to close open file references.
		tm.Stop()
		return nil, err
	}

	if !cfg.SkipInitialQueryReadiness {
		err = tm.EnsureQueryReadiness(ctx)
		if err != nil {
			tm.Stop()
			return nil, err
		}
	}

	// Increment the WaitGroup counter here before starting the goroutine
	tm.wg.Add(1)
	go tm.loop()
	return tm, nil
}

func (tm *tableManager) loop() {
	defer tm.wg.Done()

	syncTicker := time.NewTicker(tm.cfg.SyncInterval)
	defer syncTicker.Stop()

	cacheCleanupTicker := time.NewTicker(cacheCleanupInterval)
	defer cacheCleanupTicker.Stop()

	for {
		select {
		case <-syncTicker.C:
			if err := tm.syncManager.RunPeriodic(tm.ctx); err != nil {
				level.Error(tm.logger).Log("msg", "error syncing local index files with storage", "err", err)
			}

			// we need to keep ensuring query readiness to download every days new table which would otherwise be downloaded only during queries.
			if err := tm.EnsureQueryReadiness(tm.ctx); err != nil {
				level.Error(tm.logger).Log("msg", "error ensuring query readiness of tables", "err", err)
			}
		case <-cacheCleanupTicker.C:
			err := tm.cleanupCache()
			if err != nil {
				level.Error(tm.logger).Log("msg", "error cleaning up expired tables", "err", err)
			}
		case <-tm.ctx.Done():
			return
		}
	}
}

// TriggerSync starts a background index sync if none is already in progress,
// returning true if a new sync was started. A manual sync refreshes the
// object-listing cache first so freshly shipped index files become visible
// immediately instead of after the cache TTL. The sync is bound to the table
// manager's lifecycle so Stop drains it.
func (tm *tableManager) TriggerSync() bool {
	return tm.syncManager.TriggerManual(tm.ctx)
}

// SyncStatus reports the current/last index sync status.
func (tm *tableManager) SyncStatus() indexstore.SyncStatus {
	return tm.syncManager.Status()
}

// refreshListCache forces the object-listing cache to be rebuilt so newly
// shipped index files in already-tracked tables become visible to the
// subsequent sync. It deliberately does not run query-readiness, so a brand-new
// table (e.g. a new day) is left for the periodic loop to pick up.
func (tm *tableManager) refreshListCache(ctx context.Context) {
	tm.indexStorageClient.RefreshIndexTableNamesCache(ctx)

	tm.tablesMtx.RLock()
	names := slices.Collect(maps.Keys(tm.tables))
	tm.tablesMtx.RUnlock()

	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		tm.indexStorageClient.RefreshIndexTableCache(ctx, name)
	}
}

func (tm *tableManager) Stop() {
	tm.cancel()
	tm.wg.Wait()
	tm.syncManager.Wait()
	// Wait for a query readiness run started from outside the loop, such as the
	// index gateway's preload, which the cancel above ends.
	tm.queryReadinessMtx.Lock()
	defer tm.queryReadinessMtx.Unlock()
	tm.tablesMtx.Lock()
	defer tm.tablesMtx.Unlock()

	for _, table := range tm.tables {
		table.Close()
	}
}

func (tm *tableManager) ForEachConcurrent(ctx context.Context, tableName, userID string, callback index.ForEachIndexCallback) error {
	table, err := tm.getOrCreateTable(tableName)
	if err != nil {
		return err
	}
	return table.ForEachConcurrent(ctx, userID, callback)
}

func (tm *tableManager) ForEach(ctx context.Context, tableName, userID string, callback index.ForEachIndexCallback) error {
	table, err := tm.getOrCreateTable(tableName)
	if err != nil {
		return err
	}
	return table.ForEach(ctx, userID, callback)
}

func (tm *tableManager) getOrCreateTable(tableName string) (Table, error) {
	if tm.ctx.Err() != nil {
		return nil, errors.New("table manager is stopping")
	}

	// if table is already there, use it.
	start := time.Now()
	tm.tablesMtx.RLock()
	table, ok := tm.tables[tableName]
	tm.tablesMtx.RUnlock()

	level.Info(tm.logger).Log("msg", "get or create table", "found", ok, "table", tableName, "wait_for_lock", time.Since(start))

	if !ok {
		tm.tablesMtx.Lock()
		defer tm.tablesMtx.Unlock()

		// check if some other competing goroutine got the lock before us and created the table, use it if so.
		table, ok = tm.tables[tableName]
		if !ok {
			// table not found, creating one.
			level.Info(tm.logger).Log("msg", "downloading all files for table", "table", tableName)

			tablePath := filepath.Join(tm.cfg.CacheDir, tableName)
			err := util.EnsureDirectory(tablePath)
			if err != nil {
				return nil, err
			}

			table = newTable(tableName, filepath.Join(tm.cfg.CacheDir, tableName), tm.indexStorageClient, tm.openIndexFileFunc, tm.metrics, tm.cfg.DownloadTimeout, tm.tableOptions())
			tm.tables[tableName] = table
		}
	}

	return table, nil
}

func (tm *tableManager) syncTables(ctx context.Context, trigger string) (err error) {
	tm.tablesMtx.RLock()
	tables := slices.Collect(maps.Keys(tm.tables))
	tm.tablesMtx.RUnlock()

	start := time.Now()

	defer func() {
		status := statusSuccess
		if err != nil {
			status = statusFailure
		}

		tm.metrics.tablesSyncOperationTotal.WithLabelValues(status, trigger).Inc()
		tm.metrics.tablesDownloadOperationDurationSeconds.WithLabelValues(trigger).Set(time.Since(start).Seconds())
	}()

	level.Info(tm.logger).Log("msg", "syncing tables")

	for _, name := range tables {
		if err := ctx.Err(); err != nil {
			return err
		}

		level.Debug(tm.logger).Log("msg", "syncing table", "table", name)
		start := time.Now()

		tm.tablesMtx.RLock()
		table, ok := tm.tables[name]
		tm.tablesMtx.RUnlock()

		if !ok {
			continue
		}

		tableErr := table.Sync(ctx)
		duration := time.Since(start).Seconds()
		if tableErr != nil {
			tm.metrics.tableSyncLatency.WithLabelValues(name, statusFailure, trigger).Observe(duration)
			if err == nil {
				err = errors.Wrapf(tableErr, "failed to sync table '%s'", name)
			}
			continue
		}
		tm.metrics.tableSyncLatency.WithLabelValues(name, statusSuccess, trigger).Observe(duration)
	}

	return err
}

func (tm *tableManager) cleanupCache() error {
	tm.tablesMtx.Lock()
	defer tm.tablesMtx.Unlock()

	level.Info(tm.logger).Log("msg", "cleaning tables cache")

	for name, table := range tm.tables {
		level.Debug(tm.logger).Log("msg", "cleaning up expired table", "table", name)
		isEmpty, err := table.DropUnusedIndex(tm.cfg.CacheTTL, time.Now())
		if err != nil {
			return errors.Wrapf(err, "failed to clean up expired table '%s'", name)
		}

		if isEmpty {
			delete(tm.tables, name)
		}
	}

	return nil
}

func (tm *tableManager) tableOptions() tableOptions {
	return tableOptions{fileFilter: tm.cfg.FileFilter}
}

// EnsureQueryReadiness implements TableManager. With Config.DropFilter, it
// evicts the query ready index sets this instance no longer owns. Stop
// cancels it and waits for it to return, and it does nothing once the table
// manager is stopped, so it never downloads into closed tables.
func (tm *tableManager) EnsureQueryReadiness(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(tm.ctx, cancel)()

	tm.queryReadinessMtx.Lock()
	defer tm.queryReadinessMtx.Unlock()
	if err := tm.ctx.Err(); err != nil {
		return err
	}
	err := tm.ensureQueryReadiness(ctx)
	// Evict even if loading failed: an error loading one table must not keep
	// every other table's no longer owned index sets in memory.
	if tm.cfg.DropFilter != nil {
		tm.dropNotOwned(ctx)
	}
	return err
}

// dropNotOwned evicts, in every table, the query ready user index sets that
// Config.DropFilter says this instance no longer owns. Errors are logged per
// table, and leave that table's index sets in place until the next run.
func (tm *tableManager) dropNotOwned(ctx context.Context) {
	tm.tablesMtx.RLock()
	names := slices.Collect(maps.Keys(tm.tables))
	tm.tablesMtx.RUnlock()

	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		tm.tablesMtx.RLock()
		table, ok := tm.tables[name]
		tm.tablesMtx.RUnlock()
		if !ok {
			continue
		}
		if err := table.DropNotOwned(ctx, tm.cfg.DropFilter); err != nil {
			level.Error(tm.logger).Log("msg", "failed to evict index sets no longer owned", "table", name, "err", err)
		}
	}
}

// ensureQueryReadiness compares tables required for being query ready with the tables we already have and downloads the missing ones.
func (tm *tableManager) ensureQueryReadiness(ctx context.Context) error {
	start := time.Now()
	distinctUsers := make(map[string]struct{})

	defer func() {
		ids := make([]string, 0, len(distinctUsers))
		for k := range distinctUsers {
			ids = append(ids, k)
		}
		level.Info(tm.logger).Log("msg", "query readiness setup completed", "duration", time.Since(start), "distinct_users_len", len(distinctUsers), "distinct_users", strings.Join(ids, ","))
	}()

	activeTableNumber := getActiveTableNumber()

	// find the largest query readiness number
	largestQueryReadinessNum := tm.cfg.QueryReadyNumDays
	if defaultLimits := tm.cfg.Limits.DefaultLimits(); defaultLimits.QueryReadyIndexNumDays > largestQueryReadinessNum {
		largestQueryReadinessNum = defaultLimits.QueryReadyIndexNumDays
	}

	queryReadinessNumByUserID := make(map[string]int)
	for userID, limits := range tm.cfg.Limits.AllByUserID() {
		if limits.QueryReadyIndexNumDays != 0 {
			queryReadinessNumByUserID[userID] = limits.QueryReadyIndexNumDays
			if limits.QueryReadyIndexNumDays > largestQueryReadinessNum {
				largestQueryReadinessNum = limits.QueryReadyIndexNumDays
			}
		}
	}

	// return early if no table has to be downloaded for query readiness
	if largestQueryReadinessNum == 0 {
		return nil
	}

	tm.indexStorageClient.RefreshIndexTableNamesCache(ctx)
	tables, err := tm.indexStorageClient.ListTables(ctx)
	if err != nil {
		return err
	}

	for _, tableName := range tables {
		if tableName == deletion.DeleteRequestsTableName {
			continue
		}

		if ok, err := tm.tableRangeToHandle.TableInRange(tableName); !ok {
			if err != nil {
				level.Error(tm.logger).Log("msg", "failed to run query readiness for table", "table-name", tableName, "err", err)
			} else {
				level.Debug(tm.logger).Log("msg", "skipping query readiness. table not in range", "table-name", tableName)
			}

			continue
		}

		tableNumber, err := config.ExtractTableNumberFromName(tableName)
		if err != nil {
			return fmt.Errorf("cannot extract table number from %s: %w", tableName, err)
		}

		// continue if the table is not within query readiness
		if activeTableNumber-tableNumber > int64(largestQueryReadinessNum) {
			continue
		}

		// list the users that have dedicated index files for this table
		operationStart := time.Now()
		_, usersWithIndex, err := tm.indexStorageClient.ListFiles(ctx, tableName, false)
		if err != nil {
			return err
		}
		listFilesDuration := time.Since(operationStart)

		// find the users whos index we need to keep ready for querying from this table
		usersToBeQueryReadyFor, err := tm.findUsersInTableForQueryReadiness(ctx, tableName, tableNumber, usersWithIndex, queryReadinessNumByUserID)
		if err != nil {
			return err
		}

		// continue if both user index and common index is not required to be downloaded for query readiness
		if len(usersToBeQueryReadyFor) == 0 && activeTableNumber-tableNumber > int64(tm.cfg.QueryReadyNumDays) {
			continue
		}

		operationStart = time.Now()
		table, err := tm.getOrCreateTable(tableName)
		if err != nil {
			return err
		}
		createTableDuration := time.Since(operationStart)

		users := make([]string, 0, len(usersToBeQueryReadyFor))
		for _, user := range usersToBeQueryReadyFor {
			users = append(users, user.tenantID)
			distinctUsers[user.tenantID] = struct{}{}
		}

		operationStart = time.Now()
		if err := table.EnsureQueryReadiness(ctx, usersToBeQueryReadyFor); err != nil {
			return err
		}
		ensureQueryReadinessDuration := time.Since(operationStart)

		level.Info(tm.logger).Log(
			"msg", "index pre-download for query readiness completed",
			"users_len", len(usersToBeQueryReadyFor),
			"users", strings.Join(users, ","),
			"query_readiness_duration", ensureQueryReadinessDuration,
			"table", tableName,
			"create_table_duration", createTableDuration,
			"list_files_duration", listFilesDuration,
		)
	}

	return nil
}

// findUsersInTableForQueryReadiness selects tenants and their files for preload.
func (tm *tableManager) findUsersInTableForQueryReadiness(ctx context.Context, tableName string, tableNumber int64, usersWithIndexInTable []string, queryReadinessNumByUserID map[string]int) ([]tenantPreload, error) {
	activeTableNumber := getActiveTableNumber()
	usersToBeQueryReadyFor := []tenantPreload{}

	for _, userID := range usersWithIndexInTable {
		// use the query readiness config for the user if it exists or use the default config
		queryReadyNumDays, ok := queryReadinessNumByUserID[userID]
		if !ok {
			queryReadyNumDays = tm.cfg.Limits.DefaultLimits().QueryReadyIndexNumDays
		}

		if queryReadyNumDays == 0 || activeTableNumber-tableNumber > int64(queryReadyNumDays) {
			continue
		}

		user := tenantPreload{tenantID: userID}
		if tm.cfg.FileFilter != nil {
			// Reuse the table listing cached by ListFiles above.
			files, err := tm.indexStorageClient.ListUserFiles(ctx, tableName, userID, false)
			if err != nil {
				return nil, err
			}
			user.selectedFiles, err = tm.cfg.FileFilter(tableName, userID, files)
			if err != nil {
				return nil, fmt.Errorf("filter index files of table %s for user %s: %w", tableName, userID, err)
			}
			if len(user.selectedFiles) == 0 {
				continue
			}
		}
		usersToBeQueryReadyFor = append(usersToBeQueryReadyFor, user)
	}
	return usersToBeQueryReadyFor, nil
}

// loadLocalTables loads tables present locally.
func (tm *tableManager) loadLocalTables() error {
	dirEntries, err := os.ReadDir(tm.cfg.CacheDir)
	if err != nil {
		return err
	}

	for _, entry := range dirEntries {
		if !entry.IsDir() {
			continue
		}

		if ok, err := tm.tableRangeToHandle.TableInRange(entry.Name()); !ok {
			if err != nil {
				level.Error(tm.logger).Log("msg", "failed to load table", "table-name", entry.Name(), "err", err)
			} else {
				level.Debug(tm.logger).Log("msg", "skip loading table as it is not in range", "table-name", entry.Name())
			}

			continue
		}

		level.Info(tm.logger).Log("msg", fmt.Sprintf("loading local table %s", entry.Name()))

		table, err := loadTable(entry.Name(), filepath.Join(tm.cfg.CacheDir, entry.Name()),
			tm.indexStorageClient, tm.openIndexFileFunc, tm.metrics, tm.cfg.DownloadTimeout, tm.tableOptions())
		if err != nil {
			return err
		}

		tm.tables[entry.Name()] = table
	}

	return nil
}

func getActiveTableNumber() int64 {
	return getTableNumberForTime(model.Now())
}

func getTableNumberForTime(t model.Time) int64 {
	return t.Unix() / daySeconds
}
