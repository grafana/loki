package indexgateway

import (
	"flag"
	"fmt"
	"time"

	"github.com/pkg/errors"

	"github.com/grafana/loki/v3/pkg/util/ring"
)

const (
	NumTokens         = 128
	ReplicationFactor = 3
)

// Mode represents in which mode an Index Gateway instance is running.
//
// Right now, two modes are supported: simple mode (default) and ring mode.
type Mode string

// Set implements a flag interface, and is necessary to use the IndexGatewayClientMode as a flag.
func (i Mode) Set(v string) error {
	switch v {
	case string(SimpleMode):
		// nolint:ineffassign
		i = SimpleMode
	case string(RingMode):
		// nolint:ineffassign
		i = RingMode
	default:
		return fmt.Errorf("mode %s not supported. list of supported modes: simple (default), ring", v)
	}
	return nil
}

// String implements a flag interface, and is necessary to use the IndexGatewayClientMode as a flag.
func (i Mode) String() string {
	switch i {
	case RingMode:
		return string(RingMode)
	default:
		return string(SimpleMode)
	}
}

const (
	// SimpleMode is a mode where an Index Gateway instance solely handle all the work.
	SimpleMode Mode = "simple"

	// RingMode is a mode where different Index Gateway instances are assigned to handle different tenants.
	//
	// It is more horizontally scalable than the simple mode, but requires running a key-value store ring.
	RingMode Mode = "ring"
)

// Config configures an Index Gateway server.
type Config struct {
	// Mode configures in which mode the client will be running when querying and communicating with an Index Gateway instance.
	Mode Mode `yaml:"mode"`

	// WaitForIndexPreload gates simple-mode readiness on successful startup preload.
	WaitForIndexPreload bool `yaml:"wait_for_index_preload"`

	// Ring configures the ring key-value store used to save and retrieve the different Index Gateway instances.
	//
	// In case it isn't explicitly set, it follows the same behavior of the other rings (ex: using the common configuration
	// section and the ingester configuration by default).
	Ring ring.RingConfig `yaml:"ring,omitempty" doc:"description=Defines the ring to be used by the index gateway servers and clients in case the servers are configured to run in 'ring' mode. In case this isn't configured, this block supports inheriting configuration from the common ring section."`

	// MaxConcurrent limits how many index gateway RPCs execute at once. Zero disables admission control.
	MaxConcurrent int `yaml:"max_concurrent" category:"experimental"`

	// MaxConcurrentQueueTimeout bounds how long a request waits for a free slot before rejection.
	MaxConcurrentQueueTimeout time.Duration `yaml:"max_concurrent_queue_timeout" category:"experimental"`

	// PerIndexOwnership gives each (tenant, table) index its own owners in the ring.
	PerIndexOwnership PerIndexOwnershipConfig `yaml:"per_index_ownership" category:"experimental" doc:"hidden"`
}

// RegisterFlags register all IndexGatewayClientConfig flags and all the flags of its subconfigs but with a prefix (ex: shipper).
func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	f.StringVar((*string)(&cfg.Mode), "index-gateway.mode", SimpleMode.String(), "Defines in which mode the index gateway server will operate (default to 'simple'). It supports two modes:\n- 'simple': an index gateway server instance is responsible for handling, storing and returning requests for all indices for all tenants.\n- 'ring': an index gateway server instance is responsible for a subset of tenants instead of all tenants.")
	f.BoolVar(&cfg.WaitForIndexPreload, "index-gateway.wait-for-index-preload", false, "In simple mode, wait for runtime configuration to load, then preload indexes selected by the common and per-tenant query readiness settings before reporting ready. Retry failed preloads while the gateway is starting.")
	f.IntVar(&cfg.MaxConcurrent, "index-gateway.max-concurrent", 0, "Experimental: Maximum number of index gateway RPCs that can execute concurrently. When the limit is reached, additional requests wait up to -index-gateway.max-concurrent-queue-timeout for a free slot. If no slot becomes free in that time, the index gateway rejects the request with an HTTP 503 status. Clients retry the request against another index gateway replica. 0 disables admission control. A recommended starting value when enabling this setting is 200.")
	f.DurationVar(&cfg.MaxConcurrentQueueTimeout, "index-gateway.max-concurrent-queue-timeout", 5*time.Second, "Experimental: Maximum time a request waits for a free slot when the index gateway is already executing -index-gateway.max-concurrent requests. If no slot becomes free in that time, the index gateway rejects the request. Bursts shorter than this timeout are absorbed without errors. Clients retry rejected requests against other replicas. When every replica is saturated, a request can wait up to this long per replica, so prefer a low value. 0 means requests wait indefinitely, bounded only by the request's own timeout. Only used when -index-gateway.max-concurrent is greater than 0.")

	cfg.PerIndexOwnership.RegisterFlagsWithPrefix("index-gateway.per-index-ownership.", f)

	// Ring
	skipFlags := []string{
		"index-gateway.ring.num-tokens",
		"index-gateway.ring.replication-factor",
	}
	cfg.Ring.RegisterFlagsWithPrefix("index-gateway.", "collectors/", f, skipFlags...)
	f.IntVar(&cfg.Ring.NumTokens, "index-gateway.ring.num-tokens", NumTokens, fmt.Sprintf("IGNORED: Num tokens is fixed to %d", NumTokens))
	// ReplicationFactor defines how many Index Gateway instances own each ring key.
	//
	// Whenever the store queries the ring key-value store for the Index Gateway instance responsible for tenant X,
	// multiple Index Gateway instances are expected to be returned as Index Gateway might be busy/locked for specific
	// reasons (this is assured by the spikey behavior of Index Gateway latencies).
	f.IntVar(&cfg.Ring.ReplicationFactor, "replication-factor", ReplicationFactor, "Number of index gateway instances that own each key in the index gateway ring. It is the default for -index-gateway.shard-size, which can also be set per tenant. When -index-gateway.per-index-ownership.enabled is true, it is also the number of index gateways that own each (tenant, table) index, so index gateways and their clients must use the same value.")
}

// Validate checks that the index gateway configuration is usable.
func (cfg *Config) Validate() error {
	if cfg.WaitForIndexPreload && cfg.Mode != SimpleMode {
		return errors.New("index-gateway.wait-for-index-preload requires simple mode")
	}
	if cfg.Ring.NumTokens != NumTokens {
		return errors.New("Num tokens must not be changed as it will not take effect")
	}
	if cfg.MaxConcurrent < 0 {
		return errors.New("index gateway max concurrent must be greater than or equal to 0")
	}
	if cfg.MaxConcurrentQueueTimeout < 0 {
		return errors.New("index gateway max concurrent queue timeout must be greater than or equal to 0")
	}
	if err := cfg.PerIndexOwnership.Validate(cfg.Mode); err != nil {
		return err
	}
	return nil
}
