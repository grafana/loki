package querier

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStoreOnlyIntervalsIncludeRecentAndHistoricalData(t *testing.T) {
	now := time.Now()
	for _, lookback := range []time.Duration{-1, 0, time.Hour, 24 * time.Hour} {
		for _, end := range []time.Time{now, now.Add(-48 * time.Hour)} {
			start := end.Add(-time.Hour)
			ingesters, store := BuildQueryIntervalsWithLookback(Config{QueryStoreOnly: true, IngesterQueryStoreMaxLookback: lookback}, start, end, time.Hour)
			require.Nil(t, ingesters)
			require.Equal(t, &QueryInterval{start: start, end: end}, store)
		}
	}
}
