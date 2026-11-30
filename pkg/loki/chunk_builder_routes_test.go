package loki

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/require"
)

// recordingChunkBuilder records which HTTP handler served a request.
type recordingChunkBuilder struct {
	called string
}

func (r *recordingChunkBuilder) PrepareShutdownHandler(w http.ResponseWriter, _ *http.Request) {
	r.called = "prepare_shutdown"
	w.WriteHeader(http.StatusNoContent)
}

func (r *recordingChunkBuilder) PreparePartitionDownscaleHandler(w http.ResponseWriter, _ *http.Request) {
	r.called = "prepare_partition_downscale"
	w.WriteHeader(http.StatusNoContent)
}

func TestRegisterChunkBuilderHTTPRoutes(t *testing.T) {
	for _, path := range []string{"/chunk-builder/prepare_shutdown", "/chunk-builder/prepare_partition_downscale"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			t.Run(method+" "+path, func(t *testing.T) {
				h := &recordingChunkBuilder{}
				router := mux.NewRouter()
				registerChunkBuilderHTTPRoutes(router, h)

				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
				require.Equal(t, http.StatusNoContent, rec.Code)
				require.Equal(t, path, "/chunk-builder/"+h.called)
			})
		}
	}

	t.Run("PUT is not routed", func(t *testing.T) {
		h := &recordingChunkBuilder{}
		router := mux.NewRouter()
		registerChunkBuilderHTTPRoutes(router, h)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/chunk-builder/prepare_shutdown", nil))
		require.Empty(t, h.called)
		require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})
}
