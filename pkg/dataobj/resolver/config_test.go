package resolver

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfig_RegisterFlags(t *testing.T) {
	t.Run("disables the client by default", func(t *testing.T) {
		require.False(t, newTestConfig(t).Client.Enabled)
	})

	t.Run("enables the client with its flag", func(t *testing.T) {
		require.True(t, newTestConfig(t, "-dataobj-resolver.client.enabled=true").Client.Enabled)
	})

	t.Run("defaults to two owners for each run", func(t *testing.T) {
		cfg := newTestConfig(t)

		require.Equal(t, defaultReplicationFactor, cfg.Ring.ReplicationFactor)
		require.Equal(t, numTokens, cfg.Ring.NumTokens)
	})

	t.Run("defaults the call idle timeout above the longest wait for the first message of a run", func(t *testing.T) {
		cfg := newTestConfig(t)

		longestWait := 2*(cfg.Server.FlightQueueTimeout+cfg.Server.FlightTimeout) + cfg.Server.MaxConcurrentQueueTimeout
		require.Greater(t, cfg.Client.CallIdleTimeout, longestWait)
	})
}

func TestConfig_Validate(t *testing.T) {
	t.Run("accepts the default config", func(t *testing.T) {
		cfg := newTestConfig(t)

		require.NoError(t, cfg.Validate())
	})

	for name, args := range map[string][]string{
		"rejects a cache without memory":                          {"-dataobj-resolver.server.cache-max-bytes=0"},
		"rejects a negative flight cap":                           {"-dataobj-resolver.server.max-flights=-1"},
		"rejects a negative queue timeout":                        {"-dataobj-resolver.server.flight-queue-timeout=-1s"},
		"rejects a negative fallback cap":                         {"-dataobj-resolver.client.max-local-fallbacks=-1"},
		"rejects a negative breaker setting":                      {"-dataobj-resolver.client.breaker-failures=-1"},
		"rejects a ring without an owner":                         {"-dataobj-resolver.ring.replication-factor=0"},
		"rejects a negative breaker duration":                     {"-dataobj-resolver.client.breaker-open-for=-1s"},
		"rejects a breaker that opens for no time":                {"-dataobj-resolver.client.breaker-failures=3", "-dataobj-resolver.client.breaker-open-for=0"},
		"rejects a negative call idle timeout":                    {"-dataobj-resolver.client.call-idle-timeout=-1s"},
		"rejects a negative limit on the concurrent requests":     {"-dataobj-resolver.server.max-concurrent-requests=-1"},
		"rejects a negative timeout of the concurrent queue wait": {"-dataobj-resolver.server.max-concurrent-queue-timeout=-1s"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := newTestConfig(t, args...)

			require.Error(t, cfg.Validate())
		})
	}
}

func TestServerConfig_RunResolverConfig(t *testing.T) {
	t.Run("passes the settings of the server to the run resolver", func(t *testing.T) {
		cfg := newTestConfig(t,
			"-dataobj-resolver.server.cache-max-bytes=1MB",
			"-dataobj-resolver.server.cache-ttl=2h",
			"-dataobj-resolver.server.max-flights=7",
			"-dataobj-resolver.server.max-flights-per-tenant=3",
			"-dataobj-resolver.server.flight-queue-timeout=4s",
			"-dataobj-resolver.server.flight-timeout=5s",
		)

		runResolver := cfg.Server.RunResolverConfig().Cache
		require.EqualValues(t, 1<<20, runResolver.MaxBytes)
		require.Equal(t, 2*time.Hour, runResolver.TTL)
		require.Equal(t, 7, runResolver.MaxFlights)
		require.Equal(t, 3, runResolver.MaxFlightsPerTenant)
		require.Equal(t, 4*time.Second, runResolver.QueueTimeout)
		require.Equal(t, 5*time.Second, runResolver.FlightTimeout)
	})
}

// newTestConfig returns the config that the flags build from the default values and args.
func newTestConfig(t *testing.T, args ...string) Config {
	t.Helper()

	var cfg Config
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlags(fs)
	require.NoError(t, fs.Parse(args))
	return cfg
}
