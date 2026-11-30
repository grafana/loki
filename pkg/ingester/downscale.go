package ingester

import (
	"net/http"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"

	"github.com/grafana/loki/v3/pkg/kafka/partitionring"
)

// PreparePartitionDownscaleHandler prepares the ingester's partition downscaling. The partition owned by the
// ingester will switch to INACTIVE state (read-only). See [partitionring.HandlePrepareDownscale] for the
// supported methods.
func (i *Ingester) PreparePartitionDownscaleHandler(w http.ResponseWriter, r *http.Request) {
	logger := log.With(i.logger, "partition", i.ingestPartitionID)

	// Don't allow callers to change the shutdown configuration while we're in the middle
	// of starting or shutting down.
	if i.State() != services.Running {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	if !i.cfg.KafkaIngestion.Enabled {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	partitionring.HandlePrepareDownscale(w, r, i.partitionRingLifecycler, logger)
}
