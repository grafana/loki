package indexprogress

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfig_Validate(t *testing.T) {
	tests := []struct {
		name     string
		cfg      Config
		wantMode string
		wantErr  bool
	}{
		{name: "defaults", wantMode: ModeOff},
		{name: "live", cfg: Config{Mode: ModeLive}, wantMode: ModeLive},
		{name: "dry run", cfg: Config{Mode: ModeDryRun}, wantMode: ModeDryRun},
		{name: "unknown mode", cfg: Config{Mode: "sometimes"}, wantErr: true},
		{name: "negative log lag buffer", cfg: Config{LogLagBuffer: -time.Second}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantMode, tt.cfg.Mode)
		})
	}
}
