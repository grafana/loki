package partitionring

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestHandlePrepareDownscale(t *testing.T) {
	ctx := t.Context()
	l := newTestLifecycler(t, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		state, _, err := l.GetPartitionState(ctx)
		return err == nil && state == ring.PartitionActive
	}, 10*time.Second, 10*time.Millisecond)

	code, ts := prepareDownscale(t, l, http.MethodGet)
	require.Equal(t, http.StatusOK, code)
	require.Zero(t, ts, "an active partition has no inactive timestamp")

	code, ts = prepareDownscale(t, l, http.MethodPost)
	require.Equal(t, http.StatusOK, code)
	require.Positive(t, ts)
	requireState(t, l, ring.PartitionInactive)

	code, again := prepareDownscale(t, l, http.MethodPost)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, ts, again, "an inactive partition keeps the time it became inactive")

	code, got := prepareDownscale(t, l, http.MethodGet)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, ts, got)

	code, ts = prepareDownscale(t, l, http.MethodDelete)
	require.Equal(t, http.StatusOK, code)
	require.Zero(t, ts)
	requireState(t, l, ring.PartitionActive)

	code, ts = prepareDownscale(t, l, http.MethodDelete)
	require.Equal(t, http.StatusOK, code, "deleting the downscale of an active partition changes nothing")
	require.Zero(t, ts)
	requireState(t, l, ring.PartitionActive)
}

func TestHandlePrepareDownscale_RejectsAPendingPartition(t *testing.T) {
	// The partition stays pending for longer than the test.
	l := newTestLifecycler(t, time.Hour)
	requireState(t, l, ring.PartitionPending)

	code, _ := prepareDownscale(t, l, http.MethodPost)
	require.Equal(t, http.StatusConflict, code)
	requireState(t, l, ring.PartitionPending)

	code, ts := prepareDownscale(t, l, http.MethodDelete)
	require.Equal(t, http.StatusOK, code, "a pending partition is left as it is")
	require.Zero(t, ts)
	requireState(t, l, ring.PartitionPending)
}

func TestHandlePrepareDownscale_Errors(t *testing.T) {
	errRing := errors.New("ring unavailable")
	for _, tc := range []struct {
		name   string
		method string
		l      *fakeStateChanger
		want   int
	}{
		{"failing to read the state on GET", http.MethodGet, &fakeStateChanger{getErr: errRing}, http.StatusInternalServerError},
		{"failing to read the state on POST", http.MethodPost, &fakeStateChanger{getErr: errRing}, http.StatusInternalServerError},
		{"failing to read the state on DELETE", http.MethodDelete, &fakeStateChanger{getErr: errRing}, http.StatusInternalServerError},
		{"failing to change the state on POST", http.MethodPost, &fakeStateChanger{state: ring.PartitionActive, changeErr: errRing}, http.StatusInternalServerError},
		{"failing to change the state on DELETE", http.MethodDelete, &fakeStateChanger{state: ring.PartitionInactive, changeErr: errRing}, http.StatusInternalServerError},
		{"a locked state on DELETE", http.MethodDelete, &fakeStateChanger{state: ring.PartitionInactive, changeErr: ring.ErrPartitionStateChangeLocked}, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _ := prepareDownscale(t, tc.l, tc.method)
			require.Equal(t, tc.want, code)
		})
	}
}

// newTestLifecycler returns a running lifecycler of partition 1 on an
// in-memory KV store, whose partition becomes active after pending.
func newTestLifecycler(t *testing.T, pending time.Duration) *ring.PartitionInstanceLifecycler {
	t.Helper()
	store, closer := consul.NewInMemoryClient(ring.GetPartitionRingCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = closer.Close() })

	l, err := ring.NewPartitionInstanceLifecycler(ring.PartitionInstanceLifecyclerConfig{
		PartitionID:                 1,
		InstanceID:                  "instance-1",
		WaitOwnersCountOnPending:    1,
		WaitOwnersDurationOnPending: pending,
		PollingInterval:             10 * time.Millisecond,
	}, "test-partitions", "test-partitions-key", store, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(t.Context(), l))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), l)) })
	return l
}

// prepareDownscale sends a request with method to HandlePrepareDownscale and
// returns the status code and, for a 200, the timestamp of the body.
func prepareDownscale(t *testing.T, l PartitionStateChanger, method string) (int, int64) {
	t.Helper()
	rec := httptest.NewRecorder()
	HandlePrepareDownscale(rec, httptest.NewRequest(method, "/prepare_partition_downscale", nil), l, log.NewNopLogger())
	if rec.Code != http.StatusOK {
		return rec.Code, 0
	}
	var body struct {
		Timestamp int64 `json:"timestamp"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return rec.Code, body.Timestamp
}

func requireState(t *testing.T, l PartitionStateChanger, want ring.PartitionState) {
	t.Helper()
	state, _, err := l.GetPartitionState(t.Context())
	require.NoError(t, err)
	require.Equal(t, want, state)
}

type fakeStateChanger struct {
	state     ring.PartitionState
	getErr    error
	changeErr error
}

func (f *fakeStateChanger) GetPartitionState(context.Context) (ring.PartitionState, time.Time, error) {
	return f.state, time.Time{}, f.getErr
}

func (f *fakeStateChanger) ChangePartitionState(context.Context, ring.PartitionState) error {
	return f.changeErr
}
