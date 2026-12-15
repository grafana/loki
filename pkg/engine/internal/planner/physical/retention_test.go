package physical

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRetention_Validate(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		node    Retention
		wantErr string
	}{
		{name: "accepts a cutoff of MinRetentionPeriod before now", node: Retention{Tenant: "t", Cutoff: now.Add(-MinRetentionPeriod)}},
		{name: "accepts a cutoff within the allowed clock skew", node: Retention{Tenant: "t", Cutoff: now.Add(-MinRetentionPeriod + maxRetentionClockSkew)}},
		{name: "rejects an empty tenant", node: Retention{Cutoff: now.Add(-MinRetentionPeriod)}, wantErr: "malformed plan: empty tenant"},
		{name: "rejects the zero cutoff", node: Retention{Tenant: "t"}, wantErr: "malformed plan: no cutoff"},
		{name: "rejects a cutoff past the allowed clock skew", node: Retention{Tenant: "t", Cutoff: now.Add(-MinRetentionPeriod + maxRetentionClockSkew + time.Nanosecond)}, wantErr: "is after the latest allowed cutoff 2026-11-03T13:00:00Z"},
		{name: "rejects a cutoff in the future", node: Retention{Tenant: "t", Cutoff: now.Add(time.Hour)}, wantErr: "is after the latest allowed cutoff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.node.Validate(now)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
