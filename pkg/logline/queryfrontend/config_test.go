package queryfrontend

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

func TestIngesterCutoffDefaults(t *testing.T) {
	var cfg Config
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlagsWithPrefix("logline-query", fs)
	require.NoError(t, fs.Parse(nil))
	require.NoError(t, cfg.Validate())

	h := cfg.IngesterCutoff
	require.Equal(t, IngesterCutoffModeOff, h.Mode)
	require.Equal(t, defaultIngesterCutoffPollInterval, h.PollInterval)
	require.Equal(t, defaultPartitionSnapshotMaxAge, h.MaxAge)
	require.Equal(t, 0, h.MaxIndexesPerShard)
}

func TestIngesterCutoffFlags(t *testing.T) {
	var cfg Config
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlagsWithPrefix("logline-query", fs)
	require.NoError(t, fs.Parse([]string{
		"-logline-query.ingester-cutoff.mode=dry_run",
		"-logline-query.ingester-cutoff.poll-interval=10s",
		"-logline-query.ingester-cutoff.max-age=30s",
		"-logline-query.ingester-cutoff.max-indexes-per-shard=40",
	}))
	require.NoError(t, cfg.Validate())

	h := cfg.IngesterCutoff
	require.Equal(t, IngesterCutoffModeDryRun, h.Mode)
	require.Equal(t, 10*time.Second, h.PollInterval)
	require.Equal(t, 30*time.Second, h.MaxAge)
	require.Equal(t, 40, h.MaxIndexesPerShard)
}

func TestIngesterCutoffRejectsBadValues(t *testing.T) {
	for _, arg := range []string{
		"-logline-query.ingester-cutoff.mode=shadow",
		"-logline-query.ingester-cutoff.poll-interval=-1s",
		"-logline-query.ingester-cutoff.max-age=-1s",
		"-logline-query.ingester-cutoff.max-indexes-per-shard=-1",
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

func TestIngesterCutoffModes(t *testing.T) {
	for _, mode := range []string{IngesterCutoffModeOff, IngesterCutoffModeDryRun, IngesterCutoffModeLive} {
		t.Run(mode, func(t *testing.T) {
			cfg := IngesterCutoffConfig{Mode: mode}
			require.NoError(t, cfg.Validate())
			require.Equal(t, mode, cfg.Mode)
		})
	}

	t.Run("empty defaults to off", func(t *testing.T) {
		var cfg IngesterCutoffConfig
		require.NoError(t, cfg.Validate())
		require.Equal(t, IngesterCutoffModeOff, cfg.Mode)
	})
}
