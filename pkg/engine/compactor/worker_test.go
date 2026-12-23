package compactor

import (
	"context"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// validWorkerCfg returns a minimal valid WorkerConfig for tests. The
// SchedulerLookupAddress is a syntactically valid host:port that no
// scheduler is listening on, so DNS resolution succeeds but no
// scheduler is discovered. AdvertiseAddr uses 127.0.0.1:0 so the
// listener picks a random free port.
func validWorkerCfg() WorkerConfig {
	return WorkerConfig{
		WorkerThreads:           1,
		SchedulerLookupAddress:  "127.0.0.1:65535",
		SchedulerLookupInterval: time.Second,
		AdvertiseAddr:           "127.0.0.1:0",
		Endpoint:                defaultEndpoint,
	}
}

// TestWorker_BootShutdown is the spec-required smoke test: worker boots,
// attempts DNS-SRV lookup, finds no scheduler, and shuts down cleanly.
func TestWorker_BootShutdown(t *testing.T) {
	w, err := NewWorker(WorkerParams{
		TenantOverrides:  fakeTenantOverrides{},
		Config:           validWorkerCfg(),
		IndexBucket:      objstore.NewInMemBucket(),
		DataBucket:       objstore.NewInMemBucket(),
		ScratchStore:     scratch.NewMemory(),
		Logger:           log.NewNopLogger(),
		Registerer:       prometheus.NewRegistry(),
		NewRangeIOConfig: defaultRangeIOConfig,
	})
	require.NoError(t, err)
	require.NotNil(t, w)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	svc := w.Service()
	require.NoError(t, services.StartAndAwaitRunning(ctx, svc))
	require.Equal(t, services.Running, svc.State())

	// Sleep one lookup interval + a bit so the SRV poll loop runs at
	// least once with no scheduler in sight. The worker must stay
	// Running through that poll.
	time.Sleep(1500 * time.Millisecond)
	require.Equal(t, services.Running, svc.State(),
		"worker must stay running while no scheduler is discoverable")

	require.NoError(t, services.StopAndAwaitTerminated(ctx, svc))
	require.Equal(t, services.Terminated, svc.State())
}

func TestNewWorker_RequiresBuckets(t *testing.T) {
	newParams := func() WorkerParams {
		return WorkerParams{
			TenantOverrides:  fakeTenantOverrides{},
			Config:           validWorkerCfg(),
			IndexBucket:      objstore.NewInMemBucket(),
			DataBucket:       objstore.NewInMemBucket(),
			ScratchStore:     scratch.NewMemory(),
			Logger:           log.NewNopLogger(),
			Registerer:       prometheus.NewRegistry(),
			NewRangeIOConfig: defaultRangeIOConfig,
		}
	}

	t.Run("returns an error when the index bucket is nil", func(t *testing.T) {
		params := newParams()
		params.IndexBucket = nil
		_, err := NewWorker(params)
		require.ErrorContains(t, err, "index bucket is required")
	})

	t.Run("returns an error when the data bucket is nil", func(t *testing.T) {
		params := newParams()
		params.DataBucket = nil
		_, err := NewWorker(params)
		require.ErrorContains(t, err, "data bucket is required")
	})
}

func TestNewWorker_RequiresRangeIOConfig(t *testing.T) {
	t.Run("returns an error when the range I/O config function is nil", func(t *testing.T) {
		_, err := NewWorker(WorkerParams{
			TenantOverrides: fakeTenantOverrides{},
			Config:          validWorkerCfg(),
			IndexBucket:     objstore.NewInMemBucket(),
			DataBucket:      objstore.NewInMemBucket(),
			ScratchStore:    scratch.NewMemory(),
			Logger:          log.NewNopLogger(),
			Registerer:      prometheus.NewRegistry(),
		})

		require.EqualError(t, err, "dataobj compaction worker: range I/O config function is required")
	})
}

// TestNewWorker_RequiresSchedulerLookupAddress pins the worker-side
// precondition that is intentionally NOT enforced in Config.Validate
// (so planner-only deployments stay valid).
func TestNewWorker_RequiresSchedulerLookupAddress(t *testing.T) {
	cfg := validWorkerCfg()
	cfg.SchedulerLookupAddress = ""
	_, err := NewWorker(WorkerParams{
		TenantOverrides:  fakeTenantOverrides{},
		Config:           cfg,
		IndexBucket:      objstore.NewInMemBucket(),
		DataBucket:       objstore.NewInMemBucket(),
		ScratchStore:     scratch.NewMemory(),
		Logger:           log.NewNopLogger(),
		Registerer:       prometheus.NewRegistry(),
		NewRangeIOConfig: defaultRangeIOConfig,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "scheduler_lookup_address",
		"error must name the missing field for operator clarity, got: %v", err)
}

// TestNewWorker_RequiresAdvertiseAddr pins the worker-side precondition
// that AdvertiseAddr must be non-empty. engine.NewWorker rejects a nil
// address with a generic error; we want the operator-facing error to name
// the actual field.
func TestNewWorker_RequiresAdvertiseAddr(t *testing.T) {
	cfg := validWorkerCfg()
	cfg.AdvertiseAddr = ""
	_, err := NewWorker(WorkerParams{
		TenantOverrides:  fakeTenantOverrides{},
		Config:           cfg,
		IndexBucket:      objstore.NewInMemBucket(),
		DataBucket:       objstore.NewInMemBucket(),
		ScratchStore:     scratch.NewMemory(),
		Logger:           log.NewNopLogger(),
		Registerer:       prometheus.NewRegistry(),
		NewRangeIOConfig: defaultRangeIOConfig,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "advertise_addr",
		"error must name the missing field for operator clarity, got: %v", err)
}

// TestNewWorker_RequiresEndpoint pins the worker-side precondition that
// Endpoint must be non-empty. Empty Endpoint would otherwise silently
// fall through to engine.NewWorker's default ("/api/v2/frame"), a path the
// compaction scheduler does not serve.
func TestNewWorker_RequiresEndpoint(t *testing.T) {
	cfg := validWorkerCfg()
	cfg.Endpoint = ""
	_, err := NewWorker(WorkerParams{
		TenantOverrides:  fakeTenantOverrides{},
		Config:           cfg,
		IndexBucket:      objstore.NewInMemBucket(),
		DataBucket:       objstore.NewInMemBucket(),
		ScratchStore:     scratch.NewMemory(),
		Logger:           log.NewNopLogger(),
		Registerer:       prometheus.NewRegistry(),
		NewRangeIOConfig: defaultRangeIOConfig,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "endpoint",
		"error must name the missing field for operator clarity, got: %v", err)
}

// TestNewWorker_InvalidAdvertiseAddr exercises the constructor error
// path when the advertise address can't be parsed. Pins the error
// wrapping around the shared resolveAdvertiseAddr helper.
func TestNewWorker_InvalidAdvertiseAddr(t *testing.T) {
	cfg := validWorkerCfg()
	cfg.AdvertiseAddr = "not-a-valid-host:port:::"
	_, err := NewWorker(WorkerParams{
		TenantOverrides:  fakeTenantOverrides{},
		Config:           cfg,
		IndexBucket:      objstore.NewInMemBucket(),
		DataBucket:       objstore.NewInMemBucket(),
		ScratchStore:     scratch.NewMemory(),
		Logger:           log.NewNopLogger(),
		Registerer:       prometheus.NewRegistry(),
		NewRangeIOConfig: defaultRangeIOConfig,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "resolve worker advertise address",
		"error must mention the resolution step for operator clarity, got: %v", err)
}

// fakeTenantOverrides is a executor tenant overrides that gives each tenant its own
// bloom deny list. A tenant that is not in the map has an empty list.
type fakeTenantOverrides map[string][]string

func (o fakeTenantOverrides) DataObjBloomDenyList(tenant string) []string { return o[tenant] }

func (fakeTenantOverrides) DataObjLabelEncoding(string) labelencoding.Encoding {
	return labelencoding.Plain
}

func (fakeTenantOverrides) DataObjMessageEncoding(string) logs.MessageEncoding {
	return logs.MessageEncodingPlain
}

func defaultRangeIOConfig() (rangeio.Config, error) { return rangeio.DefaultConfig(), nil }
