package loki

import (
	"errors"
	"flag"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/grafana/dskit/flagext"

	"github.com/grafana/loki/v3/pkg/loki/common"
	"github.com/grafana/loki/v3/pkg/ruler/rulestore/local"
	"github.com/grafana/loki/v3/pkg/storage/bucket/filesystem"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util/cfg"
	loki_net "github.com/grafana/loki/v3/pkg/util/net"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
)

const versionFlag = "version"

// ConfigWrapper is a struct containing the Loki config along with other values that can be set on the command line
// for interacting with the config file or the application directly.
// ConfigWrapper implements cfg.DynamicCloneable, allowing configuration to be dynamically set based
// on the logic in ApplyDynamicConfig, which receives values set in config file
type ConfigWrapper struct {
	Config          `yaml:",inline"`
	printVersion    bool
	VerifyConfig    bool
	PrintConfig     bool
	ListTargets     bool
	LogConfig       bool
	ConfigFile      string
	ConfigExpandEnv bool
}

func PrintVersion(args []string) bool {
	pattern := regexp.MustCompile(`^-+` + versionFlag + `$`)
	for _, a := range args {
		if pattern.MatchString(a) {
			return true
		}
	}
	return false
}

func (c *ConfigWrapper) RegisterFlags(f *flag.FlagSet) {
	f.BoolVar(&c.printVersion, versionFlag, false, "Print this builds version information")
	f.BoolVar(&c.VerifyConfig, "verify-config", false, "Verify config file and exits")
	f.BoolVar(&c.PrintConfig, "print-config-stderr", false, "Dump the entire Loki config object to stderr")
	f.BoolVar(&c.ListTargets, "list-targets", false, "List available targets")
	f.BoolVar(&c.LogConfig, "log-config-reverse-order", false, "Dump the entire Loki config object at Info log "+
		"level with the order reversed, reversing the order makes viewing the entries easier in Grafana.")
	f.StringVar(&c.ConfigFile, "config.file", "config.yaml,config/config.yaml", "configuration file to load, can be a comma separated list of paths, first existing file will be used")
	f.BoolVar(&c.ConfigExpandEnv, "config.expand-env", false, "Expands ${var} in config according to the values of the environment variables.")
	c.Config.RegisterFlags(f)
}

// Clone takes advantage of pass-by-value semantics to return a distinct *Config.
// This is primarily used to parse a different flag set without mutating the original *Config.
func (c *ConfigWrapper) Clone() flagext.Registerer {
	return func(c ConfigWrapper) *ConfigWrapper {
		return &c
	}(*c)
}

const memberlistStr = "memberlist"

// ApplyDynamicConfig satisfies WithCommonCloneable interface, and applies all rules for setting Loki
// config values from the common section of the Loki config file.
// This method's purpose is to simplify Loki's config in an opinionated way so that Loki can be run
// with the minimal amount of config options for most use cases. It also aims to reduce redundancy where
// some values are set multiple times through the Loki config.
func (c *ConfigWrapper) ApplyDynamicConfig() cfg.Source {
	defaults := ConfigWrapper{}
	flagext.DefaultValues(&defaults)

	return func(dst cfg.Cloneable) error {
		r, ok := dst.(*ConfigWrapper)
		if !ok {
			return errors.New("dst is not a Loki ConfigWrapper")
		}

		// If nobody has defined any frontend address, scheduler address, or downstream url
		// we can default to using the query scheduler ring for scheduler discovery.
		if r.Worker.FrontendAddress == "" &&
			r.Worker.SchedulerAddress == "" &&
			r.Frontend.DownstreamURL == "" &&
			r.Frontend.FrontendV2.SchedulerAddress == "" {
			r.QueryScheduler.UseSchedulerRing = true
		}

		applyPathPrefixDefaults(r, &defaults)

		applyInstanceConfigs(r, &defaults)

		applyCommonReplicationFactor(r, &defaults)

		applyDynamicRingConfigs(r, &defaults)

		appendLoopbackInterface(r, &defaults)

		if err := applyTokensFilePath(r); err != nil {
			return err
		}

		if err := applyStorageConfig(r, &defaults); err != nil {
			return err
		}

		if i := lastTSDBConfig(r.SchemaConfig.Configs); i != len(r.SchemaConfig.Configs) {
			betterTSDBShipperDefaults(r)
		}

		applyEmbeddedCacheConfig(r)
		applyIngesterFinalSleep(r)
		applyIngesterReplicationFactor(r)
		applyIngesterDelegateStreamLimits(r, &defaults)
		applyLoglineKafkaConfig(r)
		applyLoglineIndexConfig(r)
		applyQuerierDataObjConfig(r)
		applyQueryRangeDataObjConfig(r)
		if err := applyCommonQuerierWorkerGRPCConfig(r, &defaults); err != nil {
			return err
		}

		return nil
	}
}

func lastConfigFor(configs []config.PeriodConfig, predicate func(config.PeriodConfig) bool) int {
	for i := len(configs) - 1; i >= 0; i-- {
		if predicate(configs[i]) {
			return i
		}
	}
	return len(configs)
}

func lastTSDBConfig(configs []config.PeriodConfig) int {
	return lastConfigFor(configs, func(p config.PeriodConfig) bool {
		return p.IndexType == types.IndexTypeTSDB
	})
}

// applyInstanceConfigs apply to Loki components instance-related configurations under the common
// config section.
//
// The list of components making usage of these instance-related configurations are: compactor's ring,
// ruler's ring, distributor's ring, ingester's ring, query scheduler's ring, the dataobj metastore gateway's ring,
// and the query frontend.
//
// The list of implement common configurations are:
// - "instance-addr", the address advertised to be used by other components.
// - "instance-interface-names", a list of net interfaces used when looking for addresses.
func applyInstanceConfigs(r, defaults *ConfigWrapper) {
	if !reflect.DeepEqual(r.Common.InstanceAddr, defaults.Common.InstanceAddr) {
		if reflect.DeepEqual(r.Common.Ring.InstanceAddr, defaults.Common.Ring.InstanceAddr) {
			r.Common.Ring.InstanceAddr = r.Common.InstanceAddr
		}
		r.Frontend.FrontendV2.Addr = r.Common.InstanceAddr
		r.IndexGateway.Ring.InstanceAddr = r.Common.InstanceAddr
		r.DataObj.MetastoreGateway.Ring.InstanceAddr = r.Common.InstanceAddr
		r.MemberlistKV.AdvertiseAddr = r.Common.InstanceAddr
	}

	if !reflect.DeepEqual(r.Common.InstanceInterfaceNames, defaults.Common.InstanceInterfaceNames) {
		if reflect.DeepEqual(r.Common.Ring.InstanceInterfaceNames, defaults.Common.Ring.InstanceInterfaceNames) {
			r.Common.Ring.InstanceInterfaceNames = r.Common.InstanceInterfaceNames
		}
		r.Frontend.FrontendV2.InfNames = r.Common.InstanceInterfaceNames
		r.IndexGateway.Ring.InstanceInterfaceNames = r.Common.InstanceInterfaceNames
		r.DataObj.MetastoreGateway.Ring.InstanceInterfaceNames = r.Common.InstanceInterfaceNames
	}
}

// applyCommonReplicationFactor apply the common replication factor to the Index Gateway and Bloom Gateway rings.
func applyCommonReplicationFactor(r, defaults *ConfigWrapper) {
	if !reflect.DeepEqual(r.Common.ReplicationFactor, defaults.Common.ReplicationFactor) {
		r.IndexGateway.Ring.ReplicationFactor = r.Common.ReplicationFactor
	}
}

// applyDynamicRingConfigs checks the current config and, depending on the given values, reuse ring configs accordingly.
//
// 1. Gives preference to any explicit ring config set. For instance, if the user explicitly configures Distributor's ring,
// that config will prevail. This rule is enforced by the fact that the config file and command line args are parsed
// again after the dynamic config has been applied, so will take higher precedence.
// 2. If no explicit ring config is set, use the common ring configured if provided.
// 3. If no common ring was provided, use the memberlist config if provided.
// 4. If no common ring or memberlist were provided, use the ingester's ring configuration.
//
// When using the ingester or common ring config, the loopback interface will be appended to the end of
// the list of default interface names.
func applyDynamicRingConfigs(r, defaults *ConfigWrapper) {
	if !reflect.DeepEqual(r.Common.Ring, defaults.Common.Ring) {
		// common ring is provided, use that for all rings, merging with
		// any specific configs provided for each ring
		applyConfigToRings(r, defaults, r.Common.Ring, true)
		return
	}

	// common ring not set, so use memberlist for all rings if set
	if len(r.MemberlistKV.JoinMembers) > 0 {
		applyMemberlistConfig(r)
	} else {
		// neither common ring nor memberlist set, use ingester ring configuration for all rings
		// that have not been configured. Don't merge any ingester ring configurations for rings
		// that deviate from the default in any way.
		ingesterRingCfg := lokiring.CortexLifecyclerConfigToRingConfig(r.Ingester.LifecyclerConfig)
		applyConfigToRings(r, defaults, ingesterRingCfg, false)
	}
}

// applyConfigToRings will reuse a given RingConfig everywhere else we have a ring configured.
// `mergeWithExisting` will be true when applying the common config, false when applying the ingester
// config. This decision was made since the ingester ring copying behavior is likely to be less intuitive,
// and was added as a stop-gap to prevent the new rings in 2.4 from breaking existing configs before 2.4 that only had an ingester
// ring defined. When `mergeWithExisting` is false, we will not apply any of the ring config to a ring that has
// any deviations from defaults. When mergeWithExisting is true, the ring config is overlaid on top of any specified
// derivations, with the derivations taking precedence.
func applyConfigToRings(r, defaults *ConfigWrapper, rc lokiring.RingConfig, mergeWithExisting bool) {
	// Ingester - mergeWithExisting is false when applying the ingester config, and we only want to
	// change ingester ring values when applying the common config, so there's no need for the DeepEqual
	// check here.
	if mergeWithExisting {
		r.Ingester.LifecyclerConfig.RingConfig.KVStore = rc.KVStore
		r.Ingester.LifecyclerConfig.HeartbeatPeriod = rc.HeartbeatPeriod
		r.Ingester.LifecyclerConfig.RingConfig.HeartbeatTimeout = rc.HeartbeatTimeout
		r.Ingester.LifecyclerConfig.TokensFilePath = rc.TokensFilePath
		r.Ingester.LifecyclerConfig.RingConfig.ZoneAwarenessEnabled = rc.ZoneAwarenessEnabled
		r.Ingester.LifecyclerConfig.ID = rc.InstanceID
		r.Ingester.LifecyclerConfig.InfNames = rc.InstanceInterfaceNames
		r.Ingester.LifecyclerConfig.Port = rc.InstancePort
		r.Ingester.LifecyclerConfig.Addr = rc.InstanceAddr
		r.Ingester.LifecyclerConfig.Zone = rc.InstanceZone
		r.Ingester.LifecyclerConfig.ListenPort = rc.ListenPort
		r.Ingester.LifecyclerConfig.ObservePeriod = rc.ObservePeriod
		r.Ingester.LifecyclerConfig.EnableInet6 = rc.EnableIPv6
		r.Ingester.KafkaIngestion.PartitionRingConfig.KVStore = rc.KVStore
	}

	if mergeWithExisting {
		r.Pattern.LifecyclerConfig.RingConfig.KVStore = rc.KVStore
		r.Pattern.LifecyclerConfig.HeartbeatPeriod = rc.HeartbeatPeriod
		r.Pattern.LifecyclerConfig.RingConfig.HeartbeatTimeout = rc.HeartbeatTimeout
		r.Pattern.LifecyclerConfig.TokensFilePath = rc.TokensFilePath
		r.Pattern.LifecyclerConfig.RingConfig.ZoneAwarenessEnabled = rc.ZoneAwarenessEnabled
		r.Pattern.LifecyclerConfig.ID = rc.InstanceID
		r.Pattern.LifecyclerConfig.InfNames = rc.InstanceInterfaceNames
		r.Pattern.LifecyclerConfig.Port = rc.InstancePort
		r.Pattern.LifecyclerConfig.Addr = rc.InstanceAddr
		r.Pattern.LifecyclerConfig.Zone = rc.InstanceZone
		r.Pattern.LifecyclerConfig.ListenPort = rc.ListenPort
		r.Pattern.LifecyclerConfig.ObservePeriod = rc.ObservePeriod
		r.Pattern.LifecyclerConfig.EnableInet6 = rc.EnableIPv6
	}

	// IngestLimits
	if mergeWithExisting || reflect.DeepEqual(r.IngestLimits.LifecyclerConfig.RingConfig, defaults.IngestLimits.LifecyclerConfig.RingConfig) {
		r.IngestLimits.LifecyclerConfig.RingConfig.KVStore = rc.KVStore
		r.IngestLimits.LifecyclerConfig.HeartbeatPeriod = rc.HeartbeatPeriod
		r.IngestLimits.LifecyclerConfig.RingConfig.HeartbeatTimeout = rc.HeartbeatTimeout
		r.IngestLimits.LifecyclerConfig.TokensFilePath = rc.TokensFilePath
		r.IngestLimits.LifecyclerConfig.RingConfig.ZoneAwarenessEnabled = rc.ZoneAwarenessEnabled
		r.IngestLimits.LifecyclerConfig.ID = rc.InstanceID
		r.IngestLimits.LifecyclerConfig.InfNames = rc.InstanceInterfaceNames
		r.IngestLimits.LifecyclerConfig.Port = rc.InstancePort
		r.IngestLimits.LifecyclerConfig.Addr = rc.InstanceAddr
		r.IngestLimits.LifecyclerConfig.Zone = rc.InstanceZone
		r.IngestLimits.LifecyclerConfig.ListenPort = rc.ListenPort
		r.IngestLimits.LifecyclerConfig.ObservePeriod = rc.ObservePeriod
		r.IngestLimits.LifecyclerConfig.EnableInet6 = rc.EnableIPv6
	}

	// IngestLimitsFrontend
	if mergeWithExisting || reflect.DeepEqual(r.IngestLimitsFrontend.LifecyclerConfig.RingConfig, defaults.IngestLimitsFrontend.LifecyclerConfig.RingConfig) {
		r.IngestLimitsFrontend.LifecyclerConfig.RingConfig.KVStore = rc.KVStore
		r.IngestLimitsFrontend.LifecyclerConfig.HeartbeatPeriod = rc.HeartbeatPeriod
		r.IngestLimitsFrontend.LifecyclerConfig.RingConfig.HeartbeatTimeout = rc.HeartbeatTimeout
		r.IngestLimitsFrontend.LifecyclerConfig.TokensFilePath = rc.TokensFilePath
		r.IngestLimitsFrontend.LifecyclerConfig.RingConfig.ZoneAwarenessEnabled = rc.ZoneAwarenessEnabled
		r.IngestLimitsFrontend.LifecyclerConfig.ID = rc.InstanceID
		r.IngestLimitsFrontend.LifecyclerConfig.InfNames = rc.InstanceInterfaceNames
		r.IngestLimitsFrontend.LifecyclerConfig.Port = rc.InstancePort
		r.IngestLimitsFrontend.LifecyclerConfig.Addr = rc.InstanceAddr
		r.IngestLimitsFrontend.LifecyclerConfig.Zone = rc.InstanceZone
		r.IngestLimitsFrontend.LifecyclerConfig.ListenPort = rc.ListenPort
		r.IngestLimitsFrontend.LifecyclerConfig.ObservePeriod = rc.ObservePeriod
		r.IngestLimitsFrontend.LifecyclerConfig.EnableInet6 = rc.EnableIPv6
	}

	// Distributor
	if mergeWithExisting || reflect.DeepEqual(r.Distributor.DistributorRing, defaults.Distributor.DistributorRing) {
		r.Distributor.DistributorRing.HeartbeatTimeout = rc.HeartbeatTimeout
		r.Distributor.DistributorRing.HeartbeatPeriod = rc.HeartbeatPeriod
		r.Distributor.DistributorRing.InstancePort = rc.InstancePort
		r.Distributor.DistributorRing.InstanceAddr = rc.InstanceAddr
		r.Distributor.DistributorRing.InstanceID = rc.InstanceID
		r.Distributor.DistributorRing.InstanceInterfaceNames = rc.InstanceInterfaceNames
		r.Distributor.DistributorRing.KVStore = rc.KVStore
		r.Distributor.DistributorRing.EnableIPv6 = rc.EnableIPv6
	}

	// Ruler
	if mergeWithExisting || reflect.DeepEqual(r.Ruler.Ring, defaults.Ruler.Ring) {
		r.Ruler.Ring.HeartbeatTimeout = rc.HeartbeatTimeout
		r.Ruler.Ring.HeartbeatPeriod = rc.HeartbeatPeriod
		r.Ruler.Ring.InstancePort = rc.InstancePort
		r.Ruler.Ring.InstanceAddr = rc.InstanceAddr
		r.Ruler.Ring.InstanceID = rc.InstanceID
		r.Ruler.Ring.InstanceInterfaceNames = rc.InstanceInterfaceNames
		r.Ruler.Ring.KVStore = rc.KVStore
		r.Ruler.Ring.EnableIPv6 = rc.EnableIPv6
	}

	// Query Scheduler
	if mergeWithExisting || reflect.DeepEqual(r.QueryScheduler.SchedulerRing, defaults.QueryScheduler.SchedulerRing) {
		r.QueryScheduler.SchedulerRing.HeartbeatTimeout = rc.HeartbeatTimeout
		r.QueryScheduler.SchedulerRing.HeartbeatPeriod = rc.HeartbeatPeriod
		r.QueryScheduler.SchedulerRing.InstancePort = rc.InstancePort
		r.QueryScheduler.SchedulerRing.InstanceAddr = rc.InstanceAddr
		r.QueryScheduler.SchedulerRing.InstanceID = rc.InstanceID
		r.QueryScheduler.SchedulerRing.InstanceInterfaceNames = rc.InstanceInterfaceNames
		r.QueryScheduler.SchedulerRing.InstanceZone = rc.InstanceZone
		r.QueryScheduler.SchedulerRing.ZoneAwarenessEnabled = rc.ZoneAwarenessEnabled
		r.QueryScheduler.SchedulerRing.KVStore = rc.KVStore
		r.QueryScheduler.SchedulerRing.EnableIPv6 = rc.EnableIPv6
	}

	// Compactor
	if mergeWithExisting || reflect.DeepEqual(r.CompactorConfig.CompactorRing, defaults.CompactorConfig.CompactorRing) {
		r.CompactorConfig.CompactorRing.HeartbeatTimeout = rc.HeartbeatTimeout
		r.CompactorConfig.CompactorRing.HeartbeatPeriod = rc.HeartbeatPeriod
		r.CompactorConfig.CompactorRing.InstancePort = rc.InstancePort
		r.CompactorConfig.CompactorRing.InstanceAddr = rc.InstanceAddr
		r.CompactorConfig.CompactorRing.InstanceID = rc.InstanceID
		r.CompactorConfig.CompactorRing.InstanceInterfaceNames = rc.InstanceInterfaceNames
		r.CompactorConfig.CompactorRing.InstanceZone = rc.InstanceZone
		r.CompactorConfig.CompactorRing.ZoneAwarenessEnabled = rc.ZoneAwarenessEnabled
		r.CompactorConfig.CompactorRing.KVStore = rc.KVStore
		r.CompactorConfig.CompactorRing.EnableIPv6 = rc.EnableIPv6
	}

	// IndexGateway
	if mergeWithExisting || reflect.DeepEqual(r.IndexGateway.Ring, defaults.IndexGateway.Ring) {
		r.IndexGateway.Ring.HeartbeatTimeout = rc.HeartbeatTimeout
		r.IndexGateway.Ring.HeartbeatPeriod = rc.HeartbeatPeriod
		r.IndexGateway.Ring.InstancePort = rc.InstancePort
		r.IndexGateway.Ring.InstanceAddr = rc.InstanceAddr
		r.IndexGateway.Ring.InstanceID = rc.InstanceID
		r.IndexGateway.Ring.InstanceInterfaceNames = rc.InstanceInterfaceNames
		r.IndexGateway.Ring.InstanceZone = rc.InstanceZone
		r.IndexGateway.Ring.ZoneAwarenessEnabled = rc.ZoneAwarenessEnabled
		r.IndexGateway.Ring.KVStore = rc.KVStore
		r.IndexGateway.Ring.EnableIPv6 = rc.EnableIPv6
	}

	// Dataobj metastore gateway
	if mergeWithExisting || reflect.DeepEqual(r.DataObj.MetastoreGateway.Ring, defaults.DataObj.MetastoreGateway.Ring) {
		r.DataObj.MetastoreGateway.Ring.HeartbeatTimeout = rc.HeartbeatTimeout
		r.DataObj.MetastoreGateway.Ring.HeartbeatPeriod = rc.HeartbeatPeriod
		r.DataObj.MetastoreGateway.Ring.InstancePort = rc.InstancePort
		r.DataObj.MetastoreGateway.Ring.InstanceAddr = rc.InstanceAddr
		r.DataObj.MetastoreGateway.Ring.InstanceID = rc.InstanceID
		r.DataObj.MetastoreGateway.Ring.InstanceInterfaceNames = rc.InstanceInterfaceNames
		r.DataObj.MetastoreGateway.Ring.InstanceZone = rc.InstanceZone
		r.DataObj.MetastoreGateway.Ring.ZoneAwarenessEnabled = rc.ZoneAwarenessEnabled
		r.DataObj.MetastoreGateway.Ring.KVStore = rc.KVStore
		r.DataObj.MetastoreGateway.Ring.EnableIPv6 = rc.EnableIPv6
	}
}

func applyTokensFilePath(cfg *ConfigWrapper) error {
	// Ingester
	f, err := tokensFile(cfg, "ingester.tokens")
	if err != nil {
		return err
	}
	cfg.Ingester.LifecyclerConfig.TokensFilePath = f

	// IngestLimits
	f, err = tokensFile(cfg, "ingestlimits.tokens")
	if err != nil {
		return err
	}
	cfg.IngestLimits.LifecyclerConfig.TokensFilePath = f

	// IngestLimitsFrontend
	f, err = tokensFile(cfg, "ingestlimitsfrontend.tokens")
	if err != nil {
		return err
	}
	cfg.IngestLimitsFrontend.LifecyclerConfig.TokensFilePath = f

	// Compactor
	f, err = tokensFile(cfg, "compactor.tokens")
	if err != nil {
		return err
	}
	cfg.CompactorConfig.CompactorRing.TokensFilePath = f

	// Query Scheduler
	f, err = tokensFile(cfg, "scheduler.tokens")
	if err != nil {
		return err
	}
	cfg.QueryScheduler.SchedulerRing.TokensFilePath = f

	// Index Gateway
	f, err = tokensFile(cfg, "indexgateway.tokens")
	if err != nil {
		return err
	}
	cfg.IndexGateway.Ring.TokensFilePath = f

	// Pattern
	f, err = tokensFile(cfg, "pattern.tokens")
	if err != nil {
		return err
	}
	cfg.Pattern.LifecyclerConfig.TokensFilePath = f

	return nil
}

// tokensFile will create a tokens file with the provided name in the common config /tokens directory
// if and only if:
// * the common config persist_tokens == true
// * the common config path_prefix is defined.
func tokensFile(cfg *ConfigWrapper, file string) (string, error) {
	if !cfg.Common.PersistTokens {
		return "", nil
	}
	if cfg.Common.PathPrefix == "" {
		return "", errors.New("if persist_tokens is true, path_prefix MUST be defined")
	}

	return cfg.Common.PathPrefix + "/" + file, nil
}

func applyPathPrefixDefaults(r, defaults *ConfigWrapper) {
	if r.Common.PathPrefix != "" {
		prefix := strings.TrimSuffix(r.Common.PathPrefix, "/")

		if r.Ruler.RulePath == defaults.Ruler.RulePath {
			r.Ruler.RulePath = fmt.Sprintf("%s/rules-temp", prefix)
		}

		if r.Ruler.WAL.Dir == defaults.Ruler.WAL.Dir {
			r.Ruler.WAL.Dir = fmt.Sprintf("%s/ruler-wal", prefix)
		}

		if r.Ingester.WAL.Dir == defaults.Ingester.WAL.Dir {
			r.Ingester.WAL.Dir = fmt.Sprintf("%s/wal", prefix)
		}

		if r.CompactorConfig.WorkingDirectory == defaults.CompactorConfig.WorkingDirectory {
			r.CompactorConfig.WorkingDirectory = fmt.Sprintf("%s/compactor", prefix)
		}
		if len(r.StorageConfig.BloomShipperConfig.WorkingDirectory) == 1 &&
			len(r.StorageConfig.BloomShipperConfig.WorkingDirectory) == len(defaults.StorageConfig.BloomShipperConfig.WorkingDirectory) &&
			r.StorageConfig.BloomShipperConfig.WorkingDirectory[0] == defaults.StorageConfig.BloomShipperConfig.WorkingDirectory[0] {
			_ = r.StorageConfig.BloomShipperConfig.WorkingDirectory.Set(fmt.Sprintf("%s/blooms", prefix))
		}
	}
}

// appendLoopbackInterface will append the loopback interface to the interface names used by the Loki components
// (ex: rings, v2 frontend, etc).
//
// The append won't occur for an specific component if an explicit list of net interface names is provided for that component.
func appendLoopbackInterface(cfg, defaults *ConfigWrapper) {
	loopbackIface, err := loki_net.LoopbackInterfaceName()
	if err != nil {
		return
	}

	if reflect.DeepEqual(cfg.Ingester.LifecyclerConfig.InfNames, defaults.Ingester.LifecyclerConfig.InfNames) {
		cfg.Ingester.LifecyclerConfig.InfNames = append(cfg.Ingester.LifecyclerConfig.InfNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.IngestLimits.LifecyclerConfig.InfNames, defaults.IngestLimits.LifecyclerConfig.InfNames) {
		cfg.IngestLimits.LifecyclerConfig.InfNames = append(cfg.IngestLimits.LifecyclerConfig.InfNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.IngestLimitsFrontend.LifecyclerConfig.InfNames, defaults.IngestLimitsFrontend.LifecyclerConfig.InfNames) {
		cfg.IngestLimitsFrontend.LifecyclerConfig.InfNames = append(cfg.IngestLimitsFrontend.LifecyclerConfig.InfNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.Pattern.LifecyclerConfig.InfNames, defaults.Pattern.LifecyclerConfig.InfNames) {
		cfg.Pattern.LifecyclerConfig.InfNames = append(cfg.Pattern.LifecyclerConfig.InfNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.Frontend.FrontendV2.InfNames, defaults.Frontend.FrontendV2.InfNames) {
		cfg.Frontend.FrontendV2.InfNames = append(cfg.Frontend.FrontendV2.InfNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.Distributor.DistributorRing.InstanceInterfaceNames, defaults.Distributor.DistributorRing.InstanceInterfaceNames) {
		cfg.Distributor.DistributorRing.InstanceInterfaceNames = append(cfg.Distributor.DistributorRing.InstanceInterfaceNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.Common.Ring.InstanceInterfaceNames, defaults.Common.Ring.InstanceInterfaceNames) {
		cfg.Common.Ring.InstanceInterfaceNames = append(cfg.Common.Ring.InstanceInterfaceNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.CompactorConfig.CompactorRing.InstanceInterfaceNames, defaults.CompactorConfig.CompactorRing.InstanceInterfaceNames) {
		cfg.CompactorConfig.CompactorRing.InstanceInterfaceNames = append(cfg.CompactorConfig.CompactorRing.InstanceInterfaceNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.QueryScheduler.SchedulerRing.InstanceInterfaceNames, defaults.QueryScheduler.SchedulerRing.InstanceInterfaceNames) {
		cfg.QueryScheduler.SchedulerRing.InstanceInterfaceNames = append(cfg.QueryScheduler.SchedulerRing.InstanceInterfaceNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.Ruler.Ring.InstanceInterfaceNames, defaults.Ruler.Ring.InstanceInterfaceNames) {
		cfg.Ruler.Ring.InstanceInterfaceNames = append(cfg.Ruler.Ring.InstanceInterfaceNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.IndexGateway.Ring.InstanceInterfaceNames, defaults.IndexGateway.Ring.InstanceInterfaceNames) {
		cfg.IndexGateway.Ring.InstanceInterfaceNames = append(cfg.IndexGateway.Ring.InstanceInterfaceNames, loopbackIface)
	}

	if reflect.DeepEqual(cfg.DataObj.MetastoreGateway.Ring.InstanceInterfaceNames, defaults.DataObj.MetastoreGateway.Ring.InstanceInterfaceNames) {
		cfg.DataObj.MetastoreGateway.Ring.InstanceInterfaceNames = append(cfg.DataObj.MetastoreGateway.Ring.InstanceInterfaceNames, loopbackIface)
	}
}

// applyMemberlistConfig will change the default ring configurations of all components to use memberlist.
// The idea here is that if a user explicitly configured the memberlist configuration section, they probably want to be using memberlist
// for all their ring configurations. Since a user can still explicitly override a specific ring configuration
// (for example, use consul for the distributor), it seems harmless to take a guess at better defaults here.
func applyMemberlistConfig(r *ConfigWrapper) {
	r.Ingester.LifecyclerConfig.RingConfig.KVStore.Store = memberlistStr
	r.IngestLimits.LifecyclerConfig.RingConfig.KVStore.Store = memberlistStr
	r.IngestLimitsFrontend.LifecyclerConfig.RingConfig.KVStore.Store = memberlistStr
	r.Pattern.LifecyclerConfig.RingConfig.KVStore.Store = memberlistStr
	r.Distributor.DistributorRing.KVStore.Store = memberlistStr
	r.Ruler.Ring.KVStore.Store = memberlistStr
	r.QueryScheduler.SchedulerRing.KVStore.Store = memberlistStr
	r.CompactorConfig.CompactorRing.KVStore.Store = memberlistStr
	r.IndexGateway.Ring.KVStore.Store = memberlistStr
	r.DataObj.MetastoreGateway.Ring.KVStore.Store = memberlistStr
}

var ErrTooManyStorageConfigs = errors.New("too many storage configs provided in the common config, please only define one storage backend")

// applyStorageConfig will attempt to apply a common storage config for either
// s3, gcs, azure, or swift to all the places we create a storage client.
// If any specific configs for an object storage client have been provided elsewhere in the
// configuration file, applyStorageConfig will not override them.
// If multiple storage configurations are provided, applyStorageConfig will return an error
func applyStorageConfig(cfg, defaults *ConfigWrapper) error {
	var applyConfig func(*ConfigWrapper)

	// only one config is allowed
	configsFound := 0

	filesystemDefaults := common.FilesystemConfig{}
	throwaway := flag.NewFlagSet("throwaway", flag.PanicOnError)
	filesystemDefaults.RegisterFlagsWithPrefix("", throwaway)

	// common.storage.filesystem requires special handling, because its structure differs from
	// storage_config.filesystem in the sense that it holds chunks and rules directories, rather
	// than a single directory.
	if !reflect.DeepEqual(cfg.Common.Storage.FSConfig, filesystemDefaults) {
		configsFound++

		// Although the common section specifies "filesystem", the ruler is
		// configured with "local".
		// The reason is that the ruler handles rules managed in a local directory
		// differntly than rules managed via the API where it stores them on object
		// storage.
		// The legacy RuleStore (configured via Ruler.StoreConfig) did not support
		// a "filesystem" object client, whereas the new RuleStore (configured via
		// RulerStorage) does support "filesystem".
		applyConfig = func(r *ConfigWrapper) {
			r.Ruler.StoreConfig.Type = "local"
			r.Ruler.StoreConfig.Local = local.Config{Directory: r.Common.Storage.FSConfig.RulesDirectory}

			r.RulerStorage.Backend = "local"
			r.RulerStorage.Local = local.Config{Directory: r.Common.Storage.FSConfig.RulesDirectory}
			r.RulerStorage.Filesystem = filesystem.Config{Directory: r.Common.Storage.FSConfig.RulesDirectory}

			r.StorageConfig.FSConfig.Directory = r.Common.Storage.FSConfig.ChunksDirectory
			r.StorageConfig.ObjectStore.Filesystem.Directory = r.Common.Storage.FSConfig.ChunksDirectory
		}
	}

	if !reflect.DeepEqual(cfg.Common.Storage.Azure, defaults.StorageConfig.AzureStorageConfig) {
		configsFound++
		applyConfig = func(r *ConfigWrapper) {
			r.Ruler.StoreConfig.Type = "azure"
			r.Ruler.StoreConfig.Azure = r.Common.Storage.Azure
			r.StorageConfig.AzureStorageConfig = r.Common.Storage.Azure
			r.StorageConfig.Hedging = r.Common.Storage.Hedging
		}
	}

	if !reflect.DeepEqual(cfg.Common.Storage.GCS, defaults.StorageConfig.GCSConfig) {
		configsFound++
		applyConfig = func(r *ConfigWrapper) {
			r.Ruler.StoreConfig.Type = "gcs"
			r.Ruler.StoreConfig.GCS = r.Common.Storage.GCS
			r.StorageConfig.GCSConfig = r.Common.Storage.GCS
			r.StorageConfig.Hedging = r.Common.Storage.Hedging
		}
	}

	if !reflect.DeepEqual(cfg.Common.Storage.S3, defaults.StorageConfig.S3Config) {
		configsFound++
		applyConfig = func(r *ConfigWrapper) {
			r.Ruler.StoreConfig.Type = "s3"
			r.Ruler.StoreConfig.S3 = r.Common.Storage.S3
			r.StorageConfig.S3Config = r.Common.Storage.S3
			r.StorageConfig.Hedging = r.Common.Storage.Hedging
		}
	}

	if !reflect.DeepEqual(cfg.Common.Storage.BOS, defaults.StorageConfig.BOSStorageConfig) {
		configsFound++
		applyConfig = func(r *ConfigWrapper) {
			r.Ruler.StoreConfig.Type = "bos"
			r.Ruler.StoreConfig.BOS = r.Common.Storage.BOS
			r.StorageConfig.BOSStorageConfig = r.Common.Storage.BOS
		}
	}

	if !reflect.DeepEqual(cfg.Common.Storage.Swift, defaults.StorageConfig.Swift) {
		configsFound++
		applyConfig = func(r *ConfigWrapper) {
			r.Ruler.StoreConfig.Type = "swift"
			r.Ruler.StoreConfig.Swift = r.Common.Storage.Swift
			r.StorageConfig.Swift = r.Common.Storage.Swift
			r.StorageConfig.Hedging = r.Common.Storage.Hedging
		}
	}

	if !reflect.DeepEqual(cfg.Common.Storage.AlibabaCloud, defaults.StorageConfig.AlibabaStorageConfig) {
		configsFound++
		applyConfig = func(r *ConfigWrapper) {
			r.Ruler.StoreConfig.Type = "alibaba"
			r.Ruler.StoreConfig.AlibabaCloud = r.Common.Storage.AlibabaCloud
			r.StorageConfig.AlibabaStorageConfig = r.Common.Storage.AlibabaCloud
		}
	}

	if !reflect.DeepEqual(cfg.Common.Storage.COS, defaults.StorageConfig.COSConfig) {
		configsFound++
		applyConfig = func(r *ConfigWrapper) {
			r.Ruler.StoreConfig.Type = "cos"
			r.Ruler.StoreConfig.COS = r.Common.Storage.COS
			r.StorageConfig.COSConfig = r.Common.Storage.COS
		}
	}

	if !reflect.DeepEqual(cfg.Common.Storage.ObjectStore, defaults.StorageConfig.ObjectStore.Config) {

		if !reflect.DeepEqual(cfg.Common.Storage.ObjectStore.S3, defaults.StorageConfig.ObjectStore.Config.S3) {
			configsFound++
			applyConfig = func(cw *ConfigWrapper) {
				cw.RulerStorage.Backend = "s3"
				cw.RulerStorage.StoragePrefix = cw.Common.Storage.ObjectStore.StoragePrefix
				cw.RulerStorage.S3 = cw.Common.Storage.ObjectStore.S3
				cw.StorageConfig.ObjectStore.Config.S3 = cw.Common.Storage.ObjectStore.S3
			}
		}
		if !reflect.DeepEqual(cfg.Common.Storage.ObjectStore.GCS, defaults.StorageConfig.ObjectStore.Config.GCS) {
			configsFound++
			applyConfig = func(cw *ConfigWrapper) {
				cw.RulerStorage.Backend = "gcs"
				cw.RulerStorage.StoragePrefix = cw.Common.Storage.ObjectStore.StoragePrefix
				cw.RulerStorage.GCS = cw.Common.Storage.ObjectStore.GCS
				cw.StorageConfig.ObjectStore.Config.GCS = cw.Common.Storage.ObjectStore.GCS
			}
		}
		if !reflect.DeepEqual(cfg.Common.Storage.ObjectStore.Azure, defaults.StorageConfig.ObjectStore.Config.Azure) {
			configsFound++
			applyConfig = func(cw *ConfigWrapper) {
				cw.RulerStorage.Backend = "azure"
				cw.RulerStorage.StoragePrefix = cw.Common.Storage.ObjectStore.StoragePrefix
				cw.RulerStorage.Azure = cw.Common.Storage.ObjectStore.Azure
				cw.StorageConfig.ObjectStore.Config.Azure = cw.Common.Storage.ObjectStore.Azure
			}
		}
		if !reflect.DeepEqual(cfg.Common.Storage.ObjectStore.Swift, defaults.StorageConfig.ObjectStore.Config.Swift) {
			configsFound++
			applyConfig = func(cw *ConfigWrapper) {
				cw.RulerStorage.Backend = "swift"
				cw.RulerStorage.StoragePrefix = cw.Common.Storage.ObjectStore.StoragePrefix
				cw.RulerStorage.Swift = cw.Common.Storage.ObjectStore.Swift
				cw.StorageConfig.ObjectStore.Config.Swift = cw.Common.Storage.ObjectStore.Swift
			}
		}
		if !reflect.DeepEqual(cfg.Common.Storage.ObjectStore.Filesystem, defaults.StorageConfig.ObjectStore.Config.Filesystem) {
			configsFound++
			applyConfig = func(cw *ConfigWrapper) {
				cw.RulerStorage.Backend = "filesystem"
				cw.RulerStorage.StoragePrefix = cw.Common.Storage.ObjectStore.StoragePrefix
				cw.RulerStorage.Filesystem = cw.Common.Storage.ObjectStore.Filesystem
				cw.StorageConfig.ObjectStore.Config.Filesystem = cw.Common.Storage.ObjectStore.Filesystem
			}
		}
		if !reflect.DeepEqual(cfg.Common.Storage.ObjectStore.Alibaba, defaults.StorageConfig.ObjectStore.Config.Alibaba) {
			configsFound++
			applyConfig = func(cw *ConfigWrapper) {
				cw.RulerStorage.Backend = "alibabacloud"
				cw.RulerStorage.StoragePrefix = cw.Common.Storage.ObjectStore.StoragePrefix
				cw.RulerStorage.Alibaba = cw.Common.Storage.ObjectStore.Alibaba
				cw.StorageConfig.ObjectStore.Config.Alibaba = cw.Common.Storage.ObjectStore.Alibaba
			}
		}
		if !reflect.DeepEqual(cfg.Common.Storage.ObjectStore.BOS, defaults.StorageConfig.ObjectStore.Config.BOS) {
			configsFound++
			applyConfig = func(cw *ConfigWrapper) {
				cw.RulerStorage.Backend = "bos"
				cw.RulerStorage.StoragePrefix = cw.Common.Storage.ObjectStore.StoragePrefix
				cw.RulerStorage.BOS = cw.Common.Storage.ObjectStore.BOS
				cw.StorageConfig.ObjectStore.Config.BOS = cw.Common.Storage.ObjectStore.BOS
			}
		}
	}

	if configsFound > 1 {
		return ErrTooManyStorageConfigs
	}

	if applyConfig != nil {
		applyConfig(cfg)
	}

	// Always apply common.storage.object_store.storage_prefix when it differs from defaults
	if cfg.Common.Storage.ObjectStore.StoragePrefix != defaults.StorageConfig.ObjectStore.StoragePrefix {
		cfg.StorageConfig.ObjectStore.StoragePrefix = cfg.Common.Storage.ObjectStore.StoragePrefix
	}

	// Always apply common.storage.congestion_control when it differs from defaults
	if !reflect.DeepEqual(cfg.Common.Storage.CongestionControl, defaults.StorageConfig.CongestionControl) {
		cfg.StorageConfig.CongestionControl = cfg.Common.Storage.CongestionControl
	}

	return nil
}

func betterTSDBShipperDefaults(cfg *ConfigWrapper) {
	if cfg.Common.PathPrefix != "" {
		prefix := strings.TrimSuffix(cfg.Common.PathPrefix, "/")

		if cfg.StorageConfig.TSDBShipperConfig.ActiveIndexDirectory == "" {
			cfg.StorageConfig.TSDBShipperConfig.ActiveIndexDirectory = fmt.Sprintf("%s/tsdb-shipper-active", prefix)
		}

		if cfg.StorageConfig.TSDBShipperConfig.CacheLocation == "" {
			cfg.StorageConfig.TSDBShipperConfig.CacheLocation = fmt.Sprintf("%s/tsdb-shipper-cache", prefix)
		}
	}
}

// applyEmbeddedCacheConfig turns on Embedded cache for the chunk store, query range results,
// index stats and volume results only if no other cache storage is configured (redis or memcache).
// Not applicable for the index queries cache or for the write dedupe cache.
func applyEmbeddedCacheConfig(r *ConfigWrapper) {
	chunkCacheConfig := r.ChunkStoreConfig.ChunkCacheConfig
	if !cache.IsCacheConfigured(chunkCacheConfig) {
		r.ChunkStoreConfig.ChunkCacheConfig.EmbeddedCache.Enabled = true
	}

	resultsCacheConfig := r.QueryRange.ResultsCacheConfig.CacheConfig
	if !cache.IsCacheConfigured(resultsCacheConfig) {
		r.QueryRange.ResultsCacheConfig.CacheConfig.EmbeddedCache.Enabled = true
	}

	indexStatsCacheConfig := r.QueryRange.StatsCacheConfig.CacheConfig
	if !cache.IsCacheConfigured(indexStatsCacheConfig) {
		prefix := indexStatsCacheConfig.Prefix
		// We use the same config as the query range results cache.
		r.QueryRange.StatsCacheConfig.CacheConfig = r.QueryRange.ResultsCacheConfig.CacheConfig
		r.QueryRange.StatsCacheConfig.CacheConfig.Prefix = prefix
	}

	volumeCacheConfig := r.QueryRange.VolumeCacheConfig.CacheConfig
	if !cache.IsCacheConfigured(volumeCacheConfig) {
		prefix := volumeCacheConfig.Prefix
		// We use the same config as the query range results cache.
		r.QueryRange.VolumeCacheConfig.CacheConfig = r.QueryRange.ResultsCacheConfig.CacheConfig
		r.QueryRange.VolumeCacheConfig.CacheConfig.Prefix = prefix
	}

	seriesCacheConfig := r.QueryRange.SeriesCacheConfig.CacheConfig
	if !cache.IsCacheConfigured(seriesCacheConfig) {
		prefix := seriesCacheConfig.Prefix
		r.QueryRange.SeriesCacheConfig.CacheConfig = r.QueryRange.ResultsCacheConfig.CacheConfig
		r.QueryRange.SeriesCacheConfig.CacheConfig.Prefix = prefix
	}

	labelsCacheConfig := r.QueryRange.LabelsCacheConfig.CacheConfig
	if !cache.IsCacheConfigured(labelsCacheConfig) {
		prefix := labelsCacheConfig.Prefix
		r.QueryRange.LabelsCacheConfig.CacheConfig = r.QueryRange.ResultsCacheConfig.CacheConfig
		r.QueryRange.LabelsCacheConfig.CacheConfig.Prefix = prefix
	}

	instantMetricCacheConfig := r.QueryRange.InstantMetricCacheConfig.CacheConfig
	if !cache.IsCacheConfigured(instantMetricCacheConfig) {
		prefix := instantMetricCacheConfig.Prefix
		r.QueryRange.InstantMetricCacheConfig.CacheConfig = r.QueryRange.ResultsCacheConfig.CacheConfig
		r.QueryRange.InstantMetricCacheConfig.CacheConfig.Prefix = prefix
	}
}

func applyIngesterFinalSleep(cfg *ConfigWrapper) {
	cfg.Ingester.LifecyclerConfig.FinalSleep = 0 * time.Second
}

func applyIngesterReplicationFactor(cfg *ConfigWrapper) {
	cfg.Ingester.LifecyclerConfig.RingConfig.ReplicationFactor = cfg.Common.ReplicationFactor
}

// applyIngesterDelegateStreamLimits turns the deprecated ingester-wide setting into the default
// of the per-tenant limit. DynamicUnmarshal re-applies the config file and the command line
// after this step, so an explicitly configured per-tenant limit keeps precedence over the
// deprecated setting, and per-tenant runtime overrides keep precedence over both.
func applyIngesterDelegateStreamLimits(r, defaults *ConfigWrapper) {
	if r.LimitsConfig.DelegateStreamLimits != defaults.LimitsConfig.DelegateStreamLimits {
		return
	}
	r.LimitsConfig.DelegateStreamLimits = r.Ingester.DelegateStreamLimits
}

func applyCommonQuerierWorkerGRPCConfig(cfg, defaults *ConfigWrapper) error {
	usingNewFrontendCfg := !reflect.DeepEqual(cfg.Worker.NewQueryFrontendGRPCClientConfig, defaults.Worker.NewQueryFrontendGRPCClientConfig)
	usingNewSchedulerCfg := !reflect.DeepEqual(cfg.Worker.QuerySchedulerGRPCClientConfig, defaults.Worker.QuerySchedulerGRPCClientConfig)
	usingOldFrontendCfg := !reflect.DeepEqual(cfg.Worker.OldQueryFrontendGRPCClientConfig, defaults.Worker.OldQueryFrontendGRPCClientConfig)

	if usingOldFrontendCfg {
		if usingNewFrontendCfg || usingNewSchedulerCfg {
			return fmt.Errorf("both `grpc_client_config` and (`query_frontend_grpc_client` or `query_scheduler_grpc_client`) are set at the same time. Please use only `query_frontend_grpc_client` and `query_scheduler_grpc_client`")
		}
		cfg.Worker.NewQueryFrontendGRPCClientConfig = cfg.Worker.OldQueryFrontendGRPCClientConfig
		cfg.Worker.QuerySchedulerGRPCClientConfig = cfg.Worker.OldQueryFrontendGRPCClientConfig
	}

	return nil
}

// applyLoglineIndexConfig copies the shared logline.index section into the
// index builder.
func applyLoglineIndexConfig(r *ConfigWrapper) {
	r.Logline.Builder.Index = r.Logline.Index
}

// applyLoglineKafkaConfig fills the logline index builder's unset Kafka fields
// from the root kafka_config.
func applyLoglineKafkaConfig(r *ConfigWrapper) {
	r.Logline.Builder.Kafka.ApplyDefaultsFrom(r.KafkaConfig)
}

// applyQuerierDataObjConfig copies the data-object settings the querier reads, which have no
// flag or YAML key of their own in the querier config.
func applyQuerierDataObjConfig(r *ConfigWrapper) {
	r.Querier.DataObjEnabled = r.DataObj.Enabled
	r.Querier.DataObjStorageLag = r.DataObj.StorageLag
}

// applyQueryRangeDataObjConfig copies Enabled and StorageLag of the data-object config into the
// query range config, which has no flag or YAML key for these fields.
func applyQueryRangeDataObjConfig(r *ConfigWrapper) {
	r.QueryRange.DataObjEnabled = r.DataObj.Enabled
	r.QueryRange.DataObjStorageLag = r.DataObj.StorageLag
}
