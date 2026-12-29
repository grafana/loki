package planner

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfig_Validate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:   "defaults",
			mutate: func(*Config) {},
		},
		{
			name:    "zero planning interval",
			mutate:  func(cfg *Config) { cfg.PlanningInterval = 0 },
			wantErr: "interval must be greater than zero",
		},
		{
			name:    "negative planning interval",
			mutate:  func(cfg *Config) { cfg.PlanningInterval = -time.Hour },
			wantErr: "interval must be greater than zero",
		},
		{
			name: "min table offset greater than max table offset",
			mutate: func(cfg *Config) {
				cfg.MinTableOffset = 2
				cfg.MaxTableOffset = 1
			},
			wantErr: "min-table-offset (2) must be less than or equal to max-table-offset (1)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{PlanningInterval: 8 * time.Hour, MaxTableOffset: 1}
			tc.mutate(&cfg)

			err := cfg.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
