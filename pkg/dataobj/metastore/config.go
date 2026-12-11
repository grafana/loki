package metastore

import (
	"flag"
	"time"

	"github.com/grafana/dskit/grpcclient"
)

// Config is the configuration block for the metastore settings.
type Config struct {
	TOCResolver            TOCResolverConfig            `yaml:"toc_resolver" category:"experimental"`
	SectionsResolverCache  SectionsResolverCacheConfig  `yaml:"sections_resolver_cache" category:"experimental"`
	RemoteSectionsResolver RemoteSectionsResolverConfig `yaml:"remote_sections_resolver" category:"experimental" doc:"description=Experimental: Configures how the metastore resolves the logs sections of index runs via the dataobj-metastore-gateway."`
}

// RegisterFlags registers the flags for the metastore settings.
func (c *Config) RegisterFlags(f *flag.FlagSet) {
	c.TOCResolver.RegisterFlagsWithPrefix("dataobj-metastore.toc-resolver.", f)
	c.SectionsResolverCache.RegisterFlagsWithPrefix("dataobj-metastore.sections-resolver-cache.", f)
	c.RemoteSectionsResolver.RegisterFlagsWithPrefix("dataobj-metastore.remote-sections-resolver.", f)
}

// Validate returns an error when the settings are invalid. storageLag is the delay after which data objects hold all the
// data.
func (c *Config) Validate(storageLag time.Duration) error {
	if err := c.TOCResolver.Validate(storageLag); err != nil {
		return err
	}
	if err := c.SectionsResolverCache.Validate(); err != nil {
		return err
	}
	return c.RemoteSectionsResolver.Validate()
}

// RemoteSectionsResolverConfig configures how an [ObjectMetastore] resolves the sections of index
// runs with a [RemoteSectionsResolver]. The resolver is the dataobj-metastore-gateway.
type RemoteSectionsResolverConfig struct {
	// Enabled makes the metastore of a querier resolve the sections of index runs via the gateways.
	// The metastore does not read an index run itself then, so a resolution fails when the gateways
	// cannot resolve a run. The metastore ignores the other settings while it is off.
	Enabled bool `yaml:"enabled" category:"experimental"`

	// GRPCClientConfig configures the connections to the gateways.
	GRPCClientConfig grpcclient.Config `yaml:"grpc_client_config" category:"experimental" doc:"description=Experimental: Configures the gRPC connections from the metastore to the dataobj-metastore-gateways."`
}

// RegisterFlagsWithPrefix registers the flags of the remote sections resolver with the given
// prefix. The description of each flag starts with "Experimental:".
func (c *RemoteSectionsResolverConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&c.Enabled, prefix+"enabled", false, "Experimental: Resolve the logs sections of the index runs that a data object query reads via the dataobj-metastore-gateway. The metastore finds the gateways in the ring that -dataobj.metastore-gateway.ring.* configures. It does not read an index run itself, so a query fails when the gateways cannot resolve a run. It has no effect unless -dataobj.enabled is set.")

	grpcFlags := flag.NewFlagSet("", flag.ContinueOnError)
	c.GRPCClientConfig.RegisterFlagsWithPrefix(prefix+"grpc", grpcFlags)
	grpcFlags.VisitAll(func(grpcFlag *flag.Flag) {
		f.Var(grpcFlag.Value, grpcFlag.Name, "Experimental: "+grpcFlag.Usage)
	})
}

// Validate returns an error when the settings are not valid. It accepts any settings while the
// remote sections resolver is off.
func (c *RemoteSectionsResolverConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	return c.GRPCClientConfig.Validate()
}
