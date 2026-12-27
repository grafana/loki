package mixin

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestZoneAwareIngesterJobs checks the job matchers in both generated dashboards.
func TestZoneAwareIngesterJobs(t *testing.T) {
	jobMatcher := regexp.MustCompile(`job=~"([^"]+)"`)
	for _, name := range []string{"loki-reads.json", "loki-writes.json"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile("../loki-mixin-compiled/dashboards/" + name)
			require.NoError(t, err)
			var dashboard struct {
				Rows []struct {
					Title  string
					Panels []struct {
						Targets []struct{ Expr string }
					}
				}
			}
			require.NoError(t, json.Unmarshal(data, &dashboard))

			patterns := map[string]bool{}
			for _, row := range dashboard.Rows {
				if row.Title != "Ingester (zone aware)" {
					continue
				}
				for _, panel := range row.Panels {
					for _, target := range panel.Targets {
						matches := jobMatcher.FindAllStringSubmatch(target.Expr, -1)
						require.NotEmpty(t, matches, "%s", target.Expr)
						for _, match := range matches {
							patterns[match[1]] = true
						}
					}
				}
			}
			require.Len(t, patterns, 1)
			for pattern := range patterns {
				// Prometheus anchors label matchers at both ends.
				jobs := regexp.MustCompile("^(" + strings.ReplaceAll(pattern, "$namespace", "logs") + ")$")
				for _, job := range []string{
					"logs/loki-ingester",
					"logs/prod-loki-ingester",
					"logs/ingester-zone-a",
					"logs/ingester-zone1",
					"logs/partition-ingester-b",
				} {
					require.Regexp(t, jobs, job)
				}
				for _, job := range []string{
					"other/loki-ingester",
					"logs/ingester",
					"logs/loki-ingester-headless",
					"logs/loki-ingester-zone-a-headless",
					"logs/loki-distributor",
					"logs/loki-single-binary",
				} {
					require.NotRegexp(t, jobs, job)
				}
			}
		})
	}
}
