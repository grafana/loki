package util

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestStopClosesIdleConnections(t *testing.T) {
	var (
		mu       sync.Mutex
		requests int
		states   = make(map[string]http.ConnState)
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		mu.Lock()
		states[conn.RemoteAddr().String()] = state
		mu.Unlock()
	}
	srv.Start()
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	cfg := Config{
		URL:       flagext.URLValue{URL: u},
		BatchWait: 10 * time.Millisecond,
		BatchSize: 1024,
		Timeout:   5 * time.Second,
	}
	m := NewMetrics(prometheus.NewRegistry())
	c, err := New(m, cfg, log.NewNopLogger())
	require.NoError(t, err)

	c.Chan() <- Entry{
		Labels: model.LabelSet{"job": "test"},
		Entry:  logproto.Entry{Timestamp: time.Now(), Line: "hello"},
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return requests == 1
	}, 5*time.Second, 10*time.Millisecond)

	c.StopNow()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		if len(states) == 0 {
			return false
		}
		for _, st := range states {
			if st != http.StateClosed && st != http.StateHijacked {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond, "idle HTTP connection remained open after StopNow")
}
