package loki

import (
	"errors"
	"fmt"

	"github.com/grafana/loki/v3/pkg/ingester/index"
	frontend "github.com/grafana/loki/v3/pkg/lokifrontend/frontend/v2"
	"github.com/grafana/loki/v3/pkg/storage/types"
)

func ValidateConfigCompatibility(c Config) []error {
	var errs []error
	for _, fn := range []func(Config) error{
		ensureInvertedIndexShardingCompatibility,
		ensureProtobufEncodingForAggregationSharding,
		ensureReadReplicaCoversIngesterQueries,
	} {
		if err := fn(c); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func ensureInvertedIndexShardingCompatibility(c Config) error {

	// TSDB is the only supported index type; other types are rejected at store
	// construction.
	for _, sc := range c.SchemaConfig.Configs {
		if sc.IndexType != types.IndexTypeTSDB {
			continue
		}
		if err := index.ValidateBitPrefixShardFactor(uint32(c.Ingester.IndexShards)); err != nil {
			return err
		}
	}
	return nil
}

// ensureReadReplicaCoversIngesterQueries makes sure that a read replica that
// queriers query keeps the chunks for as long as they query the ingesters,
// so that it answers in place of an ingester zone. Queriers that query the
// ingesters for every time range need the chunks until the store has them.
func ensureReadReplicaCoversIngesterQueries(c Config) error {
	if !c.isTarget(ReadReplica) || !c.ReadReplica.Ring.Enabled {
		return nil
	}
	lookback := c.Querier.QueryIngestersWithin
	if lookback == 0 {
		lookback = shipperMinIngesterQueryStoreDuration(c.Ingester.MaxChunkAge, shipperQuerierIndexUpdateDelay(c.StorageConfig.TSDBShipperConfig.ResyncInterval))
	}
	if c.ReadReplica.RetainPeriod < lookback {
		return fmt.Errorf("the read replica's retain period %s must cover the %s that queriers query the ingesters for (-querier.query-ingesters-within, or when it's 0, until the store has the chunks)", c.ReadReplica.RetainPeriod, lookback)
	}
	// The replica joins the rings once its partition reader runs, which
	// waits for it to catch up only with a maximum lag.
	if c.KafkaConfig.MaxConsumerLagAtStartup <= 0 {
		return errors.New("a read replica that joins the ingesters' rings needs -kafka.max-consumer-lag-at-startup, so that it joins once it caught up with its partition")
	}
	return nil
}

func ensureProtobufEncodingForAggregationSharding(c Config) error {
	if len(c.QueryRange.ShardAggregations) > 0 && c.Frontend.FrontendV2.Encoding != frontend.EncodingProtobuf {
		return errors.New("shard_aggregation requires frontend.encoding=protobuf")
	}
	return nil
}
