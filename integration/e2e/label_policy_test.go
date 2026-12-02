//go:build docker_e2e

package e2e

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/integration/client"
)

// lbacHeader is the header a trusted gateway sets to restrict what a tenant can read.
const lbacHeader = "X-Prom-Label-Policy"

// devPolicy restricts the test tenant to the dev stream.
func devPolicy() string {
	return tenant + ":" + url.PathEscape(`{env="dev"}`)
}

// TestLabelPolicies checks that every read API returns only the data a label policy allows.
func TestLabelPolicies(t *testing.T) {
	forEachMode(t, func(t *testing.T, h *harness) {
		now := time.Now()
		seed(t, h, now)
		r := h.reader(client.InjectHeadersOption{lbacHeader: {devPolicy()}})

		for _, e := range readEndpoints() {
			t.Run(e.name, func(t *testing.T) {
				status, body := e.get(t, r, now)
				require.Equal(t, http.StatusOK, status, body)
				for _, s := range e.allow {
					require.Contains(t, body, s)
				}
				for _, s := range e.deny {
					require.NotContains(t, body, s)
				}
			})
		}
		t.Run("tail", func(t *testing.T) { testTail(t, h, devPolicy()) })
	})
}
