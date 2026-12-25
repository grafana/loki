package analytics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/kv"
	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
)

func Test_LeaderElection(t *testing.T) {
	stabilityCheckInterval = 100 * time.Millisecond

	result := make(chan *ClusterSeed, 10)
	objectClient, err := local.NewFSObjectClient(local.FSConfig{
		Directory: t.TempDir(),
	})
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		go func() {
			r, err := NewReporter(Config{Leader: true, Enabled: true}, kv.Config{
				Store: "inmemory",
			}, objectClient, log.NewLogfmtLogger(os.Stdout), nil)
			require.NoError(t, err)
			r.init(context.Background())
			result <- r.cluster
		}()
	}
	for i := 0; i < 7; i++ {
		go func() {
			r, err := NewReporter(Config{Leader: false, Enabled: true}, kv.Config{
				Store: "inmemory",
			}, objectClient, log.NewLogfmtLogger(os.Stdout), nil)
			require.NoError(t, err)
			r.init(context.Background())
			result <- r.cluster
		}()
	}

	var UID []string
	for i := 0; i < 10; i++ {
		cluster := <-result
		require.NotNil(t, cluster)
		UID = append(UID, cluster.UID)
	}
	first := UID[0]
	for _, uid := range UID {
		require.Equal(t, first, uid)
	}
	kvClient, err := kv.NewClient(kv.Config{Store: "inmemory"}, JSONCodec, nil, log.NewLogfmtLogger(os.Stdout))
	require.NoError(t, err)
	// verify that the ID found is also correctly stored in the kv store and not overridden by another leader.
	data, err := kvClient.Get(context.Background(), seedKey)
	require.NoError(t, err)
	require.Equal(t, data.(*ClusterSeed).UID, first)
}

func Test_ReportLoop(t *testing.T) {
	// stub
	reportCheckInterval = 100 * time.Millisecond
	reportInterval = time.Second
	stabilityCheckInterval = 100 * time.Millisecond

	totalReport := 0
	clusterIDs := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var received Report
		totalReport++
		require.NoError(t, jsoniter.NewDecoder(r.Body).Decode(&received))
		clusterIDs = append(clusterIDs, received.ClusterID)
		rw.WriteHeader(http.StatusOK)
	}))

	objectClient, err := local.NewFSObjectClient(local.FSConfig{
		Directory: t.TempDir(),
	})
	require.NoError(t, err)

	r, err := NewReporter(Config{Leader: true, Enabled: true, UsageStatsURL: server.URL}, kv.Config{
		Store: "inmemory",
	}, objectClient, log.NewLogfmtLogger(os.Stdout), prometheus.NewPedanticRegistry())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	r.initLeader(ctx)

	go func() {
		<-time.After(6*time.Second + (stabilityCheckInterval * time.Duration(stabilityMinimunRequired+1)))
		cancel()
	}()
	require.Equal(t, nil, r.running(ctx))
	require.GreaterOrEqual(t, totalReport, 5)
	first := clusterIDs[0]
	for _, uid := range clusterIDs {
		require.Equal(t, first, uid)
	}
	require.Equal(t, first, r.cluster.UID)
}

func Test_NextReport(t *testing.T) {
	fixtures := map[string]struct {
		interval  time.Duration
		createdAt time.Time
		now       time.Time

		next time.Time
	}{
		"createdAt aligned with interval and now": {
			interval:  1 * time.Hour,
			createdAt: time.Unix(0, time.Hour.Nanoseconds()),
			now:       time.Unix(0, 2*time.Hour.Nanoseconds()),
			next:      time.Unix(0, 2*time.Hour.Nanoseconds()),
		},
		"createdAt aligned with interval": {
			interval:  1 * time.Hour,
			createdAt: time.Unix(0, time.Hour.Nanoseconds()),
			now:       time.Unix(0, 2*time.Hour.Nanoseconds()+1),
			next:      time.Unix(0, 3*time.Hour.Nanoseconds()),
		},
		"createdAt not aligned": {
			interval:  1 * time.Hour,
			createdAt: time.Unix(0, time.Hour.Nanoseconds()+18*time.Minute.Nanoseconds()+20*time.Millisecond.Nanoseconds()),
			now:       time.Unix(0, 2*time.Hour.Nanoseconds()+1),
			next:      time.Unix(0, 2*time.Hour.Nanoseconds()+18*time.Minute.Nanoseconds()+20*time.Millisecond.Nanoseconds()),
		},
	}
	for name, f := range fixtures {
		t.Run(name, func(t *testing.T) {
			next := nextReport(f.interval, f.createdAt, f.now)
			require.Equal(t, f.next, next)
		})
	}
}

func TestWrongKV(t *testing.T) {
	objectClient, err := local.NewFSObjectClient(local.FSConfig{
		Directory: t.TempDir(),
	})
	require.NoError(t, err)

	r, err := NewReporter(Config{Leader: true, Enabled: true}, kv.Config{
		Store: "",
	}, objectClient, log.NewLogfmtLogger(os.Stdout), prometheus.NewPedanticRegistry())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-time.After(1 * time.Second)
		cancel()
	}()
	require.Equal(t, nil, r.running(ctx))
}

func TestStartCPUCollection(t *testing.T) {
	r, err := NewReporter(Config{Leader: true, Enabled: true}, kv.Config{
		Store: "inmemory",
	}, nil, log.NewLogfmtLogger(os.Stdout), prometheus.NewPedanticRegistry())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.startCPUPercentCollection(ctx, 1*time.Second)
	require.Eventually(t, func() bool {
		return cpuUsage.Value() > 0
	}, 5*time.Second, 1*time.Second)
}

func Test_ProxyURL(t *testing.T) {
	// Create a channel to track received messages
	received := make(chan bool, 1)

	// Using this variable to use `http` for this test as `https` is not supported by `httptest`.
	target := "http://stats.grafana.org/loki-usage-report"

	// Start local test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, target, r.URL.String())
		received <- true
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	proxyStr := server.URL
	reporterCfg := Config{
		Leader:        true,
		Enabled:       true,
		UsageStatsURL: target,
		ProxyURL:      proxyStr,
	}
	reporter, err := NewReporter(
		reporterCfg,
		kv.Config{
			Store: "inmemory",
		},
		nil,
		log.NewLogfmtLogger(os.Stdout),
		prometheus.NewPedanticRegistry(),
	)
	require.NoError(t, err)
	reporter.cluster = &ClusterSeed{
		UID: "test",
	}
	require.NoError(t, reporter.reportUsage(context.Background(), time.Now()))

	// Verify we received the report
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for report")
	}
}

func setStabilityCheckInterval(t testing.TB, d time.Duration) {
	old := stabilityCheckInterval
	stabilityCheckInterval = d
	t.Cleanup(func() { stabilityCheckInterval = old })
}

// ctxErrKV fails every call with ctx.Err() once ctx is done, like the consul and etcd clients.
type ctxErrKV struct {
	kv.Client
}

func (ctxErrKV) Get(ctx context.Context, _ string) (interface{}, error) {
	return nil, ctx.Err()
}

func Test_EnsureStableKeyStopsOnCancel(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		kvClient func(t *testing.T) kv.Client
	}{
		{
			name:     "inmemory",
			interval: time.Hour,
			kvClient: func(t *testing.T) kv.Client {
				c, err := kv.NewClient(kv.Config{Store: "inmemory"}, JSONCodec, nil, log.NewNopLogger())
				require.NoError(t, err)
				return c
			},
		},
		{
			name:     "get fails after cancel",
			interval: 10 * time.Millisecond,
			kvClient: func(_ *testing.T) kv.Client { return ctxErrKV{} },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setStabilityCheckInterval(t, tc.interval)
			kvClient := tc.kvClient(t)
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(50*time.Millisecond, cancel)

			done := make(chan *ClusterSeed, 1)
			go func() { done <- ensureStableKey(ctx, kvClient, log.NewNopLogger()) }()
			select {
			case seed := <-done:
				require.Nil(t, seed)
			case <-time.After(2 * time.Second):
				t.Fatal("ensureStableKey did not return after the context was cancelled")
			}
		})
	}
}

func Test_LeaderStopsOnCancelDuringStabilityCheck(t *testing.T) {
	setStabilityCheckInterval(t, time.Hour)
	objectClient, err := local.NewFSObjectClient(local.FSConfig{
		Directory: t.TempDir(),
	})
	require.NoError(t, err)
	r, err := NewReporter(Config{Leader: true, Enabled: true}, kv.Config{
		Store: "inmemory",
	}, objectClient, log.NewLogfmtLogger(os.Stdout), prometheus.NewPedanticRegistry())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	done := make(chan error, 1)
	go func() { done <- r.running(ctx) }()
	select {
	case err := <-done:
		require.NoError(t, err)
		require.Nil(t, r.cluster)
	case <-time.After(5 * time.Second):
		t.Fatal("reporter did not stop after the context was cancelled")
	}
}
