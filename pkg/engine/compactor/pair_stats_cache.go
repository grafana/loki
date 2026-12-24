package compactor

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// Values of the result label of pairStatsCacheRequestsTotal.
const (
	statsCacheHit  = "hit"
	statsCacheMiss = "miss"
)

// statsCacheKeyWindows is the number of the newest windows, the current one
// included, whose cached reads keep their keys. Most merges happen in the
// current and the previous window. A merge in an older window reads the keys
// of its sources again.
const statsCacheKeyWindows = 2

// logSectionsCache holds the stats reads of the index runs of one tenant, so
// a scan reads only the index runs that are new since the last scan.
//
// Index object paths are content hashes, and an index object never changes.
// So a read of an index run stays valid while the ToC of its window lists the
// index run. The cache keeps, for each window, only the index runs that the
// last ToC read of the window lists. A failed ToC read drops nothing. The
// cache does not cache errors, so a scan reads a failed or corrupt index run
// again.
//
// The keys of a read take most of its memory, and planning needs them only
// for the sources of a merge. So the cache keeps keys only for the key
// windows: the statsCacheKeyWindows newest windows that the caller plans.
// For the other windows it keeps a summary: the sections without their keys.
//
// Callers must not modify a returned read, because later scans share it.
//
// logSectionsCache is safe for concurrent use.
type logSectionsCache struct {
	tenant  string
	metrics *coordinatorMetrics

	readsMu sync.Mutex
	// readsByWindow holds the cached reads of each window, by index run key.
	readsByWindow map[time.Time]map[string]cachedLogSections
	// keyWindows holds the windows whose reads keep their keys, at most
	// statsCacheKeyWindows of them.
	keyWindows []time.Time
	// runs and keys are the number of cached reads, and of keys in them.
	runs, keys int
}

type cachedLogSections struct {
	read logSectionsRead
	keys int
}

func newLogSectionsCache(tenant string, metrics *coordinatorMetrics) *logSectionsCache {
	return &logSectionsCache{tenant: tenant, metrics: metrics, readsByWindow: make(map[time.Time]map[string]cachedLogSections)}
}

// dropUnlisted drops each cached read of window whose index run is not in
// indexRuns. indexRuns are the index runs of the latest ToC of window. A nil
// indexRuns, for a window without a ToC, drops every read of window.
func (c *logSectionsCache) dropUnlisted(window time.Time, indexRuns []indexRun) {
	listed := make(map[string]struct{}, len(indexRuns))
	for _, run := range indexRuns {
		listed[indexRunCacheKey(run)] = struct{}{}
	}
	c.readsMu.Lock()
	defer c.readsMu.Unlock()
	for key, entry := range c.readsByWindow[window] {
		if _, ok := listed[key]; !ok {
			c.dropLocked(window, key, entry)
		}
	}
	c.reportLocked()
}

// retainWindows sets the windows that the caller plans. The
// statsCacheKeyWindows newest of windows become the key windows.
//
// It drops the cached reads of each window not in windows, for example a
// window that left the planned range. For a planned window that is not a key
// window, it drops only the keys and keeps a summary of each read. So a later
// scan needs no new read.
func (c *logSectionsCache) retainWindows(windows []time.Time) {
	newestFirst := slices.SortedFunc(slices.Values(windows), func(a, b time.Time) int { return b.Compare(a) })
	c.readsMu.Lock()
	defer c.readsMu.Unlock()
	c.keyWindows = slices.Clone(newestFirst[:min(statsCacheKeyWindows, len(newestFirst))])
	for window, entries := range c.readsByWindow {
		if c.keepsKeysLocked(window) {
			continue
		}
		if !slices.ContainsFunc(windows, window.Equal) {
			for key, entry := range entries {
				c.dropLocked(window, key, entry)
			}
			delete(c.readsByWindow, window)
			continue
		}
		for key, entry := range entries {
			if entry.keys > 0 {
				c.storeLocked(window, key, entry.read.withoutKeys())
			}
		}
	}
	c.reportLocked()
}

// read returns the stats read of indexRun of window from the cache, or reads
// it with readLogSections and rangesReader, and caches the result. It returns
// the errors of readLogSections, and caches nothing on an error.
//
// Outside the key windows, the cache keeps a summary, whose sections hold no
// keys. A read from the bucket still returns its keys, so a merge planned in
// the same scan does not read them again.
//
// A cached read is only valid for the paths of indexRun, so read checks the
// run length of the ToC entries on a hit too. The ToC can list the same paths
// with another run length.
func (c *logSectionsCache) read(ctx context.Context, bucket objstore.Bucket, window time.Time, indexRun indexRun, rangesReader *rangeio.RangesReader) (logSectionsRead, error) {
	if err := indexRun.checkLength(); err != nil {
		return logSectionsRead{}, err
	}
	key := indexRunCacheKey(indexRun)
	c.readsMu.Lock()
	entry, ok := c.readsByWindow[window][key]
	c.readsMu.Unlock()
	if ok {
		c.metrics.pairStatsCacheRequestsTotal.WithLabelValues(c.tenant, statsCacheHit).Inc()
		return entry.read, nil
	}
	c.metrics.pairStatsCacheRequestsTotal.WithLabelValues(c.tenant, statsCacheMiss).Inc()

	read, err := readLogSections(ctx, bucket, c.tenant, indexRun, rangesReader)
	if err != nil {
		return logSectionsRead{}, err
	}
	c.readsMu.Lock()
	defer c.readsMu.Unlock()
	stored := read
	if !c.keepsKeysLocked(window) {
		stored = read.withoutKeys()
	}
	c.storeLocked(window, key, stored)
	c.reportLocked()
	return read, nil
}

// keepsKeysLocked reports whether the reads of window keep their keys. It
// compares windows with time.Time.Equal, so a window in another location
// matches too. The caller must hold readsMu.
func (c *logSectionsCache) keepsKeysLocked(window time.Time) bool {
	return slices.ContainsFunc(c.keyWindows, window.Equal)
}

// storeLocked puts read at key in window, in place of a read that is there.
// The caller must hold readsMu.
func (c *logSectionsCache) storeLocked(window time.Time, key string, read logSectionsRead) {
	var keys int
	for _, section := range read.sections {
		keys += len(section.Keys)
	}
	if c.readsByWindow[window] == nil {
		c.readsByWindow[window] = make(map[string]cachedLogSections)
	}
	if old, ok := c.readsByWindow[window][key]; ok {
		c.dropLocked(window, key, old)
	}
	c.readsByWindow[window][key] = cachedLogSections{read: read, keys: keys}
	c.runs++
	c.keys += keys
}

// dropLocked removes the cached read entry of key in window. The caller must
// hold readsMu.
func (c *logSectionsCache) dropLocked(window time.Time, key string, entry cachedLogSections) {
	delete(c.readsByWindow[window], key)
	c.runs--
	c.keys -= entry.keys
}

// reportLocked sets the size gauges of the cache. The caller must hold
// readsMu.
func (c *logSectionsCache) reportLocked() {
	c.metrics.pairStatsCacheIndexRuns.WithLabelValues(c.tenant).Set(float64(c.runs))
	c.metrics.pairStatsCacheKeys.WithLabelValues(c.tenant).Set(float64(c.keys))
}

// indexRunCacheKey identifies indexRun by the paths of its index objects. The
// ToC does not promise an order of the entries of a run, so the key sorts the
// paths.
func indexRunCacheKey(run indexRun) string {
	paths := run.paths()
	slices.Sort(paths)
	return strings.Join(paths, "\x00")
}
