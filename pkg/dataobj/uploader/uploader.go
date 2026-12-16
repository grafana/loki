package uploader

import (
	"context"
	"flag"
	"fmt"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
)

// DefaultSHAPrefixSize is the default of [Config.SHAPrefixSize].
const DefaultSHAPrefixSize = 2

type Config struct {
	// SHAPrefixSize is the number of hash characters in the directory name below the tenant
	// directory of an object.
	SHAPrefixSize int `yaml:"sha_prefix_size" category:"experimental"`
}

// RegisterFlagsWithPrefix registers flags with the given prefix.
func (cfg *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.IntVar(&cfg.SHAPrefixSize, prefix+"sha-prefix-size", DefaultSHAPrefixSize, "Experimental: The size of the SHA prefix to use for generating object storage keys for data objects.")
}

// Validate returns an error if the config holds a value that makes every upload fail.
func (cfg *Config) Validate() error {
	if err := dataobj.ValidatePrefixSize(cfg.SHAPrefixSize); err != nil {
		return fmt.Errorf("SHAPrefixSize: %w", err)
	}
	return nil
}

type Uploader struct {
	SHAPrefixSize int `yaml:"sha_prefix_size"`
	bucket        objstore.Bucket
	metrics       *metrics
	logger        log.Logger
}

func New(cfg Config, bucket objstore.Bucket, logger log.Logger) *Uploader {
	metrics := newMetrics(cfg.SHAPrefixSize)

	return &Uploader{
		SHAPrefixSize: cfg.SHAPrefixSize,
		bucket:        bucket,
		metrics:       metrics,
		logger:        logger,
	}
}

func (d *Uploader) RegisterMetrics(reg prometheus.Registerer) error {
	return d.metrics.register(reg)
}

func (d *Uploader) UnregisterMetrics(reg prometheus.Registerer) {
	d.metrics.unregister(reg)
}

// Upload uploads an object to the configured bucket and returns the key. The key is
// objects/tenants/<tenant>/<prefix>/<rest>, where prefix is the first SHAPrefixSize hex characters
// of the SHA-224 of the object.
//
// Upload returns an error, and uploads nothing, if the object does not hold exactly one tenant or
// the tenant is not a valid tenant ID.
func (d *Uploader) Upload(ctx context.Context, object *dataobj.Object) (key string, err error) {
	start := time.Now()

	timer := prometheus.NewTimer(d.metrics.uploadTime)
	defer timer.ObserveDuration()

	objectPath, err := object.Key(ctx, dataobj.ObjectsDirectory, d.SHAPrefixSize)
	if err != nil {
		d.metrics.uploadFailures.Inc()
		d.metrics.uploadSize.WithLabelValues(statusFailure).Observe(float64(object.Size()))
		return "", fmt.Errorf("generating object key: %w", err)
	}

	backoff := backoff.New(ctx, backoff.Config{
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: 10 * time.Second,
		MaxRetries: 20,
	})

	size := object.Size()

	logger := log.With(d.logger, "key", objectPath, "size", size)

	for backoff.Ongoing() {
		level.Debug(logger).Log("msg", "attempting to upload dataobj to object storage", "attempt", backoff.NumRetries())

		err = func() error {
			reader, err := object.Reader(ctx)
			if err != nil {
				return err
			}
			defer reader.Close()
			return d.bucket.Upload(ctx, objectPath, reader)
		}()
		if err == nil {
			break
		}
		level.Warn(logger).Log("msg", "failed to upload dataobj to object storage; will retry", "err", err, "attempt", backoff.NumRetries())
		backoff.Wait()
	}

	d.metrics.uploadTotal.Inc()

	if err != nil {
		d.metrics.uploadFailures.Inc()
		d.metrics.uploadSize.WithLabelValues(statusFailure).Observe(float64(size))
		return "", fmt.Errorf("uploading object after %d retries: %w", backoff.NumRetries(), err)
	}

	d.metrics.uploadSize.WithLabelValues(statusSuccess).Observe(float64(size))
	level.Info(logger).Log("msg", "uploaded dataobj to object storage", "duration", time.Since(start))
	return objectPath, nil
}
