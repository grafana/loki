package gateway

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/netutil"
	"github.com/grafana/dskit/ring"

	util_flagext "github.com/grafana/loki/v3/pkg/util/flagext"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
)

const (
	ringFlagPrefix = "dataobj.metastore-gateway.ring."

	// maxInstanceNumber is the largest number that an instance ID can end with.
	// The token generator takes time and memory in proportion to the instance
	// number. At 1000 it allocates about 30 MB.
	maxInstanceNumber = 1000
)

var instanceNumberRegexp = regexp.MustCompile(`^.*-(\d+)$`)

// Config configures the dataobj-metastore-gateway.
type Config struct {
	Ring RingConfig `yaml:"ring" category:"experimental" doc:"description=Defines the ring of the dataobj-metastore-gateway. The gateways register in it. This block supports inheriting configuration from the common ring section."`
}

// RegisterFlags registers the flags of the gateway. The description of each flag starts with
// "Experimental:".
func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	util_flagext.RegisterExperimental(f, cfg.Ring.RegisterFlags)
}

// ValidateServer returns an error when an option is not valid for a gateway.
func (cfg *Config) ValidateServer() error {
	_, err := cfg.Ring.validateServer()
	return err
}

// RingConfig is the subset of the ring options that the gateway exposes.
//
// These settings are fixed, so they have no option:
//   - Each gateway has 512 spread-minimizing tokens.
//   - A gateway keeps no tokens file, because the token generator gives the same tokens at each start.
//   - A gateway leaves the ring on shutdown.
//   - A running gateway removes each gateway whose last heartbeat is older than 10 heartbeat timeouts.
//   - The replication factor is 3.
type RingConfig struct {
	KVStore              kv.Config     `yaml:"kvstore" category:"experimental" doc:"description=The key-value store of the ring. The gateways and the processes that read the ring must use the same store and prefix."`
	HeartbeatPeriod      time.Duration `yaml:"heartbeat_period" category:"experimental"`
	HeartbeatTimeout     time.Duration `yaml:"heartbeat_timeout" category:"experimental"`
	ZoneAwarenessEnabled bool          `yaml:"zone_awareness_enabled" category:"experimental"`

	SpreadMinimizingZones flagext.StringSliceCSV `yaml:"spread_minimizing_zones" category:"experimental"`

	InstanceID             string   `yaml:"instance_id" category:"experimental" doc:"default=<hostname>"`
	InstanceInterfaceNames []string `yaml:"instance_interface_names" category:"experimental" doc:"default=[<private network interfaces>]"`
	InstancePort           int      `yaml:"instance_port" category:"experimental"`
	InstanceAddr           string   `yaml:"instance_addr" category:"experimental"`
	InstanceZone           string   `yaml:"instance_availability_zone" category:"experimental"`
	EnableIPv6             bool     `yaml:"instance_enable_ipv6" category:"experimental"`

	// ListenPort is the gRPC listen port. The instance advertises it when InstancePort is 0.
	ListenPort int `yaml:"-"`
}

// RegisterFlags registers the flags of the ring.
func (cfg *RingConfig) RegisterFlags(f *flag.FlagSet) {
	hostname, err := os.Hostname()
	if err != nil {
		level.Error(util_log.Logger).Log("msg", "failed to get hostname", "err", err)
		os.Exit(1)
	}

	cfg.KVStore.RegisterFlagsWithPrefix(ringFlagPrefix, "collectors/", f)
	f.DurationVar(&cfg.HeartbeatPeriod, ringFlagPrefix+"heartbeat-period", 15*time.Second, "How often a gateway sends a heartbeat to the ring. Must be greater than 0 and less than the heartbeat timeout.")
	f.DurationVar(&cfg.HeartbeatTimeout, ringFlagPrefix+"heartbeat-timeout", time.Minute, "The heartbeat timeout after which a gateway is unhealthy in the ring. A running gateway removes from the ring each gateway whose last heartbeat is older than 10 times this timeout. Must be greater than 0. Use the same value on the gateways and on the processes that read the ring.")
	f.BoolVar(&cfg.ZoneAwarenessEnabled, ringFlagPrefix+"zone-awareness-enabled", false, "True to choose the gateways that own the same index objects from different availability zones. Use the same value on the gateways and on the processes that read the ring.")
	f.Var(&cfg.SpreadMinimizingZones, ringFlagPrefix+"spread-minimizing-zones", "Comma-separated list of the zones of the ring, from 1 to 8 zones. The list must be the same on all gateways and must include the zone of each gateway. The gateways derive their tokens from the position of their zone in the sorted list. Required on a gateway that has an instance availability zone.")

	cfg.InstanceInterfaceNames = netutil.PrivateNetworkInterfacesWithFallback([]string{"eth0", "en0"}, util_log.Logger)
	f.Var((*flagext.StringSlice)(&cfg.InstanceInterfaceNames), ringFlagPrefix+"instance-interface-names", "Name of network interface to read address from.")
	f.StringVar(&cfg.InstanceAddr, ringFlagPrefix+"instance-addr", "", "IP address to advertise in the ring.")
	f.IntVar(&cfg.InstancePort, ringFlagPrefix+"instance-port", 0, "Port to advertise in the ring (defaults to server.grpc-listen-port).")
	f.StringVar(&cfg.InstanceID, ringFlagPrefix+"instance-id", hostname, "Instance ID to register in the ring. The ID must end with a dash and a number from 0 to 1000, for example gateway-0. The tokens of the gateway depend on this number and on its zone, so each gateway in a zone needs its own number.")
	f.StringVar(&cfg.InstanceZone, ringFlagPrefix+"instance-availability-zone", "", "The availability zone where this gateway runs. Required when zone awareness is enabled or when the list of zones is set.")
	f.BoolVar(&cfg.EnableIPv6, ringFlagPrefix+"instance-enable-ipv6", false, "Enable using an IPv6 instance address.")
}

// Validate returns an error when an option is not valid for a ring client.
func (cfg *RingConfig) Validate() error {
	// A timeout of 0 makes every gateway unhealthy for a ring client. It also
	// makes the forget period 0. Then each heartbeat of a gateway removes all
	// other gateways from the ring.
	if cfg.HeartbeatTimeout <= 0 {
		return fmt.Errorf("-%sheartbeat-timeout must be greater than 0", ringFlagPrefix)
	}
	return nil
}

// validateServer returns the generator of the 512 tokens of the gateway. It
// returns an error when an option is not valid for a gateway. It includes the
// checks of Validate.
//
// The tokens depend on the number at the end of the instance ID. They also
// depend on the position of the instance zone in the sorted list of zones. Two
// instance IDs with the same number and zone get the same tokens, whatever text
// comes before the number.
func (cfg *RingConfig) validateServer() (*ring.SpreadMinimizingTokenGenerator, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.HeartbeatPeriod <= 0 {
		return nil, fmt.Errorf("-%sheartbeat-period must be greater than 0", ringFlagPrefix)
	}
	if cfg.HeartbeatPeriod >= cfg.HeartbeatTimeout {
		return nil, fmt.Errorf("-%sheartbeat-period must be less than -%sheartbeat-timeout", ringFlagPrefix, ringFlagPrefix)
	}
	if cfg.ZoneAwarenessEnabled && cfg.InstanceZone == "" {
		return nil, fmt.Errorf("-%sinstance-availability-zone is required when -%szone-awareness-enabled is true", ringFlagPrefix, ringFlagPrefix)
	}

	match := instanceNumberRegexp.FindStringSubmatch(cfg.InstanceID)
	if match == nil {
		return nil, fmt.Errorf("-%sinstance-id %q must end with a dash and a number, for example gateway-0", ringFlagPrefix, cfg.InstanceID)
	}
	if number, err := strconv.ParseUint(match[1], 10, 32); err != nil || number > maxInstanceNumber {
		return nil, fmt.Errorf("-%sinstance-id %q must end with a number of at most %d", ringFlagPrefix, cfg.InstanceID, maxInstanceNumber)
	}

	zones := cfg.SpreadMinimizingZones
	switch {
	case len(zones) == 0 && cfg.InstanceZone != "":
		return nil, fmt.Errorf("-%sspread-minimizing-zones is required when -%sinstance-availability-zone is set", ringFlagPrefix, ringFlagPrefix)
	case len(zones) > 0 && cfg.InstanceZone == "":
		return nil, fmt.Errorf("-%sinstance-availability-zone is required when -%sspread-minimizing-zones is set", ringFlagPrefix, ringFlagPrefix)
	}
	seen := make(map[string]struct{}, len(zones))
	for _, zone := range zones {
		if zone == "" || zone != strings.TrimSpace(zone) {
			return nil, fmt.Errorf("-%sspread-minimizing-zones %q has a zone that is empty or has spaces around it", ringFlagPrefix, zones.String())
		}
		if _, found := seen[zone]; found {
			return nil, fmt.Errorf("-%sspread-minimizing-zones %q has the zone %q more than once", ringFlagPrefix, zones.String(), zone)
		}
		seen[zone] = struct{}{}
	}
	if len(zones) > 0 && !slices.Contains(zones, cfg.InstanceZone) {
		return nil, fmt.Errorf("-%sinstance-availability-zone %q is not in -%sspread-minimizing-zones %q", ringFlagPrefix, cfg.InstanceZone, ringFlagPrefix, zones.String())
	}

	// Without a zone and without a list, the ring has one unnamed zone.
	if len(zones) == 0 {
		zones = []string{""}
	}
	return ring.NewSpreadMinimizingTokenGenerator(cfg.InstanceID, cfg.InstanceZone, zones, false)
}

func (cfg *RingConfig) toRingManagerConfig() lokiring.RingConfig {
	return lokiring.RingConfig{
		KVStore:                cfg.KVStore,
		HeartbeatPeriod:        cfg.HeartbeatPeriod,
		HeartbeatTimeout:       cfg.HeartbeatTimeout,
		ZoneAwarenessEnabled:   cfg.ZoneAwarenessEnabled,
		InstanceID:             cfg.InstanceID,
		InstanceInterfaceNames: cfg.InstanceInterfaceNames,
		InstancePort:           cfg.InstancePort,
		InstanceAddr:           cfg.InstanceAddr,
		InstanceZone:           cfg.InstanceZone,
		EnableIPv6:             cfg.EnableIPv6,
		ListenPort:             cfg.ListenPort,
	}
}
