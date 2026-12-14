package metastore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestObjectMetastoreMetrics_GetIndexesResultsInitialized(t *testing.T) {
	metrics := NewObjectMetastoreMetrics(nil)

	require.Equal(t, 4, testutil.CollectAndCount(metrics.getIndexesTotalDuration))
}

func TestObjectMetastoreMetrics_BloomLookup(t *testing.T) {
	t.Run("registers every bloom lookup metric family", func(t *testing.T) {
		registry := prometheus.NewPedanticRegistry()
		NewObjectMetastoreMetrics(registry)

		families, err := registry.Gather()
		require.NoError(t, err)

		var names []string
		for _, family := range families {
			names = append(names, family.GetName())
		}
		require.Subset(t, names, []string{
			"loki_metastore_bloom_run_lookups_total",
			"loki_metastore_bloom_sections_total",
			"loki_metastore_bloom_predicate_outcomes_total",
			"loki_metastore_bloom_run_lookup_seconds",
			"loki_metastore_bloom_admission_loads_total",
			"loki_metastore_bloom_admission_sections_total",
			"loki_metastore_index_downloaded_bytes_total",
			"loki_metastore_bloom_phase_seconds",
			"loki_metastore_bloom_index_objects",
			"loki_metastore_bloom_section_bytes",
			"loki_metastore_bloom_filter_pages",
			"loki_metastore_bloom_name_pages",
		})
	})

	t.Run("uses the documented values of the mode, outcome, kind, reader and phase labels", func(t *testing.T) {
		registry := prometheus.NewPedanticRegistry()
		NewObjectMetastoreMetrics(registry)

		families, err := registry.Gather()
		require.NoError(t, err)

		labelValues := func(family, label string) []string {
			seen := make(map[string]struct{})
			for _, f := range families {
				if f.GetName() != family {
					continue
				}
				for _, metric := range f.GetMetric() {
					for _, pair := range metric.GetLabel() {
						if pair.GetName() == label {
							seen[pair.GetValue()] = struct{}{}
						}
					}
				}
			}
			return slices.Sorted(maps.Keys(seen))
		}

		require.Equal(t, []string{"current", "lazy", "skip"}, labelValues("loki_metastore_bloom_run_lookups_total", "mode"))
		require.Equal(t, []string{"current", "lazy"}, labelValues("loki_metastore_bloom_admission_loads_total", "mode"), "the skip mode loads no admission")
		require.Equal(t, []string{"candidate", "pruned"}, labelValues("loki_metastore_bloom_sections_total", "outcome"))
		require.Equal(t, []string{"bloom_hit", "bloom_row", "label_name_hit"}, labelValues("loki_metastore_bloom_admission_sections_total", "kind"))
		require.Equal(t, []string{"bloom", "label_names"}, labelValues("loki_metastore_index_downloaded_bytes_total", "reader"))
		require.Equal(t, []string{"open_bloom", "open_index", "open_label_names", "scan"}, labelValues("loki_metastore_bloom_phase_seconds", "phase"))
		require.Equal(t, []string{"fail", "filter_negative", "no_row", "pass", "skipped", "stream_label"}, labelValues("loki_metastore_bloom_predicate_outcomes_total", "outcome"))
	})

	t.Run("creates the series of every mode before any request", func(t *testing.T) {
		metrics := NewObjectMetastoreMetrics(nil).bloomLookup
		modes := int(bloomLookupModeCount)
		loadModes := modes - 1

		require.Equal(t, modes*2, testutil.CollectAndCount(metrics.runLookups))
		require.Equal(t, modes*2, testutil.CollectAndCount(metrics.sections))
		require.Equal(t, modes*int(predicateOutcomeCount), testutil.CollectAndCount(metrics.predicateOutcomes))
		require.Equal(t, modes, testutil.CollectAndCount(metrics.runLookupSeconds))
		require.Equal(t, loadModes, testutil.CollectAndCount(metrics.admissionLoads))
		require.Equal(t, loadModes*3, testutil.CollectAndCount(metrics.admissionSections))
		require.Equal(t, loadModes*2, testutil.CollectAndCount(metrics.downloadedBytes))
		require.Equal(t, loadModes*int(bloomPhaseCount), testutil.CollectAndCount(metrics.phaseSeconds))
	})
}

func TestGetIndexesResult(t *testing.T) {
	t.Run("returns success when there is no error", func(t *testing.T) {
		require.Equal(t, resultSuccess, getIndexesResult(nil))
	})

	t.Run("returns canceled when the error wraps context.Canceled", func(t *testing.T) {
		require.Equal(t, resultCanceled, getIndexesResult(fmt.Errorf("list: %w", context.Canceled)))
	})

	t.Run("returns deadline_exceeded when the error wraps context.DeadlineExceeded", func(t *testing.T) {
		require.Equal(t, resultDeadlineExceeded, getIndexesResult(fmt.Errorf("list: %w", context.DeadlineExceeded)))
	})

	t.Run("returns error for any other error", func(t *testing.T) {
		require.Equal(t, resultError, getIndexesResult(errors.New("boom")))
	})
}
