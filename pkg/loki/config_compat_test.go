package loki

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEnsureReadReplicaCoversIngesterQueries(t *testing.T) {
	config := func(retain, queryIngestersWithin time.Duration) Config {
		var c Config
		c.Target = []string{ReadReplica}
		c.ReadReplica.Ring.Enabled = true
		c.ReadReplica.RetainPeriod = retain
		c.Querier.QueryIngestersWithin = queryIngestersWithin
		c.Ingester.MaxChunkAge = 2 * time.Hour
		c.StorageConfig.TSDBShipperConfig.ResyncInterval = 5 * time.Minute
		c.KafkaConfig.MaxConsumerLagAtStartup = 15 * time.Second
		return c
	}
	// How long ingesters keep the chunks for queriers that query them for
	// every time range.
	untilTheStoreHasThem := shipperMinIngesterQueryStoreDuration(2*time.Hour, shipperQuerierIndexUpdateDelay(5*time.Minute))

	for _, tc := range []struct {
		name    string
		config  func() Config
		wantErr bool
	}{
		{name: "the retain period covers the ingester queries", config: func() Config { return config(3*time.Hour, 3*time.Hour) }},
		{name: "the retain period is shorter than the ingester queries", config: func() Config { return config(2*time.Hour, 3*time.Hour) }, wantErr: true},
		{name: "queriers query the ingesters until the store has the chunks", config: func() Config { return config(untilTheStoreHasThem, 0) }},
		{name: "the retain period ends before the store has the chunks", config: func() Config { return config(untilTheStoreHasThem-time.Minute, 0) }, wantErr: true},
		{name: "queriers don't query the replica", config: func() Config {
			c := config(time.Hour, 3*time.Hour)
			c.ReadReplica.Ring.Enabled = false
			return c
		}},
		{name: "not a read replica", config: func() Config {
			c := config(time.Hour, 3*time.Hour)
			c.Target = []string{Querier}
			return c
		}},
		{name: "the replica wouldn't wait to catch up before joining the rings", config: func() Config {
			c := config(3*time.Hour, 3*time.Hour)
			c.KafkaConfig.MaxConsumerLagAtStartup = 0
			return c
		}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ensureReadReplicaCoversIngesterQueries(tc.config())
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}
