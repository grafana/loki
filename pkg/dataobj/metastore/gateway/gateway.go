// Package gateway provides the service of the dataobj-metastore-gateway target.
package gateway

import (
	"context"
	"fmt"
	"net/http"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"

	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
)

// Gateway is the service of the dataobj-metastore-gateway target.
//
// The Gateway enters the Running state after its instance is ACTIVE in the
// gateway ring. It leaves the ring as soon as it starts to stop.
type Gateway struct {
	*services.BasicService

	logger log.Logger
	ring   *lokiring.RingManager

	subservices        *services.Manager
	subservicesWatcher *services.FailureWatcher
}

// New returns a Gateway in the New state. It returns an error when cfg is not
// valid for a gateway or when the ring manager cannot be built. The Gateway
// writes its logs to logger and registers its ring metrics in reg.
func New(cfg Config, logger log.Logger, reg prometheus.Registerer) (*Gateway, error) {
	gen, err := cfg.Ring.validateServer()
	if err != nil {
		return nil, err
	}

	rm, err := newRingManager(serverRingName, lokiring.ServerMode, cfg.Ring, logger, reg, lokiring.WithTokenGenerator(gen))
	if err != nil {
		return nil, fmt.Errorf("create the gateway ring manager: %w", err)
	}

	g := &Gateway{logger: logger, ring: rm}
	g.BasicService = services.NewBasicService(g.starting, g.running, g.stopping)
	return g, nil
}

func (g *Gateway) starting(ctx context.Context) (returnErr error) {
	level.Info(g.logger).Log("msg", "starting the dataobj metastore gateway")

	// The gateway does not run stopping after a failed start. Stop the ring
	// manager here, so that it leaves the ring.
	defer func() {
		if returnErr == nil || g.subservices == nil {
			return
		}

		if stopErr := services.StopManagerAndAwaitStopped(context.Background(), g.subservices); stopErr != nil {
			level.Error(g.logger).Log("msg", "failed to stop the gateway ring manager", "err", stopErr)
		}
	}()

	var err error
	if g.subservices, err = services.NewManager(g.ring); err != nil {
		return fmt.Errorf("create the gateway subservices: %w", err)
	}

	g.subservicesWatcher = services.NewFailureWatcher()
	g.subservicesWatcher.WatchManager(g.subservices)

	// The ring manager runs on ctx, so it starts to leave the ring when the gateway
	// starts to stop.
	if err = services.StartManagerAndAwaitHealthy(ctx, g.subservices); err != nil {
		return fmt.Errorf("join the gateway ring: %w", err)
	}
	return nil
}

func (g *Gateway) running(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-g.subservicesWatcher.Chan():
		return fmt.Errorf("gateway subservice failed: %w", err)
	}
}

func (g *Gateway) stopping(_ error) error {
	level.Info(g.logger).Log("msg", "stopping the dataobj metastore gateway")

	if err := services.StopManagerAndAwaitStopped(context.Background(), g.subservices); err != nil {
		return fmt.Errorf("stop the gateway subservices: %w", err)
	}

	// StopManagerAndAwaitStopped does not report a subservice that ends in the
	// Failed state. The ring manager ends in that state when it cannot leave the
	// ring.
	if g.ring.State() == services.Failed {
		return fmt.Errorf("leave the gateway ring: %w", g.ring.FailureCase())
	}
	return nil
}

// ServeHTTP serves the page of the gateway ring.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	g.ring.ServeHTTP(w, req)
}
