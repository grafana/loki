package gateway

import (
	"strconv"

	"github.com/cespare/xxhash/v2"
	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
)

const (
	ringKey = "dataobj-metastore-gateway"

	// serverRingName is the ring name of the gateway. It labels the metrics.
	serverRingName = ringKey

	// clientRingName is the ring name of the ring client. It differs from
	// serverRingName, because two ring managers with the same name cannot share
	// a registerer.
	clientRingName = ringKey + "-client"

	// numTokens is the number of tokens of each gateway. The spread-minimizing
	// token generator spreads the keys evenly only with all 512 tokens.
	numTokens = 512

	// replicationFactor is the largest number of gateways that Owners returns for
	// a run. It does not count data copies.
	replicationFactor = 3
)

// ownersRead is the ring operation that finds the gateways of a run. Only an
// ACTIVE gateway is healthy. A gateway in another state does not count toward
// the replication factor, so the next gateway in ring order takes its place.
var ownersRead = ring.NewOp([]ring.InstanceState{ring.ACTIVE}, func(s ring.InstanceState) bool {
	return s != ring.ACTIVE
})

// RingOwnership finds the gateways that own a run of index objects.
type RingOwnership struct {
	r ring.ReadRing
}

// NewRingOwnership returns a RingOwnership over r.
func NewRingOwnership(r ring.ReadRing) *RingOwnership {
	return &RingOwnership{r: r}
}

// Owners returns the gateways that own the run that holds entry, in ring order.
// The first gateway is the primary owner. The order stays the same while the
// ring does not change.
//
// Owners returns at most 3 gateways, and at most one gateway per zone when the
// ring is zone-aware. A gateway with a stale heartbeat counts toward the 3, but
// Owners does not return it. So Owners can return fewer than 3 gateways.
//
// Owners returns an error when no gateway is healthy.
//
// The key includes the tenant. Two tenants with the same table of contents path
// and run ID can have different owners.
func (o *RingOwnership) Owners(tenant string, entry metastore.IndexEntry) (ring.ReplicationSet, error) {
	bufDescs, bufHosts, bufZones := ring.MakeBuffersForGet()
	return o.r.Get(indexRunRingKey(tenant, entry), ownersRead, bufDescs, bufHosts, bufZones)
}

// indexRunRingKey returns the ring key of the run that holds entry. Every
// index object of a run gives the same key.
//
// An index object that has no run counts as a run of its own, named by its
// path. A run ID is unique only within one table of contents. So the key of a
// run with an ID uses the table of contents path and the run ID.
func indexRunRingKey(tenant string, entry metastore.IndexEntry) uint32 {
	d := xxhash.New()
	_, _ = d.WriteString(tenant)
	_, _ = d.WriteString("/")
	if entry.RunID == 0 {
		_, _ = d.WriteString(entry.Path)
	} else {
		_, _ = d.WriteString(entry.TableOfContentsPath)
		_, _ = d.WriteString("/")
		_, _ = d.WriteString(strconv.FormatInt(int64(entry.RunID), 10))
	}
	return uint32(d.Sum64())
}

// NewRingClient returns a ring client: a ring manager in client mode that reads
// the gateway ring and does not join it. It returns an error when
// cfg.Validate returns one.
//
// The ring client uses a different ring name than the gateway, so one process
// can host both on the same registerer. It reads only the key-value store, the
// heartbeat timeout and the zone awareness of cfg.
func NewRingClient(cfg RingConfig, logger log.Logger, reg prometheus.Registerer) (*lokiring.RingManager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return newRingManager(clientRingName, lokiring.ClientMode, cfg, logger, reg)
}

func newRingManager(name string, mode lokiring.ManagerMode, cfg RingConfig, logger log.Logger, reg prometheus.Registerer, opts ...lokiring.RingManagerOption) (*lokiring.RingManager, error) {
	opts = append([]lokiring.RingManagerOption{lokiring.WithRingKey(ringKey)}, opts...)
	return lokiring.NewRingManager(name, mode, cfg.toRingManagerConfig(), replicationFactor, numTokens, logger, reg, opts...)
}
