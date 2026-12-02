// Package gateway provides the service of the dataobj-metastore-gateway target.
package gateway

import (
	"context"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/services"
)

// Gateway is the service of the dataobj-metastore-gateway target.
type Gateway struct {
	*services.BasicService

	logger log.Logger
}

// New returns a Gateway in the New state. The Gateway writes its logs to logger.
func New(logger log.Logger) *Gateway {
	g := &Gateway{logger: logger}
	g.BasicService = services.NewIdleService(g.starting, nil)
	return g
}

func (g *Gateway) starting(_ context.Context) error {
	level.Info(g.logger).Log("msg", "starting the dataobj metastore gateway")
	return nil
}
