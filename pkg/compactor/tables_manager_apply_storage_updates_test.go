package compactor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	"github.com/grafana/loki/v3/pkg/storage/config"
)

func TestApplyStorageUpdatesUnlocksTableOnInitTableError(t *testing.T) {
	tempDir := t.TempDir()
	tablesPath := filepath.Join(tempDir, "index")

	daySeconds := int64(24 * time.Hour / time.Second)
	tableNum := time.Now().Unix() / daySeconds
	tableName := fmt.Sprintf("%s%d", indexTablePrefix, tableNum)

	periodConfigs := []config.PeriodConfig{
		{
			From:       config.DayTime{Time: model.Time(0)},
			IndexType:  "dummy",
			ObjectType: "fs_01",
			IndexTables: config.IndexPeriodicTableConfig{
				PathPrefix: "index/",
				PeriodicTableConfig: config.PeriodicTableConfig{
					Prefix: indexTablePrefix,
					Period: config.ObjectStorageIndexRequiredPeriod,
				},
			},
		},
	}

	SetupTable(t, filepath.Join(tablesPath, tableName), IndexesConfig{NumUnCompactedFiles: 2}, PerUserIndexesConfig{})
	objectClient, err := local.NewFSObjectClient(local.FSConfig{Directory: tempDir})
	require.NoError(t, err)

	compactor := setupTestCompactor(t, map[config.DayTime]client.ObjectClient{periodConfigs[0].From: objectClient}, periodConfigs, tempDir)
	tm := compactor.tablesManager

	// Simulate a transient failure in initTable: EnsureDirectory fails because
	// a regular file occupies the working directory path.
	blockingPath := filepath.Join(tm.cfg.WorkingDirectory, tableName)
	require.NoError(t, os.WriteFile(blockingPath, []byte("blocker"), 0o600))

	err = tm.ApplyStorageUpdates(context.Background(), newDummyStorageUpdatesIterator([]indexDetails{
		{tableName: tableName, userID: BuildUserID(0)},
	}, nil))
	require.Error(t, err)

	// Clear the transient failure.
	require.NoError(t, os.Remove(blockingPath))

	assert.False(t, tm.tableLocker.isLocked(tableName),
		"table lock leaked after initTable returned an error")

	// Subsequent retention compaction on the same table must not deadlock.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err = tm.CompactTable(ctx, tableName, true)
	assert.NoError(t, err)
	assert.NoError(t, ctx.Err(), "CompactTable deadlocked waiting for leaked table lock")
}
