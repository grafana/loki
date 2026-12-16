package flagext

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRegisterExperimental(t *testing.T) {
	t.Run("prefixes the description of every flag", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var cfg testConfig

		RegisterExperimental(fs, cfg.RegisterFlags)

		require.Equal(t, "Experimental: Number of workers.", fs.Lookup("workers").Usage)
		require.Equal(t, "Experimental: How long to wait.", fs.Lookup("wait").Usage)
	})

	t.Run("keeps the default of every flag", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var cfg testConfig

		RegisterExperimental(fs, cfg.RegisterFlags)

		require.Equal(t, "4", fs.Lookup("workers").DefValue)
		require.Equal(t, "5s", fs.Lookup("wait").DefValue)
		require.Equal(t, 4, cfg.Workers)
		require.Equal(t, 5*time.Second, cfg.Wait)
	})

	t.Run("sets the config field when the flag is parsed", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var cfg testConfig
		RegisterExperimental(fs, cfg.RegisterFlags)

		require.NoError(t, fs.Parse([]string{"-workers=8", "-wait=1m"}))

		require.Equal(t, 8, cfg.Workers)
		require.Equal(t, time.Minute, cfg.Wait)
	})

	t.Run("leaves the flags registered outside the callback unchanged", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.Bool("stable", false, "A stable flag.")
		var cfg testConfig

		RegisterExperimental(fs, cfg.RegisterFlags)

		require.Equal(t, "A stable flag.", fs.Lookup("stable").Usage)
	})
}

type testConfig struct {
	Workers int
	Wait    time.Duration
}

func (c *testConfig) RegisterFlags(fs *flag.FlagSet) {
	fs.IntVar(&c.Workers, "workers", 4, "Number of workers.")
	fs.DurationVar(&c.Wait, "wait", 5*time.Second, "How long to wait.")
}
