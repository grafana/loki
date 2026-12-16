package loki

import (
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/ingester"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/types"
)

func TestCrossComponentValidation(t *testing.T) {
	for _, tc := range []struct {
		desc  string
		setup func(*Config)
		err   string
	}{
		{
			desc: "correct shards",
		},
		{
			desc: "storage lag too short for the ToC resolver with data objects disabled",
			setup: func(c *Config) {
				c.DataObj.StorageLag = time.Minute
			},
		},
		{
			desc: "storage lag too short for the ToC resolver with data objects enabled",
			setup: func(c *Config) {
				c.DataObj.Enabled = true
				c.DataObj.StorageLag = time.Minute
			},
			err: "CONFIG ERROR: invalid dataobj metastore config: twice the refresh interval of the ToC resolver (2m0s) must not exceed a tenth of the storage lag (1m0s)",
		},
		{
			desc: "invalid uploader config with data objects enabled and Kafka ingestion disabled",
			setup: func(c *Config) {
				c.DataObj.Enabled = true
				c.DataObj.Uploader.SHAPrefixSize = 0
			},
			err: "CONFIG ERROR: invalid dataobj config: SHAPrefixSize: prefix size 0 is not in [1, 56)",
		},
		{
			desc: "data object builder without a topic with data objects enabled and Kafka ingestion disabled",
			setup: func(c *Config) {
				c.DataObj.Enabled = true
			},
		},
		{
			desc: "data object builder without a topic with data objects enabled and Kafka ingestion enabled",
			setup: func(c *Config) {
				c.Ingester.KafkaIngestion.Enabled = true
				c.KafkaConfig.Topic = "ingest"
				c.DataObj.Enabled = true
			},
			err: "CONFIG ERROR: invalid dataobj config: topic is required",
		},
		{
			desc: "metadata prefetcher without a metadata cache",
			setup: func(c *Config) {
				c.DataObj.Enabled = true
				c.DataObj.MetadataPrefetcher.Enabled = true
			},
			err: "CONFIG ERROR: invalid dataobj config: the metadata prefetcher needs the metadata cache: configure dataobj.metadata_cache",
		},
		{
			desc: "metadata prefetcher with an invalid config",
			setup: func(c *Config) {
				c.DataObj.Enabled = true
				c.DataObj.MetadataPrefetcher.Enabled = true
				c.DataObj.MetadataPrefetcher.HeadBytes = 1
				c.DataObj.MetadataCache.Cache = cache.NewMockCache()
			},
			err: "CONFIG ERROR: invalid dataobj config: the metadata prefetcher head bytes must be at least 16384",
		},
		{
			desc: "metadata prefetcher with a metadata cache",
			setup: func(c *Config) {
				c.DataObj.Enabled = true
				c.DataObj.MetadataPrefetcher.Enabled = true
				c.DataObj.MetadataCache.Cache = cache.NewMockCache()
			},
		},
		{
			desc: "dataobj-metastore-gateway target with data objects disabled",
			setup: func(c *Config) {
				c.Target = []string{DataObjMetastoreGateway}
			},
			err: "CONFIG ERROR: the dataobj-metastore-gateway target needs -dataobj.enabled",
		},
		{
			desc: "dataobj-metastore-gateway target with data objects enabled",
			setup: func(c *Config) {
				c.Target = []string{DataObjMetastoreGateway}
				c.DataObj.Enabled = true
				c.DataObj.MetastoreGateway.Ring.InstanceID = "gateway-0"
			},
		},
		{
			desc: "dataobj-metastore-gateway target with an instance ID that does not end with a number",
			setup: func(c *Config) {
				c.Target = []string{DataObjMetastoreGateway}
				c.DataObj.Enabled = true
				c.DataObj.MetastoreGateway.Ring.InstanceID = "gateway"
			},
			err: `CONFIG ERROR: invalid dataobj metastore gateway config: -dataobj.metastore-gateway.ring.instance-id "gateway" must end with a dash and a number, for example gateway-0`,
		},
		{
			desc: "target other than dataobj-metastore-gateway with an instance ID that does not end with a number",
			setup: func(c *Config) {
				c.Target = []string{Querier}
				c.DataObj.Enabled = true
				c.DataObj.MetastoreGateway.Ring.InstanceID = "querier"
			},
		},
		{
			desc: "dataobj-metastore-gateway target with a heartbeat timeout of 0",
			setup: func(c *Config) {
				c.Target = []string{DataObjMetastoreGateway}
				c.DataObj.Enabled = true
				c.DataObj.MetastoreGateway.Ring.InstanceID = "gateway-0"
				c.DataObj.MetastoreGateway.Ring.HeartbeatTimeout = 0
			},
			err: "CONFIG ERROR: invalid dataobj metastore gateway config: -dataobj.metastore-gateway.ring.heartbeat-timeout must be greater than 0",
		},
		{
			desc: "dataobj-metastore-gateway target with zone awareness and no instance zone",
			setup: func(c *Config) {
				c.Target = []string{DataObjMetastoreGateway}
				c.DataObj.Enabled = true
				c.DataObj.MetastoreGateway.Ring.InstanceID = "gateway-0"
				c.DataObj.MetastoreGateway.Ring.ZoneAwarenessEnabled = true
			},
			err: "CONFIG ERROR: invalid dataobj metastore gateway config: -dataobj.metastore-gateway.ring.instance-availability-zone is required when -dataobj.metastore-gateway.ring.zone-awareness-enabled is true",
		},
		{
			desc: "target other than dataobj-metastore-gateway with zone awareness and no instance zone",
			setup: func(c *Config) {
				c.Target = []string{Querier}
				c.DataObj.Enabled = true
				c.DataObj.MetastoreGateway.Ring.ZoneAwarenessEnabled = true
			},
		},
		{
			desc: "target other than dataobj-metastore-gateway with data objects disabled",
			setup: func(c *Config) {
				c.Target = []string{Querier}
			},
		},
		{
			desc: "querier with the remote sections resolver enabled",
			setup: func(c *Config) {
				c.Target = []string{Querier}
				c.DataObj.Enabled = true
				c.DataObj.Metastore.RemoteSectionsResolver.Enabled = true
			},
		},
		{
			desc: "querier with the remote sections resolver enabled and a heartbeat timeout of 0",
			setup: func(c *Config) {
				c.Target = []string{Querier}
				c.DataObj.Enabled = true
				c.DataObj.Metastore.RemoteSectionsResolver.Enabled = true
				c.DataObj.MetastoreGateway.Ring.HeartbeatTimeout = 0
			},
			err: "CONFIG ERROR: invalid dataobj config: the remote sections resolver needs a valid ring of the dataobj-metastore-gateway: -dataobj.metastore-gateway.ring.heartbeat-timeout must be greater than 0",
		},
		{
			desc: "querier with the remote sections resolver enabled and a gRPC compression that the client does not support",
			setup: func(c *Config) {
				c.Target = []string{Querier}
				c.DataObj.Enabled = true
				c.DataObj.Metastore.RemoteSectionsResolver.Enabled = true
				c.DataObj.Metastore.RemoteSectionsResolver.GRPCClientConfig.GRPCCompression = "bogus"
			},
			err: `CONFIG ERROR: invalid dataobj metastore config: unsupported compression type: "bogus"`,
		},
		{
			desc: "querier with the remote sections resolver disabled and a heartbeat timeout of 0",
			setup: func(c *Config) {
				c.Target = []string{Querier}
				c.DataObj.Enabled = true
				c.DataObj.MetastoreGateway.Ring.HeartbeatTimeout = 0
			},
		},
		{
			desc: "querier with the remote sections resolver enabled, data objects disabled and a heartbeat timeout of 0",
			setup: func(c *Config) {
				c.Target = []string{Querier}
				c.DataObj.Metastore.RemoteSectionsResolver.Enabled = true
				c.DataObj.MetastoreGateway.Ring.HeartbeatTimeout = 0
			},
		},
	} {
		cfg := &Config{
			Ingester: ingester.Config{
				IndexShards: 32,
			},
			SchemaConfig: config.SchemaConfig{
				Configs: []config.PeriodConfig{
					{
						From: config.DayTime{
							Time: model.Now(),
						},
						IndexType:  types.IndexTypeTSDB,
						ObjectType: types.StorageTypeS3,
						Schema:     "v11",
						IndexTables: config.IndexPeriodicTableConfig{
							PeriodicTableConfig: config.PeriodicTableConfig{
								Period: 24 * time.Hour,
							},
						},
					},
				},
			},
		}
		flagext.DefaultValues(cfg)
		// This test predates the newer schema required for structured metadata
		cfg.LimitsConfig.AllowStructuredMetadata = false
		// Several caches will error if not configured, disabled them for this test
		cfg.QueryRange.CacheIndexStatsResults = false
		cfg.QueryRange.CacheSeriesResults = false
		cfg.QueryRange.CacheLabelResults = false
		cfg.QueryRange.CacheVolumeResults = false
		// Several other validations are required
		cfg.CompactorConfig.WorkingDirectory = "tmp"
		cfg.StorageConfig.TSDBShipperConfig.ActiveIndexDirectory = "tmp"
		cfg.StorageConfig.TSDBShipperConfig.CacheLocation = "tmp"
		if tc.setup != nil {
			tc.setup(cfg)
		}

		err := cfg.Validate()
		if tc.err != "" {
			require.EqualError(t, err, tc.err, tc.desc)
		} else {
			require.NoError(t, err, tc.desc)
		}
	}
}

func TestShouldWarnQueryIngestersWithin(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                 string
		queryIngestersWithin time.Duration
		maxChunkAge          time.Duration
		maxChunkIdle         time.Duration
		wantWarn             bool
		wantMaxRetention     time.Duration
	}{
		{
			name:                 "warn when query window shorter than max retention",
			queryIngestersWithin: 3 * time.Hour,
			maxChunkAge:          6 * time.Hour,
			maxChunkIdle:         2 * time.Hour,
			wantWarn:             true,
			wantMaxRetention:     6 * time.Hour,
		},
		{
			name:                 "no warn when query window covers retention",
			queryIngestersWithin: 6 * time.Hour,
			maxChunkAge:          3 * time.Hour,
			maxChunkIdle:         2 * time.Hour,
			wantWarn:             false,
			wantMaxRetention:     3 * time.Hour,
		},
		{
			name:                 "no warn when query window disabled",
			queryIngestersWithin: 0,
			maxChunkAge:          6 * time.Hour,
			maxChunkIdle:         2 * time.Hour,
			wantWarn:             false,
			wantMaxRetention:     6 * time.Hour,
		},
		{
			name:                 "no warn when no retention configured",
			queryIngestersWithin: 3 * time.Hour,
			maxChunkAge:          0,
			maxChunkIdle:         0,
			wantWarn:             false,
			wantMaxRetention:     0,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			gotWarn, gotMaxRetention := shouldWarnQueryIngestersWithin(
				tc.queryIngestersWithin,
				tc.maxChunkAge,
				tc.maxChunkIdle,
			)

			require.Equal(t, tc.wantWarn, gotWarn)
			require.Equal(t, tc.wantMaxRetention, gotMaxRetention)
		})
	}
}
