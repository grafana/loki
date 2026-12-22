package gateway

import (
	"flag"
	"testing"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"
)

const flagPrefix = "-" + ringFlagPrefix

func TestRingConfig_Validate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name: "accepts the default config",
		},
		{
			name: "accepts zone awareness without an instance zone and without a list of zones",
			mutate: func(cfg *Config) {
				cfg.Ring.ZoneAwarenessEnabled = true
			},
		},
		{
			name: "accepts an instance ID that does not end with a number",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-5f7d9c-abcde"
			},
		},
		{
			name:    "rejects a heartbeat timeout of 0",
			mutate:  func(cfg *Config) { cfg.Ring.HeartbeatTimeout = 0 },
			wantErr: flagPrefix + "heartbeat-timeout must be greater than 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newDefaultConfig()
			if tc.mutate != nil {
				tc.mutate(&cfg)
			}

			err := cfg.Ring.Validate()

			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestRingConfig_ValidateServer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:   "accepts an instance ID that ends with a number",
			mutate: func(cfg *Config) { cfg.Ring.InstanceID = "gateway-12" },
		},
		{
			name:   "accepts the largest instance number",
			mutate: func(cfg *Config) { cfg.Ring.InstanceID = "gateway-1000" },
		},
		{
			name: "accepts an instance zone that is in the list of zones",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.ZoneAwarenessEnabled = true
				cfg.Ring.InstanceZone = "zone-b"
				cfg.Ring.SpreadMinimizingZones = []string{"zone-a", "zone-b"}
			},
		},
		{
			name: "accepts 8 zones",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.InstanceZone = "zone-8"
				cfg.Ring.SpreadMinimizingZones = []string{"zone-1", "zone-2", "zone-3", "zone-4", "zone-5", "zone-6", "zone-7", "zone-8"}
			},
		},
		{
			name: "rejects a heartbeat timeout of 0",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.HeartbeatTimeout = 0
			},
			wantErr: flagPrefix + "heartbeat-timeout must be greater than 0",
		},
		{
			name: "rejects a heartbeat period of 0",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.HeartbeatPeriod = 0
			},
			wantErr: flagPrefix + "heartbeat-period must be greater than 0",
		},
		{
			name: "rejects a heartbeat period that is not less than the heartbeat timeout",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.HeartbeatPeriod = cfg.Ring.HeartbeatTimeout
			},
			wantErr: flagPrefix + "heartbeat-period must be less than " + flagPrefix + "heartbeat-timeout",
		},
		{
			name:    "rejects an instance ID that does not end with a number",
			mutate:  func(cfg *Config) { cfg.Ring.InstanceID = "gateway-5f7d9c-abcde" },
			wantErr: flagPrefix + `instance-id "gateway-5f7d9c-abcde" must end with a dash and a number, for example gateway-0`,
		},
		{
			name:    "rejects an instance ID that has a number but no dash",
			mutate:  func(cfg *Config) { cfg.Ring.InstanceID = "gateway0" },
			wantErr: flagPrefix + `instance-id "gateway0" must end with a dash and a number, for example gateway-0`,
		},
		{
			name:    "rejects an instance number above the largest instance number",
			mutate:  func(cfg *Config) { cfg.Ring.InstanceID = "gateway-1001" },
			wantErr: flagPrefix + `instance-id "gateway-1001" must end with a number of at most 1000`,
		},
		{
			name:    "rejects an instance number that does not fit in 32 bits",
			mutate:  func(cfg *Config) { cfg.Ring.InstanceID = "gateway-99999999999999999999" },
			wantErr: flagPrefix + `instance-id "gateway-99999999999999999999" must end with a number of at most 1000`,
		},
		{
			name: "rejects zone awareness without an instance zone",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.ZoneAwarenessEnabled = true
				cfg.Ring.SpreadMinimizingZones = []string{"zone-a", "zone-b"}
			},
			wantErr: flagPrefix + "instance-availability-zone is required when " + flagPrefix + "zone-awareness-enabled is true",
		},
		{
			name: "rejects an instance zone without a list of zones",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.InstanceZone = "zone-a"
			},
			wantErr: flagPrefix + "spread-minimizing-zones is required when " + flagPrefix + "instance-availability-zone is set",
		},
		{
			name: "rejects a list of zones without an instance zone",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.SpreadMinimizingZones = []string{"zone-a", "zone-b"}
			},
			wantErr: flagPrefix + "instance-availability-zone is required when " + flagPrefix + "spread-minimizing-zones is set",
		},
		{
			name: "rejects an instance zone that is not in the list of zones",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.InstanceZone = "zone-c"
				cfg.Ring.SpreadMinimizingZones = []string{"zone-a", "zone-b"}
			},
			wantErr: flagPrefix + `instance-availability-zone "zone-c" is not in ` + flagPrefix + `spread-minimizing-zones "zone-a,zone-b"`,
		},
		{
			name: "rejects an empty zone in the list of zones",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.InstanceZone = "zone-a"
				cfg.Ring.SpreadMinimizingZones = []string{"zone-a", "", "zone-b"}
			},
			wantErr: flagPrefix + `spread-minimizing-zones "zone-a,,zone-b" has a zone that is empty or has spaces around it`,
		},
		{
			name: "rejects a zone with spaces around it in the list of zones",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.InstanceZone = "zone-a"
				cfg.Ring.SpreadMinimizingZones = []string{"zone-a", " zone-b"}
			},
			wantErr: flagPrefix + `spread-minimizing-zones "zone-a, zone-b" has a zone that is empty or has spaces around it`,
		},
		{
			name: "rejects a zone that appears more than once in the list of zones",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.InstanceZone = "zone-a"
				cfg.Ring.SpreadMinimizingZones = []string{"zone-a", "zone-b", "zone-a"}
			},
			wantErr: flagPrefix + `spread-minimizing-zones "zone-a,zone-b,zone-a" has the zone "zone-a" more than once`,
		},
		{
			name: "rejects more than 8 zones",
			mutate: func(cfg *Config) {
				cfg.Ring.InstanceID = "gateway-0"
				cfg.Ring.InstanceZone = "zone-1"
				cfg.Ring.SpreadMinimizingZones = []string{"zone-1", "zone-2", "zone-3", "zone-4", "zone-5", "zone-6", "zone-7", "zone-8", "zone-9"}
			},
			wantErr: "number of zones 9 is not correct: it must be greater than 0 and less or equal than 8",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newDefaultConfig()
			tc.mutate(&cfg)

			_, err := cfg.Ring.validateServer()

			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestConfig_RegisterFlags(t *testing.T) {
	t.Run("registers the flags that the validation errors name", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var cfg Config
		cfg.RegisterFlags(fs)

		for _, name := range []string{
			"heartbeat-period",
			"heartbeat-timeout",
			"zone-awareness-enabled",
			"spread-minimizing-zones",
			"instance-id",
			"instance-availability-zone",
		} {
			require.NotNil(t, fs.Lookup(ringFlagPrefix+name), name)
		}
	})
}

func newDefaultConfig() Config {
	var cfg Config
	flagext.DefaultValues(&cfg)
	return cfg
}
