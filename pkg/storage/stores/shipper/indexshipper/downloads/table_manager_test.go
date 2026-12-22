package downloads

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/storage"
	"github.com/grafana/loki/v3/pkg/validation"
)

const (
	objectsStorageDirName = "objects"
	cacheDirName          = "cache"
	indexTablePrefix      = "table_"
	indexTablePeriod      = 24 * time.Hour
)

func buildTestStorageClient(t *testing.T, path string) storage.Client {
	objectStoragePath := filepath.Join(path, objectsStorageDirName)
	fsObjectClient, err := local.NewFSObjectClient(local.FSConfig{Directory: objectStoragePath})
	require.NoError(t, err)

	return storage.NewIndexStorageClient(fsObjectClient, "")
}

type stopFunc func()

func buildTestTableManager(t *testing.T, path string, tableRangeToHandle *config.TableRange) (*tableManager, stopFunc) {
	indexStorageClient := buildTestStorageClient(t, path)
	cachePath := filepath.Join(path, cacheDirName)

	cfg := Config{
		CacheDir:        cachePath,
		SyncInterval:    time.Hour,
		CacheTTL:        time.Hour,
		DownloadTimeout: 5 * time.Minute,
		Limits:          &mockLimits{},
	}

	if tableRangeToHandle == nil {
		tableRangeToHandle = &config.TableRange{
			Start: 0,
			End:   math.MaxInt64,
			PeriodConfig: &config.PeriodConfig{
				IndexTables: config.IndexPeriodicTableConfig{
					PeriodicTableConfig: config.PeriodicTableConfig{
						Prefix: indexTablePrefix,
						Period: indexTablePeriod,
					}},
			},
		}
	}
	tblManager, err := NewTableManager(cfg, func(s string) (index.Index, error) {
		return openMockIndexFile(t, s), nil
	}, indexStorageClient, *tableRangeToHandle, nil, log.NewNopLogger())
	require.NoError(t, err)

	return tblManager.(*tableManager), func() {
		tblManager.Stop()
	}
}

func TestTableManager_ForEach(t *testing.T) {
	tempDir := t.TempDir()
	objectStoragePath := filepath.Join(tempDir, objectsStorageDirName)

	tables := []string{"table1", "table2"}
	users := []string{"", "user1"}
	for _, tableName := range tables {
		for _, userID := range users {
			setupIndexesAtPath(t, userID, filepath.Join(objectStoragePath, tableName, userID), 1, 5)
		}
	}

	tableManager, stopFunc := buildTestTableManager(t, tempDir, nil)
	defer stopFunc()

	for _, tableName := range tables {
		for i, userID := range []string{"user1", "common-index-user"} {
			expectedIndexes := buildListOfExpectedIndexes("", 1, 5)
			if i == 0 {
				expectedIndexes = append(expectedIndexes, buildListOfExpectedIndexes(userID, 1, 5)...)
			}
			verifyIndexForEach(t, expectedIndexes, func(callbackFunc index.ForEachIndexCallback) error {
				return tableManager.ForEach(context.Background(), tableName, userID, callbackFunc)
			})
		}
	}
}

func TestTableManager_QueriesAfterIndexSync(t *testing.T) {
	const affectedTable, otherTable = "table1", "table2"
	const affectedUser, otherUser = "user1", "user2"
	targets := []struct{ table, user string }{
		{affectedTable, affectedUser},
		{affectedTable, otherUser},
		{otherTable, affectedUser},
	}

	setup := func(t *testing.T) *tableManager {
		t.Helper()
		dir := t.TempDir()
		tm, stop := buildTestTableManager(t, dir, nil)
		t.Cleanup(stop)

		for _, target := range targets {
			storagePath := filepath.Join(dir, objectsStorageDirName, target.table, target.user)
			setupIndexesAtPath(t, target.user, storagePath, 0, 1)
			verifyIndexForEach(t, buildListOfExpectedIndexes(target.user, 0, 1), func(callback index.ForEachIndexCallback) error {
				return tm.ForEachConcurrent(t.Context(), target.table, target.user, callback)
			})
			setupIndexesAtPath(t, target.user, storagePath, 1, 2)
		}
		tm.refreshListCache(t.Context())
		return tm
	}

	verifyBothFiles := func(t *testing.T, tm *tableManager, tableName, userID string) {
		t.Helper()
		verifyIndexForEach(t, buildListOfExpectedIndexes(userID, 0, 2), func(callback index.ForEachIndexCallback) error {
			return tm.ForEach(t.Context(), tableName, userID, callback)
		})
	}

	t.Run("successful sync exposes all files", func(t *testing.T) {
		tm := setup(t)
		require.NoError(t, tm.syncTables(t.Context(), syncTriggerPeriodic))

		for _, target := range targets {
			verifyBothFiles(t, tm, target.table, target.user)
		}
	})

	t.Run("failed sync blocks affected queries until recovery", func(t *testing.T) {
		ctx := t.Context()
		tm := setup(t)
		affectedSet := tm.tables[affectedTable].(*table).indexSets[affectedUser].(*indexSet)
		objectStorage := affectedSet.baseIndexSet
		affectedSet.baseIndexSet = failIndexDownload{IndexSet: objectStorage, err: syscall.ENOSPC}
		require.ErrorIs(t, tm.syncTables(ctx, syncTriggerPeriodic), syscall.ENOSPC)

		for _, query := range []func(context.Context, string, string, index.ForEachIndexCallback) error{tm.ForEach, tm.ForEachConcurrent} {
			err := query(ctx, affectedTable, affectedUser, func(_ bool, _ index.Index) error {
				t.Error("query read an index set after its sync failed")
				return nil
			})
			require.ErrorIs(t, err, syscall.ENOSPC)
		}

		verifyBothFiles(t, tm, affectedTable, otherUser)
		verifyBothFiles(t, tm, otherTable, affectedUser)

		affectedSet.baseIndexSet = objectStorage
		require.NoError(t, tm.syncTables(ctx, syncTriggerPeriodic))
		verifyBothFiles(t, tm, affectedTable, affectedUser)
	})
}

type failIndexDownload struct {
	storage.IndexSet
	err error
}

func (s failIndexDownload) GetFile(context.Context, string, string, string) (io.ReadCloser, error) {
	return io.NopCloser(iotest.ErrReader(s.err)), nil
}

func TestTableManager_cleanupCache(t *testing.T) {
	tempDir := t.TempDir()

	tableManager, stopFunc := buildTestTableManager(t, tempDir, nil)
	defer stopFunc()

	// one table that would expire and other one won't
	expiredTableName := "expired-table"
	nonExpiredTableName := "non-expired-table"

	tableManager.tables[expiredTableName] = &mockTable{}
	tableManager.tables[nonExpiredTableName] = &mockTable{}

	// call cleanupCache and verify that no tables are cleaned up because they are not yet expired.
	require.NoError(t, tableManager.cleanupCache())
	require.Len(t, tableManager.tables, 2)

	// set the flag for expiredTable to expire.
	tableManager.tables[expiredTableName].(*mockTable).tableExpired = true

	// call the cleanupCache and verify that we still have nonExpiredTable and expiredTable is gone.
	require.NoError(t, tableManager.cleanupCache())
	require.Len(t, tableManager.tables, 1)

	_, ok := tableManager.tables[expiredTableName]
	require.False(t, ok)

	_, ok = tableManager.tables[nonExpiredTableName]
	require.True(t, ok)
}

func TestTableManager_ensureQueryReadiness(t *testing.T) {
	mockIndexStorageClient := &mockIndexStorageClient{
		userIndexesInTables: map[string][]string{},
	}

	cfg := Config{
		SyncInterval:    time.Hour,
		CacheTTL:        time.Hour,
		DownloadTimeout: 5 * time.Minute,
	}

	tableManager := &tableManager{
		cfg:                cfg,
		indexStorageClient: mockIndexStorageClient,
		tables:             make(map[string]Table),
		tableRangeToHandle: config.TableRange{
			Start: 0, End: math.MaxInt64, PeriodConfig: &config.PeriodConfig{},
		},
		ctx:    context.Background(),
		cancel: func() {},
		logger: log.NewNopLogger(),
	}

	// setup 10 tables with 5 latest tables having user index for user1 and user2
	for i := 0; i < 10; i++ {
		tableName := buildTableName(i)
		tableManager.tables[tableName] = &mockTable{}
		mockIndexStorageClient.tablesInStorage = append(mockIndexStorageClient.tablesInStorage, tableName)
		if i < 5 {
			mockIndexStorageClient.userIndexesInTables[tableName] = []string{"user1", "user2"}
		}
	}

	// function for resetting state of mockTables
	resetTables := func() {
		for _, table := range tableManager.tables {
			table.(*mockTable).queryReadinessDoneForUsers = nil
		}
	}

	for _, tc := range []struct {
		name                 string
		queryReadyNumDaysCfg int
		queryReadinessLimits mockLimits
		tableRangeToHandle   *config.TableRange
		fileFilter           FileFilter

		expectedQueryReadinessDoneForUsers map[string][]string
	}{
		// includes whole table range
		{
			name:                 "no query readiness configured",
			queryReadinessLimits: mockLimits{},
		},
		{
			name:                 "common index: 5 days",
			queryReadyNumDaysCfg: 5,
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {},
				buildTableName(1): {},
				buildTableName(2): {},
				buildTableName(3): {},
				buildTableName(4): {},
				buildTableName(5): {}, // NOTE: we include an extra table since we are counting days back from current point in time
			},
		},
		{
			name:                 "common index: 20 days",
			queryReadyNumDaysCfg: 20,
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {},
				buildTableName(1): {},
				buildTableName(2): {},
				buildTableName(3): {},
				buildTableName(4): {},
				buildTableName(5): {},
				buildTableName(6): {},
				buildTableName(7): {},
				buildTableName(8): {},
				buildTableName(9): {},
			},
		},
		{
			name: "user index default: 2 days",
			queryReadinessLimits: mockLimits{
				queryReadyIndexNumDaysDefault: 2,
			},
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {"user1", "user2"},
				buildTableName(1): {"user1", "user2"},
				buildTableName(2): {"user1", "user2"},
			},
		},
		{
			name: "common index: 5 days, user index default: 2 days",
			queryReadinessLimits: mockLimits{
				queryReadyIndexNumDaysDefault: 2,
			},
			queryReadyNumDaysCfg: 5,
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {"user1", "user2"},
				buildTableName(1): {"user1", "user2"},
				buildTableName(2): {"user1", "user2"},
				buildTableName(3): {},
				buildTableName(4): {},
				buildTableName(5): {},
			},
		},
		{
			name: "user1: 2 days",
			queryReadinessLimits: mockLimits{
				queryReadyIndexNumDaysByUser: map[string]int{"user1": 2},
			},
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {"user1"},
				buildTableName(1): {"user1"},
				buildTableName(2): {"user1"},
			},
		},
		{
			name: "user1: 2 days, user2: 20 days",
			queryReadinessLimits: mockLimits{
				queryReadyIndexNumDaysByUser: map[string]int{"user1": 2, "user2": 20},
			},
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {"user1", "user2"},
				buildTableName(1): {"user1", "user2"},
				buildTableName(2): {"user1", "user2"},
				buildTableName(3): {"user2"},
				buildTableName(4): {"user2"},
			},
		},
		{
			name: "user index default: 3 days, user1: 2 days",
			queryReadinessLimits: mockLimits{
				queryReadyIndexNumDaysDefault: 3,
				queryReadyIndexNumDaysByUser:  map[string]int{"user1": 2},
			},
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {"user1", "user2"},
				buildTableName(1): {"user1", "user2"},
				buildTableName(2): {"user1", "user2"},
				buildTableName(3): {"user2"},
			},
		},
		{
			name: "file filter by table, user index default: 2 days",
			queryReadinessLimits: mockLimits{
				queryReadyIndexNumDaysDefault: 2,
			},
			// user1 owns its index in tables 0 and 2, user2 in table 1.
			fileFilter: func(table, tenant string, files []storage.IndexFile) ([]storage.IndexFile, error) {
				owner := map[string]string{
					buildTableName(0): "user1",
					buildTableName(1): "user2",
					buildTableName(2): "user1",
				}[table]
				if tenant == owner {
					return files, nil
				}
				return nil, nil
			},
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {"user1"},
				buildTableName(1): {"user2"},
				buildTableName(2): {"user1"},
			},
		},
		{
			name: "file filter selects nothing, common index: 1 day, user index default: 2 days",
			queryReadinessLimits: mockLimits{
				queryReadyIndexNumDaysDefault: 2,
			},
			queryReadyNumDaysCfg: 1,
			fileFilter: func(_, _ string, _ []storage.IndexFile) ([]storage.IndexFile, error) {
				return nil, nil
			},
			// the common index is still kept query ready.
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(0): {},
				buildTableName(1): {},
			},
		},
		// includes limited table range
		{
			name:                 "common index: 20 days",
			queryReadyNumDaysCfg: 20,
			tableRangeToHandle: &config.TableRange{
				End:   buildTableNumber(5),
				Start: buildTableNumber(9),
				PeriodConfig: &config.PeriodConfig{
					IndexTables: config.IndexPeriodicTableConfig{
						PeriodicTableConfig: config.PeriodicTableConfig{
							Prefix: indexTablePrefix,
							Period: indexTablePeriod,
						}},
				},
			},
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(5): {},
				buildTableName(6): {},
				buildTableName(7): {},
				buildTableName(8): {},
				buildTableName(9): {},
			},
		},
		{
			name: "common index: 5 days, user index default: 2 days",
			queryReadinessLimits: mockLimits{
				queryReadyIndexNumDaysDefault: 2,
			},
			queryReadyNumDaysCfg: 5,
			tableRangeToHandle: &config.TableRange{
				End:   buildTableNumber(2),
				Start: buildTableNumber(4),
				PeriodConfig: &config.PeriodConfig{
					IndexTables: config.IndexPeriodicTableConfig{
						PeriodicTableConfig: config.PeriodicTableConfig{
							Prefix: indexTablePrefix,
							Period: indexTablePeriod,
						}},
				},
			},
			expectedQueryReadinessDoneForUsers: map[string][]string{
				buildTableName(2): {"user1", "user2"},
				buildTableName(3): {},
				buildTableName(4): {},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetTables()
			tableManager.cfg.QueryReadyNumDays = tc.queryReadyNumDaysCfg
			tableManager.cfg.Limits = &tc.queryReadinessLimits
			tableManager.cfg.FileFilter = tc.fileFilter
			if tc.tableRangeToHandle == nil {
				tableManager.tableRangeToHandle = config.TableRange{
					Start: 0, End: math.MaxInt64, PeriodConfig: &config.PeriodConfig{
						IndexTables: config.IndexPeriodicTableConfig{
							PeriodicTableConfig: config.PeriodicTableConfig{
								Prefix: indexTablePrefix,
								Period: indexTablePeriod,
							}},
					},
				}
			} else {
				tableManager.tableRangeToHandle = *tc.tableRangeToHandle
			}
			require.NoError(t, tableManager.ensureQueryReadiness(context.Background()))

			for name, table := range tableManager.tables {
				require.Equal(t, tc.expectedQueryReadinessDoneForUsers[name], table.(*mockTable).queryReadinessDoneForUsers, "table: %s", name)
			}
		})
	}
}

func TestTableManager_loadTables(t *testing.T) {
	tempDir := t.TempDir()
	objectStoragePath := filepath.Join(tempDir, objectsStorageDirName)
	cachePath := filepath.Join(tempDir, cacheDirName)

	var tables []string
	for i := 0; i < 10; i++ {
		tables = append(tables, buildTableName(i))
	}
	users := []string{"", "user1"}
	for _, tableName := range tables {
		for _, userID := range users {
			setupIndexesAtPath(t, userID, filepath.Join(objectStoragePath, tableName, userID), 1, 5)
			setupIndexesAtPath(t, userID, filepath.Join(cachePath, tableName, userID), 1, 5)
		}
	}

	verifyTables := func(tableManager *tableManager, tables []string) {
		for _, tableName := range tables {
			for i, userID := range []string{"user1", "common-index-user"} {
				expectedIndexes := buildListOfExpectedIndexes("", 1, 5)
				if i == 0 {
					expectedIndexes = append(expectedIndexes, buildListOfExpectedIndexes(userID, 1, 5)...)
				}
				verifyIndexForEach(t, expectedIndexes, func(callbackFunc index.ForEachIndexCallback) error {
					return tableManager.ForEach(context.Background(), tableName, userID, callbackFunc)
				})
			}
		}
	}

	tableManager, stopFunc := buildTestTableManager(t, tempDir, nil)
	require.Equal(t, len(tables), len(tableManager.tables))
	verifyTables(tableManager, tables)

	stopFunc()

	tableManager, stopFunc = buildTestTableManager(t, tempDir, &config.TableRange{
		End:   buildTableNumber(4),
		Start: buildTableNumber(8),
		PeriodConfig: &config.PeriodConfig{
			IndexTables: config.IndexPeriodicTableConfig{
				PeriodicTableConfig: config.PeriodicTableConfig{
					Prefix: indexTablePrefix,
					Period: indexTablePeriod,
				}},
		},
	},
	)
	defer stopFunc()
	require.Equal(t, 5, len(tableManager.tables))

	tables = []string{
		buildTableName(4),
		buildTableName(5),
		buildTableName(6),
		buildTableName(7),
		buildTableName(8),
	}
	verifyTables(tableManager, tables)
}

type countingUserListings struct {
	storage.Client
	calls int
}

func (c *countingUserListings) ListUserFiles(ctx context.Context, tableName, userID string, bypassCache bool) ([]storage.IndexFile, error) {
	c.calls++
	return c.Client.ListUserFiles(ctx, tableName, userID, bypassCache)
}

func TestTableManager_QueryReadinessSelectsFilesBeforePreloading(t *testing.T) {
	ctx := context.Background()
	tempDir := t.TempDir()
	activeTable, otherTable := buildTableName(0), buildTableName(1)
	for _, tableName := range []string{activeTable, otherTable} {
		for _, user := range []string{"", "u1", "u2"} {
			setupIndexesAtPath(t, user, filepath.Join(tempDir, objectsStorageDirName, tableName, user), 0, 2)
		}
	}

	tm, stop := buildTestTableManager(t, tempDir, nil)
	t.Cleanup(stop)
	client := &countingUserListings{Client: tm.indexStorageClient}
	tm.indexStorageClient = client
	tm.cfg.Limits = &mockLimits{queryReadyIndexNumDaysDefault: 2}
	keep := "u1-0"
	filterCalls := 0
	tm.cfg.FileFilter = func(tableName, userID string, files []storage.IndexFile) ([]storage.IndexFile, error) {
		filterCalls++
		if tableName == activeTable && userID == "u1" {
			for _, file := range files {
				if file.Name == keep {
					return []storage.IndexFile{file}, nil
				}
			}
		}
		return nil, nil
	}

	require.NoError(t, tm.EnsureQueryReadiness(ctx))
	require.Equal(t, 4, client.calls)
	require.Equal(t, 4, filterCalls)
	require.NotContains(t, tm.tables, otherTable)
	require.NoDirExists(t, filepath.Join(tm.cfg.CacheDir, otherTable))
	tbl := tm.tables[activeTable].(*table)
	require.NotContains(t, tbl.indexSets, "u2")
	require.NoDirExists(t, filepath.Join(tm.cfg.CacheDir, activeTable, "u2"))
	require.True(t, tbl.indexSets["u1"].QueryReady())
	require.Equal(t, []string{"0", "1", "u1-0"}, forEachNames(t, tbl, "u1"))

	keep = "u1-1"
	require.NoError(t, tm.EnsureQueryReadiness(ctx))
	require.Equal(t, 8, client.calls)
	require.Equal(t, 8, filterCalls)
	require.Equal(t, []string{"0", "1", "u1-1"}, forEachNames(t, tbl, "u1"))

	require.Equal(t, []string{"0", "1", "u2-0", "u2-1"}, forEachNames(t, tbl, "u2"))
	require.False(t, tbl.indexSets["u2"].QueryReady())
	require.Equal(t, 8, filterCalls)

	evicted := tbl.indexSets["u1"]
	keep = ""
	tm.cfg.DropFilter = func(_ string, tenants []string) ([]string, error) { return tenants, nil }
	require.NoError(t, tm.EnsureQueryReadiness(ctx))
	require.NotContains(t, tbl.indexSets, "u1")
	require.Contains(t, tbl.indexSets, "u2")
	require.ErrorIs(t, evicted.ForEach(ctx, func(bool, index.Index) error { return nil }), errIndexSetEvicted)
}

type mockLimits struct {
	queryReadyIndexNumDaysDefault int
	queryReadyIndexNumDaysByUser  map[string]int
	volumeMaxSeries               int
}

func (m *mockLimits) AllByUserID() map[string]*validation.Limits {
	allByUserID := map[string]*validation.Limits{}
	for userID := range m.queryReadyIndexNumDaysByUser {
		allByUserID[userID] = &validation.Limits{
			QueryReadyIndexNumDays: m.queryReadyIndexNumDaysByUser[userID],
		}
	}

	return allByUserID
}

func (m *mockLimits) DefaultLimits() *validation.Limits {
	return &validation.Limits{
		QueryReadyIndexNumDays: m.queryReadyIndexNumDaysDefault,
	}
}

func (m *mockLimits) VolumeMaxSeries(_ string) int {
	return m.volumeMaxSeries
}

type mockTable struct {
	tableExpired               bool
	queryReadinessDoneForUsers []string
}

func (m *mockTable) ForEach(_ context.Context, _ string, _ index.ForEachIndexCallback) error {
	return nil
}
func (m *mockTable) ForEachConcurrent(_ context.Context, _ string, _ index.ForEachIndexCallback) error {
	return nil
}

func (m *mockTable) Close() {}

func (m *mockTable) DropUnusedIndex(_ time.Duration, _ time.Time) (bool, error) {
	return m.tableExpired, nil
}

func (m *mockTable) Sync(_ context.Context) error {
	return nil
}

func (m *mockTable) EnsureQueryReadiness(_ context.Context, users []tenantPreload) error {
	m.queryReadinessDoneForUsers = make([]string, 0, len(users))
	for _, user := range users {
		m.queryReadinessDoneForUsers = append(m.queryReadinessDoneForUsers, user.tenantID)
	}
	return nil
}

type mockIndexStorageClient struct {
	storage.Client
	tablesInStorage     []string
	userIndexesInTables map[string][]string
}

func (m *mockIndexStorageClient) ListTables(_ context.Context) ([]string, error) {
	return m.tablesInStorage, nil
}

func (m *mockIndexStorageClient) ListFiles(_ context.Context, tableName string, _ bool) ([]storage.IndexFile, []string, error) {
	return []storage.IndexFile{}, m.userIndexesInTables[tableName], nil
}

func (m *mockIndexStorageClient) ListUserFiles(_ context.Context, _, userID string, _ bool) ([]storage.IndexFile, error) {
	return []storage.IndexFile{{Name: userID + "-0"}}, nil
}

func (m *mockIndexStorageClient) RefreshIndexTableNamesCache(_ context.Context) {}

func buildTableNumber(idx int) int64 {
	return getActiveTableNumber() - int64(idx)
}

func buildTableName(idx int) string {
	return fmt.Sprintf("%s%d", indexTablePrefix, buildTableNumber(idx))
}

// TestTableManager_TriggerSyncRecordsManualMetric exercises the manual-sync wiring
// through the real syncTables: TriggerSync delegates to the syncManager, the
// injected work runs syncTables with the "manual" trigger, and the success is
// recorded under that label. (The guard/status lifecycle is covered in
// sync_manager_test.go.)
func TestTableManager_TriggerSyncRecordsManualMetric(t *testing.T) {
	tm, stop := buildTestTableManager(t, t.TempDir(), nil)
	defer stop()

	require.True(t, tm.TriggerSync())

	// TriggerSync runs the sync on a background goroutine; Wait blocks until it has
	// finished so the recorded success metric can be asserted directly.
	tm.syncManager.Wait()
	require.Equal(t, float64(1), testutil.ToFloat64(
		tm.metrics.tablesSyncOperationTotal.WithLabelValues(statusSuccess, syncTriggerManual)))
}

type countingIndexStorageClient struct {
	mockIndexStorageClient
	listTablesCalls int
}

func (m *countingIndexStorageClient) ListTables(ctx context.Context) ([]string, error) {
	m.listTablesCalls++
	return m.mockIndexStorageClient.ListTables(ctx)
}

func TestTableManager_SkipInitialQueryReadiness(t *testing.T) {
	tableRange := config.TableRange{Start: 0, End: math.MaxInt64, PeriodConfig: &config.PeriodConfig{}}

	for _, skipped := range []bool{false, true} {
		t.Run(fmt.Sprintf("skipped=%t", skipped), func(t *testing.T) {
			client := &countingIndexStorageClient{}
			cfg := Config{
				CacheDir:                  t.TempDir(),
				SyncInterval:              time.Hour,
				CacheTTL:                  time.Hour,
				DownloadTimeout:           time.Minute,
				Limits:                    &mockLimits{queryReadyIndexNumDaysDefault: 2},
				SkipInitialQueryReadiness: skipped,
			}
			tm, err := NewTableManager(cfg, func(s string) (index.Index, error) {
				return openMockIndexFile(t, s), nil
			}, client, tableRange, nil, log.NewNopLogger())
			require.NoError(t, err)
			defer tm.Stop()

			// query readiness runs at construction unless skipped.
			wantCalls := 1
			if skipped {
				wantCalls = 0
			}
			require.Equal(t, wantCalls, client.listTablesCalls)

			require.NoError(t, tm.EnsureQueryReadiness(context.Background()))
			require.Equal(t, wantCalls+1, client.listTablesCalls)
		})
	}
}

type objectClientWithFailedTableRefresh struct {
	client.ObjectClient
	tableListCalls int
}

func (c *objectClientWithFailedTableRefresh) List(ctx context.Context, prefix, delimiter string) ([]client.StorageObject, []client.StorageCommonPrefix, error) {
	if prefix == "" {
		c.tableListCalls++
		if c.tableListCalls > 1 {
			return nil, nil, errors.New("transient table listing error")
		}
	}
	return c.ObjectClient.List(ctx, prefix, delimiter)
}

func TestTableManager_PreloadUsesCachedTableNamesAfterRefreshFailure(t *testing.T) {
	dir := t.TempDir()
	objectsDir := filepath.Join(dir, objectsStorageDirName)
	tableName := buildTableName(0)
	files := setupIndexesAtPath(t, "", filepath.Join(objectsDir, tableName), 0, 1)
	fsClient, err := local.NewFSObjectClient(local.FSConfig{Directory: objectsDir})
	require.NoError(t, err)
	flakyClient := &objectClientWithFailedTableRefresh{ObjectClient: fsClient}
	storageClient := storage.NewIndexStorageClient(flakyClient, "")

	tables, err := storageClient.ListTables(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{tableName}, tables)

	cfg := Config{
		CacheDir:                  filepath.Join(dir, cacheDirName),
		SyncInterval:              time.Hour,
		CacheTTL:                  time.Hour,
		DownloadTimeout:           time.Minute,
		QueryReadyNumDays:         1,
		Limits:                    &mockLimits{},
		SkipInitialQueryReadiness: true,
	}
	tableRange := config.TableRange{
		Start: 0,
		End:   math.MaxInt64,
		PeriodConfig: &config.PeriodConfig{
			IndexTables: config.IndexPeriodicTableConfig{
				PeriodicTableConfig: config.PeriodicTableConfig{
					Prefix: indexTablePrefix,
					Period: indexTablePeriod,
				},
			},
		},
	}
	tm, err := NewTableManager(cfg, func(path string) (index.Index, error) {
		return openMockIndexFile(t, path), nil
	}, storageClient, tableRange, nil, log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(tm.Stop)

	require.NoError(t, tm.EnsureQueryReadiness(t.Context()))
	require.Equal(t, 2, flakyClient.tableListCalls)
	require.FileExists(t, filepath.Join(cfg.CacheDir, tableName, filepath.Base(files[0])))
}

// blockingIndexStorageClient blocks ListTables until its context is done.
type blockingIndexStorageClient struct {
	mockIndexStorageClient
	listTablesCalls atomic.Int32
	listing         chan struct{}
}

func (m *blockingIndexStorageClient) ListTables(ctx context.Context) ([]string, error) {
	if m.listTablesCalls.Add(1) == 1 {
		close(m.listing)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestTableManager_StopEndsQueryReadiness(t *testing.T) {
	tableRange := config.TableRange{Start: 0, End: math.MaxInt64, PeriodConfig: &config.PeriodConfig{}}
	client := &blockingIndexStorageClient{listing: make(chan struct{})}
	cfg := Config{
		CacheDir:                  t.TempDir(),
		SyncInterval:              time.Hour,
		CacheTTL:                  time.Hour,
		DownloadTimeout:           time.Minute,
		Limits:                    &mockLimits{queryReadyIndexNumDaysDefault: 2},
		SkipInitialQueryReadiness: true,
	}
	tm, err := NewTableManager(cfg, func(s string) (index.Index, error) {
		return openMockIndexFile(t, s), nil
	}, client, tableRange, nil, log.NewNopLogger())
	require.NoError(t, err)

	// A run with a context that is never cancelled, as the preload's would be
	// if the process stopped while it was still loading.
	readinessErr := make(chan error, 1)
	go func() { readinessErr <- tm.EnsureQueryReadiness(context.Background()) }()
	<-client.listing

	stopped := make(chan struct{})
	go func() {
		tm.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not end the running query readiness")
	}
	require.ErrorIs(t, <-readinessErr, context.Canceled)

	// Once stopped, query readiness does nothing.
	require.ErrorIs(t, tm.EnsureQueryReadiness(context.Background()), context.Canceled)
	require.Equal(t, int32(1), client.listTablesCalls.Load())
}

func (m *mockTable) DropNotOwned(_ context.Context, _ DropFilter) error { return nil }
