package resolver

import (
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/grafana/dskit/grpcclient"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/util/ring"
)

const (
	// RingKey is the key of the resolver ring in its key-value store.
	RingKey = "dataobj-resolver"

	// numTokens is the number of tokens of each resolver instance in the ring.
	numTokens = 128

	// defaultReplicationFactor is the number of resolver instances that own each run. The second
	// owner exists to survive a failure or a rolling update. It does not share the load.
	defaultReplicationFactor = 2
)

// Config configures the resolver component and the clients that call it. The client is disabled by
// default. The component runs only when the target names it.
type Config struct {
	// Client configures the querier side. A querier that enables it resolves the runs of its queries
	// in the resolver component, and reads a run itself when the component cannot.
	Client ClientConfig `yaml:"client"`

	// Server configures the resolver component.
	Server ServerConfig `yaml:"server"`

	// Ring is the ring of the resolver component. The component registers in it. The clients read
	// it to find the owners of a run.
	Ring ring.RingConfig `yaml:"ring" doc:"description=The ring of the resolver component. In case this isn't configured, this block supports inheriting configuration from the common ring section."`
}

// ClientConfig configures the clients of the resolver component.
type ClientConfig struct {
	// Enabled makes the metastore of the querier resolve index runs through the resolver component.
	Enabled bool `yaml:"enabled"`

	// GRPCClientConfig configures the connections to the resolver instances.
	GRPCClientConfig grpcclient.Config `yaml:"grpc_client_config"`

	// MaxLocalFallbacks caps the runs that a querier reads itself at the same time, across all its
	// requests, when the resolver component cannot. Zero means no cap.
	MaxLocalFallbacks int `yaml:"max_local_fallbacks"`

	// CallIdleTimeout is the longest time that the client waits for the next message of a call to a
	// resolver instance. A call that stays silent longer counts as a failure of the instance, and the
	// client tries the next owner. Each message resets the time, so a long call that makes progress
	// never times out. The first message of a run can take twice the sum of the flight queue timeout
	// and the flight timeout of the instance, because a run that the cache cannot serve waits for an
	// entry flight and then for a flight that reads the run. When the instance limits its requests,
	// add the time that a request waits for a free slot. Keep CallIdleTimeout above that time. A
	// shorter limit makes the next owner repeat the work of a healthy instance. Zero means no bound.
	CallIdleTimeout time.Duration `yaml:"call_idle_timeout"`

	// BreakerFailures is the number of consecutive failed calls after which the client stops calling
	// an instance for BreakerOpenFor. Zero disables the breaker.
	BreakerFailures int `yaml:"breaker_failures"`

	// BreakerOpenFor is how long the client skips an instance after the breaker opens.
	BreakerOpenFor time.Duration `yaml:"breaker_open_for"`
}

// ServerConfig configures the resolver component.
type ServerConfig struct {
	// CacheMaxBytes is the memory budget of the entries that the component holds.
	CacheMaxBytes flagext.ByteSize `yaml:"cache_max_bytes"`

	// CacheTTL is how long an entry stays valid. Zero means entries do not expire.
	CacheTTL time.Duration `yaml:"cache_ttl"`

	// MaxFlights caps the flights that run at once. A flight builds one entry or reads one run
	// without the cache.
	MaxFlights int `yaml:"max_flights"`

	// MaxFlightsPerTenant caps the flights that run at once for one tenant.
	MaxFlightsPerTenant int `yaml:"max_flights_per_tenant"`

	// FlightQueueTimeout bounds how long a flight waits for a free slot. A flight that waits longer
	// fails with RESOURCE_EXHAUSTED. Zero means no bound.
	FlightQueueTimeout time.Duration `yaml:"flight_queue_timeout"`

	// FlightTimeout bounds how long a flight runs, to build its entry or to read its run without the
	// cache. Zero means no bound.
	FlightTimeout time.Duration `yaml:"flight_timeout"`

	// MaxConcurrentRequests caps the requests that the component serves at once. Zero disables the
	// cap.
	MaxConcurrentRequests int `yaml:"max_concurrent_requests"`

	// MaxConcurrentQueueTimeout bounds how long a request waits for a free slot. Zero means no bound.
	MaxConcurrentQueueTimeout time.Duration `yaml:"max_concurrent_queue_timeout"`
}

// RegisterFlags registers the flags of the config.
func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.Client.RegisterFlagsWithPrefix("dataobj-resolver.client.", f)
	cfg.Server.RegisterFlagsWithPrefix("dataobj-resolver.server.", f)

	skipFlags := []string{
		"dataobj-resolver.ring.num-tokens",
		"dataobj-resolver.ring.replication-factor",
	}
	cfg.Ring.RegisterFlagsWithPrefix("dataobj-resolver.", "collectors/", f, skipFlags...)
	f.IntVar(&cfg.Ring.NumTokens, "dataobj-resolver.ring.num-tokens", numTokens, "Number of tokens that each resolver instance owns in the ring.")
	f.IntVar(&cfg.Ring.ReplicationFactor, "dataobj-resolver.ring.replication-factor", defaultReplicationFactor, "Number of resolver instances that own each index run. The first owner serves the run. The others serve it when the first one fails.")
}

// RegisterFlagsWithPrefix registers the flags of the client config.
func (cfg *ClientConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&cfg.Enabled, prefix+"enabled", false, "Experimental: Resolve the index runs of data object queries in the resolver component. The querier reads a run itself when the component cannot, or when a query carries the tag resolver=local.")
	cfg.GRPCClientConfig.RegisterFlagsWithPrefix(prefix+"grpc", f)
	f.DurationVar(&cfg.CallIdleTimeout, prefix+"call-idle-timeout", 12*time.Minute, "Maximum time that the client waits for the next message of a call to a resolver instance. After this time the client tries the next owner of the runs, and then reads them itself. Each message resets the time. A healthy instance can take two times (-dataobj-resolver.server.flight-queue-timeout plus -dataobj-resolver.server.flight-timeout) for the first message of a run. When the instance limits its requests, add -dataobj-resolver.server.max-concurrent-queue-timeout. Keep this limit above that time. 0 means no limit.")
	f.IntVar(&cfg.MaxLocalFallbacks, prefix+"max-local-fallbacks", 64, "Maximum number of index runs that the querier reads itself at the same time when the resolver component cannot. 0 means no limit.")
	f.IntVar(&cfg.BreakerFailures, prefix+"breaker-failures", 5, "Number of consecutive failed calls to a resolver instance after which the client skips the instance. A call that the caller ends, or that the instance rejects as invalid or for another protocol version, or that reports a corrupt index, does not count. 0 disables the breaker.")
	f.DurationVar(&cfg.BreakerOpenFor, prefix+"breaker-open-for", 10*time.Second, "How long the client skips a resolver instance after the breaker opens.")
}

// RegisterFlagsWithPrefix registers the flags of the server config.
func (cfg *ServerConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	cfg.CacheMaxBytes = 2 << 30
	f.Var(&cfg.CacheMaxBytes, prefix+"cache-max-bytes", "Memory budget for the entries that the resolver holds. The resolver evicts the least recently used entries when it exceeds the budget.")
	f.DurationVar(&cfg.CacheTTL, prefix+"cache-ttl", 12*time.Hour, "How long an entry stays valid. The resolver rebuilds an expired entry when a request asks for it. An entry that nobody asks for stays in memory until the memory budget evicts it. 0 means entries do not expire.")
	f.IntVar(&cfg.MaxFlights, prefix+"max-flights", 64, "Maximum number of flights that run at the same time. A flight builds one entry or reads one index run without the cache. 0 means no limit.")
	f.IntVar(&cfg.MaxFlightsPerTenant, prefix+"max-flights-per-tenant", 32, "Maximum number of flights that run at the same time for one tenant. 0 means no limit.")
	f.DurationVar(&cfg.FlightQueueTimeout, prefix+"flight-queue-timeout", 30*time.Second, "Maximum time a flight waits for a free slot. After this time the request fails with RESOURCE_EXHAUSTED, and the querier tries another resolver instance. 0 means no limit.")
	f.DurationVar(&cfg.FlightTimeout, prefix+"flight-timeout", 5*time.Minute, "Maximum time a flight runs, to build its entry or to read one index run without the cache. The time that a flight waits for a free slot does not count. 0 means no limit.")
	f.IntVar(&cfg.MaxConcurrentRequests, prefix+"max-concurrent-requests", 0, "Maximum number of requests that the resolver serves at the same time. 0 disables the limit.")
	f.DurationVar(&cfg.MaxConcurrentQueueTimeout, prefix+"max-concurrent-queue-timeout", 5*time.Second, "Maximum time a request waits for a free slot when the resolver already serves -"+prefix+"max-concurrent-requests requests. After this time the request fails with RESOURCE_EXHAUSTED. 0 means no limit.")
}

// Validate returns an error when the config is not valid.
func (cfg *Config) Validate() error {
	if err := cfg.Client.Validate(); err != nil {
		return err
	}
	if err := cfg.Server.Validate(); err != nil {
		return err
	}
	if cfg.Ring.NumTokens < 1 {
		return errors.New("the number of tokens of the dataobj resolver ring must be at least 1")
	}
	if cfg.Ring.ReplicationFactor < 1 {
		return errors.New("the replication factor of the dataobj resolver ring must be at least 1")
	}
	return nil
}

// Validate returns an error when the config is not valid.
func (cfg *ClientConfig) Validate() error {
	if err := cfg.GRPCClientConfig.Validate(); err != nil {
		return err
	}
	if cfg.BreakerFailures > 0 && cfg.BreakerOpenFor <= 0 {
		return errors.New("the dataobj resolver client breaker open duration must be above 0 when the breaker is on")
	}
	if cfg.MaxLocalFallbacks < 0 {
		return errors.New("the dataobj resolver client max local fallbacks must be at least 0")
	}
	if cfg.BreakerFailures < 0 {
		return errors.New("the dataobj resolver client breaker failures must be at least 0")
	}
	if cfg.BreakerOpenFor < 0 {
		return errors.New("the dataobj resolver client breaker open duration must be at least 0")
	}
	if cfg.CallIdleTimeout < 0 {
		return errors.New("the dataobj resolver client call idle timeout must be at least 0")
	}
	return nil
}

// Validate returns an error when the config is not valid.
func (cfg *ServerConfig) Validate() error {
	if cfg.CacheMaxBytes == 0 {
		return errors.New("the dataobj resolver cache needs a memory budget above 0")
	}
	for name, value := range map[string]int{
		"max flights":             cfg.MaxFlights,
		"max flights per tenant":  cfg.MaxFlightsPerTenant,
		"max concurrent requests": cfg.MaxConcurrentRequests,
	} {
		if value < 0 {
			return fmt.Errorf("the dataobj resolver %s must be at least 0", name)
		}
	}
	for name, value := range map[string]time.Duration{
		"cache TTL":                    cfg.CacheTTL,
		"flight queue timeout":         cfg.FlightQueueTimeout,
		"flight timeout":               cfg.FlightTimeout,
		"max concurrent queue timeout": cfg.MaxConcurrentQueueTimeout,
	} {
		if value < 0 {
			return fmt.Errorf("the dataobj resolver %s must be at least 0", name)
		}
	}
	return nil
}

// RunResolverConfig returns the config of the run resolver of the component.
func (cfg *ServerConfig) RunResolverConfig() metastore.RunResolverConfig {
	return metastore.RunResolverConfig{
		Cache: metastore.RunEntryCacheConfig{
			MaxBytes:            int64(cfg.CacheMaxBytes),
			MaxFlights:          cfg.MaxFlights,
			MaxFlightsPerTenant: cfg.MaxFlightsPerTenant,
			QueueTimeout:        cfg.FlightQueueTimeout,
			FlightTimeout:       cfg.FlightTimeout,
			TTL:                 cfg.CacheTTL,
		},
	}
}
