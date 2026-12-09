package queryfrontend

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logline/builder"
)

func TestMaxConjunctionsDefaultsAndOptIn(t *testing.T) {
	var cfg Config
	require.NoError(t, cfg.Validate())
	require.Equal(t, 1, cfg.MaxConjunctions)

	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"omitted", nil, 1},
		{"zero", []string{"-logline-query.max-conjunctions=0"}, 1},
		{"explicit opt-in", []string{"-logline-query.max-conjunctions=4"}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			cfg.RegisterFlagsWithPrefix("logline-query", fs)
			require.NoError(t, fs.Parse(tc.args))
			require.NoError(t, cfg.Validate())
			require.Equal(t, tc.want, cfg.MaxConjunctions)
		})
	}
}

func TestMaxHintRangesPerRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    int
		wantErr bool
	}{
		{"omitted", nil, 100_000, false},
		{"explicit", []string{"-logline-query.max-hint-ranges-per-request=500"}, 500, false},
		{"zero disables", []string{"-logline-query.max-hint-ranges-per-request=0"}, 0, false},
		{"negative", []string{"-logline-query.max-hint-ranges-per-request=-1"}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			cfg.RegisterFlagsWithPrefix("logline-query", fs)
			require.NoError(t, fs.Parse(tc.args))
			if tc.wantErr {
				require.Error(t, cfg.Validate())
				return
			}
			require.NoError(t, cfg.Validate())
			require.Equal(t, tc.want, cfg.MaxHintRangesPerRequest)
		})
	}
}

func TestDeprecatedShardPlanningFlagsStillParse(t *testing.T) {
	register := func() *flag.FlagSet {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		cfg := Config{}
		cfg.RegisterFlagsWithPrefix("logline-query", fs)
		return fs
	}

	t.Run("explicit values", func(t *testing.T) {
		fs := register()
		require.NoError(t, fs.Parse([]string{
			"-logline-query.shard-planning.enabled=false",
			"-logline-query.shard-planning.min-time-reduction-ratio=0.5",
		}))
	})

	t.Run("bare boolean flag", func(t *testing.T) {
		fs := register()
		require.NoError(t, fs.Parse([]string{"-logline-query.shard-planning.enabled"}))
	})
}

func TestAvailabilityHorizonDefaults(t *testing.T) {
	require.Equal(t, builder.DefaultConsumerGroupName, defaultHorizonConsumerGroup)

	var cfg Config
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlagsWithPrefix("logline-query", fs)
	require.NoError(t, fs.Parse(nil))
	require.NoError(t, cfg.Validate())

	h := cfg.AvailabilityHorizon
	require.False(t, h.Enabled)
	require.Equal(t, defaultHorizonBuffer, h.Buffer)
	require.Equal(t, defaultHorizonPollInterval, h.PollInterval)
	require.Equal(t, defaultHorizonMaxAge, h.MaxAge)
	require.Equal(t, 0, h.MaxIndexesPerShard)
	require.Equal(t, defaultHorizonConsumerGroup, h.ConsumerGroup)
}

func TestAvailabilityHorizonFlags(t *testing.T) {
	var cfg Config
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlagsWithPrefix("logline-query", fs)
	require.NoError(t, fs.Parse([]string{
		"-logline-query.availability-horizon.enabled",
		"-logline-query.availability-horizon.buffer=5m",
		"-logline-query.availability-horizon.poll-interval=10s",
		"-logline-query.availability-horizon.max-age=30s",
		"-logline-query.availability-horizon.max-indexes-per-shard=40",
		"-logline-query.availability-horizon.consumer-group=logline-builders",
	}))
	require.NoError(t, cfg.Validate())

	h := cfg.AvailabilityHorizon
	require.True(t, h.Enabled)
	require.Equal(t, 5*time.Minute, h.Buffer)
	require.Equal(t, 10*time.Second, h.PollInterval)
	require.Equal(t, 30*time.Second, h.MaxAge)
	require.Equal(t, 40, h.MaxIndexesPerShard)
	require.Equal(t, "logline-builders", h.ConsumerGroup)
}

func TestAvailabilityHorizonRejectsBadValues(t *testing.T) {
	for _, arg := range []string{
		"-logline-query.availability-horizon.buffer=-1s",
		"-logline-query.availability-horizon.poll-interval=-1s",
		"-logline-query.availability-horizon.max-age=-1s",
		"-logline-query.availability-horizon.max-indexes-per-shard=-1",
	} {
		t.Run(arg, func(t *testing.T) {
			var cfg Config
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			cfg.RegisterFlagsWithPrefix("logline-query", fs)
			require.NoError(t, fs.Parse([]string{arg}))
			require.Error(t, cfg.Validate())
		})
	}
}
