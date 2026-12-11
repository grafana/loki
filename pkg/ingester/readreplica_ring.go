package ingester

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/netutil"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"

	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

const (
	// readReplicaRingName names the read replica's lifecycler of the
	// ingesters' instance ring, in its metrics.
	readReplicaRingName = "read-replica"
	// defaultPartitionStatePollInterval is how often a read replica reads the
	// state of its partition.
	defaultPartitionStatePollInterval = 10 * time.Second
	// partitionOwnerRemoveTimeout bounds how long a stopping read replica
	// tries to leave the owners of its partition.
	partitionOwnerRemoveTimeout = 10 * time.Second
)

// errPartitionNotOwnable is returned when a read replica tries to own a
// partition it shouldn't, see shouldOwnPartition.
var errPartitionNotOwnable = errors.New("the partition is neither ACTIVE nor INACTIVE for less than the retain period")

// ReadReplicaRingConfig configures how a read replica joins the ingesters'
// rings.
type ReadReplicaRingConfig struct {
	Enabled                bool     `yaml:"enabled"`
	Zone                   string   `yaml:"zone"`
	InstanceInterfaceNames []string `yaml:"instance_interface_names" doc:"default=[<private network interfaces>]"`
	InstanceAddr           string   `yaml:"instance_addr"`
	InstancePort           int      `yaml:"instance_port"`
	EnableIPv6             bool     `yaml:"instance_enable_ipv6"`

	// ListenPort is the gRPC server's port, which the read replica
	// advertises unless InstancePort is set.
	ListenPort int `yaml:"-"`
}

// RegisterFlags registers the flags of the read replica's rings.
func (cfg *ReadReplicaRingConfig) RegisterFlags(f *flag.FlagSet) {
	f.BoolVar(&cfg.Enabled, "read-replica.ring.enabled", false, "Join the ingesters' instance and partition rings as a read-only zone, so that queriers query the read replica as they query the ingesters' zones. The read replica joins once it caught up with its partition, owns the partition while it's ACTIVE or has been INACTIVE for less than the retain period, and leaves whenever it stops. It uses the ingesters' ring KV stores.")
	f.StringVar(&cfg.Zone, "read-replica.ring.zone", "", "The zone of the read replica in the ingesters' rings. It must differ from the ingesters' zones.")
	cfg.InstanceInterfaceNames = netutil.PrivateNetworkInterfacesWithFallback([]string{"eth0", "en0"}, util_log.Logger)
	f.Var((*flagext.StringSlice)(&cfg.InstanceInterfaceNames), "read-replica.ring.instance-interface-names", "Name of network interface to read address from.")
	f.StringVar(&cfg.InstanceAddr, "read-replica.ring.instance-addr", "", "IP address to advertise in the ring.")
	f.IntVar(&cfg.InstancePort, "read-replica.ring.instance-port", 0, "Port to advertise in the ring (defaults to server.grpc-listen-port).")
	f.BoolVar(&cfg.EnableIPv6, "read-replica.ring.instance-enable-ipv6", false, "Enable using a IPv6 instance address.")
}

// Validate validates the config.
func (cfg *ReadReplicaRingConfig) Validate() error {
	if cfg.Enabled && cfg.Zone == "" {
		return errors.New("the read replica's zone must be set to join the ingesters' rings")
	}
	return nil
}

// newRingLifecycler returns the read replica's lifecycler of the ingesters'
// instance ring. It registers the replica ACTIVE and without tokens, so that
// queriers find it through the partition ring, and distributors never write
// to it.
func (r *ReadReplica) newRingLifecycler(registerer prometheus.Registerer) (*ring.BasicLifecycler, error) {
	ringCfg := r.ingesterCfg.LifecyclerConfig.RingConfig
	store := ringCfg.KVStore.Mock
	if store == nil {
		var err error
		store, err = kv.NewClient(ringCfg.KVStore, ring.GetCodec(), kv.RegistererWithKVName(registerer, readReplicaRingName+"-lifecycler"), r.logger)
		if err != nil {
			return nil, fmt.Errorf("creating the KV store of the ingesters' ring: %w", err)
		}
	}
	addr, err := ring.GetInstanceAddr(r.cfg.Ring.InstanceAddr, r.cfg.Ring.InstanceInterfaceNames, r.logger, r.cfg.Ring.EnableIPv6)
	if err != nil {
		return nil, fmt.Errorf("getting the read replica's address: %w", err)
	}
	port := ring.GetInstancePort(r.cfg.Ring.InstancePort, r.cfg.Ring.ListenPort)
	lifecyclerCfg := ring.BasicLifecyclerConfig{
		ID:               r.cfg.InstanceID,
		Addr:             net.JoinHostPort(addr, strconv.Itoa(port)),
		Zone:             r.cfg.Ring.Zone,
		HeartbeatPeriod:  r.ingesterCfg.LifecyclerConfig.HeartbeatPeriod,
		HeartbeatTimeout: ringCfg.HeartbeatTimeout,
	}
	return ring.NewBasicLifecycler(lifecyclerCfg, readReplicaRingName, RingKey, store, readReplicaRingDelegate{}, log.With(r.logger, "ring", "ingester"), prometheus.WrapRegistererWithPrefix("loki_", registerer))
}

// newPartitionRingKV returns a client of the ingesters' partition ring.
func (r *ReadReplica) newPartitionRingKV(registerer prometheus.Registerer) (kv.Client, error) {
	kvCfg := r.ingesterCfg.KafkaIngestion.PartitionRingConfig.KVStore
	if kvCfg.Mock != nil {
		return kvCfg.Mock, nil
	}
	store, err := kv.NewClient(kvCfg, ring.GetPartitionRingCodec(), kv.RegistererWithKVName(registerer, PartitionRingName+"-read-replica"), r.logger)
	if err != nil {
		return nil, fmt.Errorf("creating the KV store of the ingesters' partition ring: %w", err)
	}
	return store, nil
}

// readReplicaRingDelegate registers a read replica in the ingesters' instance
// ring ACTIVE and without tokens.
type readReplicaRingDelegate struct{}

func (readReplicaRingDelegate) OnRingInstanceRegister(*ring.BasicLifecycler, ring.Desc, bool, string, ring.InstanceDesc) (ring.InstanceState, ring.Tokens) {
	return ring.ACTIVE, nil
}

func (readReplicaRingDelegate) OnRingInstanceTokens(*ring.BasicLifecycler, ring.Tokens) {}

func (readReplicaRingDelegate) OnRingInstanceStopping(*ring.BasicLifecycler) {}

func (readReplicaRingDelegate) OnRingInstanceHeartbeat(*ring.BasicLifecycler, *ring.Desc, *ring.InstanceDesc) {
}

// joinRings registers the replica in the ingesters' instance ring, then
// starts following the state of its partition to own it while it should. The
// replica must have caught up with its partition.
func (r *ReadReplica) joinRings(ctx context.Context) error {
	level.Info(r.logger).Log("msg", "caught up with the partition, joining the ingesters' rings", "zone", r.cfg.Ring.Zone)
	// Not ctx: the replica leaves the ring when it stops, once it left the
	// owners of its partition.
	if err := r.lifecycler.StartAsync(context.Background()); err != nil {
		return fmt.Errorf("joining the ingesters' ring: %w", err)
	}
	if err := r.lifecycler.AwaitRunning(ctx); err != nil {
		return fmt.Errorf("joining the ingesters' ring: %w", err)
	}
	r.watcher.WatchService(r.lifecycler)

	ownerCtx, cancel := context.WithCancel(context.Background())
	r.stopOwning, r.owningDone = cancel, make(chan struct{})
	go r.ownPartitionLoop(ownerCtx)
	return nil
}

// removeStalePartitionOwner removes the replica from the owners of its
// partition, where a previous run that didn't leave them, such as one that
// crashed, left it. Otherwise queriers would query the replica while it
// catches up, until the instance ring entry of that run timed out: they find
// the replica's instance only through the owners of its partition. Queries
// that reach it anyway get errNotServing.
func (r *ReadReplica) removeStalePartitionOwner(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, partitionOwnerRemoveTimeout)
	defer cancel()
	removed, err := r.removePartitionOwner(ctx)
	switch {
	case err != nil:
		level.Warn(r.logger).Log("msg", "failed to check the owners of the partition for one a previous run left", "partition", r.partitionID, "err", err)
	case removed:
		level.Info(r.logger).Log("msg", "removed the owner of the partition a previous run left", "partition", r.partitionID)
	}
}

// leaveRings stops owning the partition, then leaves the instance ring, so
// that queriers stop querying the replica first.
func (r *ReadReplica) leaveRings() error {
	if r.stopOwning != nil {
		r.stopOwning()
		<-r.owningDone
	}
	var errs []error
	if r.partitionRingKV != nil {
		ctx, cancel := context.WithTimeout(context.Background(), partitionOwnerRemoveTimeout)
		defer cancel()
		removed, err := r.removePartitionOwner(ctx)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("leaving the owners of the partition: %w", err))
		case removed:
			level.Info(r.logger).Log("msg", "left the owners of the partition", "partition", r.partitionID)
		}
		r.replicaMetrics.partitionOwner.Set(0)
	}
	if r.lifecycler != nil && r.lifecycler.State() != services.New {
		if err := services.StopAndAwaitTerminated(context.Background(), r.lifecycler); err != nil {
			errs = append(errs, fmt.Errorf("leaving the ingesters' ring: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (r *ReadReplica) ownPartitionLoop(ctx context.Context) {
	defer close(r.owningDone)
	ticker := time.NewTicker(r.partitionStatePollInterval)
	defer ticker.Stop()
	for {
		r.updatePartitionOwner(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// updatePartitionOwner makes the replica an owner of its partition if it
// should be one, see shouldOwnPartition, and removes it from the owners
// otherwise. It reads the ring each time, so it registers again if something
// else removed it.
func (r *ReadReplica) updatePartitionOwner(ctx context.Context, now time.Time) {
	logger := log.With(r.logger, "partition", r.partitionID)
	in, err := r.partitionRingKV.Get(ctx, PartitionRingKey)
	if err != nil {
		level.Warn(logger).Log("msg", "failed to read the partition ring", "err", err)
		return
	}
	desc := ring.GetOrCreatePartitionRingDesc(in)
	p, exists := desc.Partitions[r.partitionID]
	should := exists && shouldOwnPartition(p, r.cfg.RetainPeriod, now)
	if should == desc.HasOwner(r.cfg.InstanceID) {
		r.setPartitionOwner(should)
		return
	}

	state := "missing"
	if exists {
		state = p.GetState().CleanName()
	}
	if should {
		err = r.addPartitionOwner(ctx, now)
		switch {
		case err == nil:
			level.Info(logger).Log("msg", "joined the owners of the partition", "state", state)
			r.setPartitionOwner(true)
		case errors.Is(err, errPartitionNotOwnable):
			// The partition changed since it was read: the next poll sees it.
		default:
			level.Warn(logger).Log("msg", "failed to join the owners of the partition, retrying", "state", state, "err", err)
		}
		return
	}
	if _, err := r.removePartitionOwner(ctx); err != nil {
		level.Warn(logger).Log("msg", "failed to leave the owners of the partition, retrying", "state", state, "err", err)
		return
	}
	level.Info(logger).Log("msg", "left the owners of the partition", "state", state)
	r.setPartitionOwner(false)
}

func (r *ReadReplica) setPartitionOwner(owner bool) {
	var v float64
	if owner {
		v = 1
	}
	r.replicaMetrics.partitionOwner.Set(v)
}

// shouldOwnPartition reports whether a read replica should own partition p:
// while it's ACTIVE, and until it has been INACTIVE for the retain period,
// for as long as queriers may query it. It never owns a PENDING partition,
// whose switch to ACTIVE counts the owners of the ingesters only. Once it
// leaves an INACTIVE partition, the partition can be deleted.
func shouldOwnPartition(p ring.PartitionDesc, retain time.Duration, now time.Time) bool {
	switch {
	case p.IsActive():
		return true
	case p.IsInactive():
		return now.Sub(p.GetStateTime()) < retain
	default:
		return false
	}
}

// addPartitionOwner registers the replica as an owner of its partition, as
// the partition lifecycler would, if it should still own it. It returns
// errPartitionNotOwnable otherwise.
func (r *ReadReplica) addPartitionOwner(ctx context.Context, now time.Time) error {
	return r.partitionRingKV.CAS(ctx, PartitionRingKey, func(in any) (any, bool, error) {
		desc := ring.GetOrCreatePartitionRingDesc(in)
		if p, ok := desc.Partitions[r.partitionID]; !ok || !shouldOwnPartition(p, r.cfg.RetainPeriod, now) {
			return nil, false, errPartitionNotOwnable
		}
		if !desc.AddOrUpdateOwner(r.cfg.InstanceID, ring.OwnerActive, r.partitionID, now) {
			return nil, false, nil
		}
		return desc, true, nil
	})
}

// removePartitionOwner removes the replica from the owners of its partition,
// and reports whether it was one.
func (r *ReadReplica) removePartitionOwner(ctx context.Context) (bool, error) {
	removed := false
	err := r.partitionRingKV.CAS(ctx, PartitionRingKey, func(in any) (any, bool, error) {
		desc := ring.GetOrCreatePartitionRingDesc(in)
		removed = desc.RemoveOwner(r.cfg.InstanceID)
		if !removed {
			return nil, false, nil
		}
		return desc, true, nil
	})
	return removed, err
}

// PrepareShutdownHandler handles /read-replica/prepare_shutdown, which the
// rollout-operator calls before it scales the read replicas down. A read
// replica leaves its rings whenever it stops, so it has nothing to prepare.
func (r *ReadReplica) PrepareShutdownHandler(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet, http.MethodPost, http.MethodDelete:
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
