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
		wantPoll time.Duration
		wantErr  bool
	}{
		{name: "defaults", wantMode: ModeOff, wantPoll: defaultPollInterval},
		{name: "live", cfg: Config{Mode: ModeLive, PollInterval: 5 * time.Second}, wantMode: ModeLive, wantPoll: 5 * time.Second},
		{name: "dry run", cfg: Config{Mode: ModeDryRun}, wantMode: ModeDryRun, wantPoll: defaultPollInterval},
		{name: "unknown mode", cfg: Config{Mode: "sometimes"}, wantErr: true},
		{name: "negative poll interval", cfg: Config{PollInterval: -time.Second}, wantErr: true},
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
			require.Equal(t, tt.wantPoll, tt.cfg.PollInterval)
		})
	}
}
