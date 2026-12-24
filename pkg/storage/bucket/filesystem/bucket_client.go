package filesystem

import (
	"path/filepath"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/thanos-io/objstore"
	"github.com/thanos-io/objstore/providers/filesystem"
)

// NewBucketClient creates a new filesystem bucket client
func NewBucketClient(cfg Config, name string, logger log.Logger) (objstore.Bucket, error) {
	if cfg.Directory == "" {
		dir, _ := filepath.Abs(cfg.Directory)
		level.Warn(logger).Log("msg", "filesystem bucket client uses local working directory", "name", name, "dir", dir)
	}
	return filesystem.NewBucket(cfg.Directory)
}
