package chunkbuilder

import (
	"net/http"
	"path"

	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/services"

	"github.com/grafana/loki/v3/pkg/kafka/partitionring"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/shutdownmarker"
)

// shutdownMarkerFileName is the name of the chunk-builder's shutdown marker.
// It differs from the ingester's, since both default to common.path_prefix,
// and preparing the shutdown of one must not prepare the other when they run
// in one process.
const shutdownMarkerFileName = "chunk-builder-" + shutdownmarker.FileName

// shutdownMarkerFile returns the path of the chunk-builder's shutdown marker in
// dir.
func shutdownMarkerFile(dir string) string {
	return path.Join(dir, shutdownMarkerFileName)
}

// PrepareShutdownHandler handles the /chunk-builder/prepare_shutdown endpoint,
// as the ingester's PrepareShutdown. Once prepared, the chunk-builder releases
// its resources when it stops: it flushes its open and unflushed chunks,
// removes itself from the owners of its partition, and stops Loki. The shutdown
// marker keeps the preparation if the chunk-builder restarts before it is
// scaled down.
//
//   - GET shows the status of the preparation.
//   - POST prepares the shutdown.
//   - DELETE undoes the preparation.
func (s *Service) PrepareShutdownHandler(w http.ResponseWriter, r *http.Request) {
	if s.shutdownMarkerPath == "" {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	p := shutdownMarkerFile(s.shutdownMarkerPath)

	switch r.Method {
	case http.MethodGet:
		exists, err := shutdownmarker.Exists(p)
		if err != nil {
			level.Error(s.logger).Log("msg", "unable to check for prepare-shutdown marker file", "path", p, "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if exists {
			util.WriteTextResponse(w, "set")
		} else {
			util.WriteTextResponse(w, "unset")
		}
	case http.MethodPost:
		s.shutdownMtx.Lock()
		defer s.shutdownMtx.Unlock()
		if s.stoppingStarted {
			// The stop already read the preparation.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if err := shutdownmarker.Create(p); err != nil {
			level.Error(s.logger).Log("msg", "unable to create prepare-shutdown marker file", "path", p, "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.setPrepareShutdown()
		level.Info(s.logger).Log("msg", "created prepare-shutdown marker file", "path", p)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		s.shutdownMtx.Lock()
		defer s.shutdownMtx.Unlock()
		if s.stoppingStarted {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if err := shutdownmarker.Remove(p); err != nil {
			level.Error(s.logger).Log("msg", "unable to remove prepare-shutdown marker file", "path", p, "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.unsetPrepareShutdown()
		level.Info(s.logger).Log("msg", "removed prepare-shutdown marker file", "path", p)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// PreparePartitionDownscaleHandler handles the
// /chunk-builder/prepare_partition_downscale endpoint, as the ingester's
// handler. Its partition switches to INACTIVE, so the writer stops writing to
// it and its streams become not owned, while the chunk-builder keeps
// consuming it. See [partitionring.HandlePrepareDownscale] for the methods.
func (s *Service) PreparePartitionDownscaleHandler(w http.ResponseWriter, r *http.Request) {
	// Don't allow callers to change the shutdown configuration while we're in
	// the middle of starting or shutting down.
	if s.State() != services.Running {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	partitionring.HandlePrepareDownscale(w, r, s.lifecycler, s.logger)
}

// setPrepareShutdown prepares the shutdown, as the ingester's
// setPrepareShutdown: the stop flushes everything and stops Loki, and the
// lifecycler removes the owner of the partition when it stops, and does not
// create the partition if the chunk-builder starts again before it is scaled
// down.
func (s *Service) setPrepareShutdown() {
	level.Info(s.logger).Log("msg", "preparing full chunk-builder shutdown, resources will be released on SIGTERM")
	s.shutdownPrepared.Store(true)
	s.lifecycler.SetCreatePartitionOnStartup(false)
	s.lifecycler.SetRemoveOwnerOnShutdown(true)
	s.builder.metrics.shutdownMarker.Set(1)
}

// unsetPrepareShutdown undoes setPrepareShutdown. Unlike the ingester's, it
// also restores the settings of the partition ring lifecycler.
func (s *Service) unsetPrepareShutdown() {
	level.Info(s.logger).Log("msg", "undoing preparation for full chunk-builder shutdown")
	s.shutdownPrepared.Store(false)
	s.lifecycler.SetCreatePartitionOnStartup(true)
	s.lifecycler.SetRemoveOwnerOnShutdown(false)
	s.builder.metrics.shutdownMarker.Set(0)
}

// applyShutdownMarker prepares the shutdown if the shutdown marker exists, as
// the ingester does at startup.
func (s *Service) applyShutdownMarker() error {
	if s.shutdownMarkerPath == "" {
		return nil
	}
	p := shutdownMarkerFile(s.shutdownMarkerPath)
	exists, err := shutdownmarker.Exists(p)
	if err != nil {
		return err
	}
	if exists {
		level.Info(s.logger).Log("msg", "detected existing shutdown marker, setting flush on shutdown and removing the partition owner on shutdown", "path", p)
		s.setPrepareShutdown()
	}
	return nil
}

// removeShutdownMarker removes the shutdown marker if it exists, as the
// ingester does once it released its resources. Errors are logged.
func (s *Service) removeShutdownMarker() {
	p := shutdownMarkerFile(s.shutdownMarkerPath)
	if err := shutdownmarker.Remove(p); err != nil {
		level.Error(s.logger).Log("msg", "error removing shutdown marker file", "path", p, "err", err)
	}
}
