package resolver

import (
	"strconv"

	"github.com/cespare/xxhash/v2"
	"github.com/grafana/dskit/ring"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

// ownersRead is the ring operation that finds the instances that serve a run: the ACTIVE instances
// only. It extends the set past an instance that is not ACTIVE, so while a new owner is JOINING the
// instance that it replaces still serves.
var ownersRead = ring.NewOp([]ring.InstanceState{ring.ACTIVE}, func(s ring.InstanceState) bool {
	return s != ring.ACTIVE
})

// runOwnershipKey returns the ring key of a run. The key does not depend on the stream selector, so
// every selector of a run meets the same owners.
//
// A query reads the index objects of one run together, so the key names the run. An index object
// that no run ID names is a run of its own, and its path is its identity. A run with an ID has the
// ToC and the ID as its identity. The key stays the same when the caller drops some of the index
// objects of the run.
//
// entries must not be empty and must be the index objects of one run.
func runOwnershipKey(tenant string, entries []metastore.IndexEntry) uint32 {
	first := entries[0]

	d := xxhash.New()
	_, _ = d.WriteString(tenant)
	_, _ = d.WriteString("/")
	if first.RunID == 0 {
		_, _ = d.WriteString(first.Path)
	} else {
		_, _ = d.WriteString(first.TableOfContentsPath)
		_, _ = d.WriteString("/")
		_, _ = d.WriteString(strconv.FormatInt(int64(first.RunID), 10))
	}
	return uint32(d.Sum64())
}
